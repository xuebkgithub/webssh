//go:build !windows

package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/sshx/sshtest"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

func (a *agentProc) raw(method, path string, body []byte) (int, []byte) {
	a.t.Helper()
	req, _ := http.NewRequest(method, a.base+"/api/v1"+path, bytes.NewReader(body))
	req.Header.Set("Origin", a.base)
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// 用真实的可执行文件验证文件会话：文件会话有自己的会话进程；传到一半时主进程重启，
// 文件会话还在，接着传完；文件操作记在 files.log 里；关闭后会话进程退出。
func TestFileSessionSurvivesAgentRestart(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 文件重启"
	email := vaulttest.Register(t, base, password)
	sshd := sshtest.Start(t, "host-pw", nil)
	home := t.TempDir()
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	sshd.ServeSFTP(home)
	host, portStr, _ := strings.Cut(sshd.Addr, ":")
	sshPort, _ := strconv.Atoi(portStr)

	a := newAgentProc(t, "files")
	a.start()
	a.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
	a.must("POST", "/login", map[string]any{"password": password})
	asset := a.must("POST", "/assets", map[string]any{"name": "文件重启机", "host": host, "port": sshPort, "username": "u", "password": "host-pw"})
	fp := ssh.FingerprintSHA256(sshd.HostKey.PublicKey())
	res := a.must("POST", "/files", map[string]any{"assetId": asset["id"], "acceptHostKey": fp})
	sid := res["session"].(map[string]any)["id"].(string)
	slot := "/files/" + sid + "/slots/0"
	if n := len(a.holders()); n != 1 {
		t.Fatalf("应有 1 个会话进程，实际 %d 个\n%s", n, a.log())
	}
	if ls := a.must("GET", slot+"/list", nil); ls["path"] != home {
		t.Fatalf("默认目录应是主目录: %v", ls)
	}

	data := make([]byte, 3<<20)
	rand.Read(data)
	half := len(data) / 2
	put := func(offset int, chunk []byte) map[string]any {
		t.Helper()
		code, body := a.raw("PUT", fmt.Sprintf("%s/upload?path=big.bin&offset=%d&total=%d", slot, offset, len(data)), chunk)
		var out map[string]any
		json.Unmarshal(body, &out)
		if code != 200 {
			t.Fatalf("上传 offset=%d => %d %s\n%s", offset, code, body, a.log())
		}
		return out
	}
	put(0, data[:half])

	// 主进程被直接杀掉再启动：文件会话接得回来，种类不变，传了一半的还在。
	a.kill()
	a.start()
	a.must("POST", "/login", map[string]any{"password": password})
	a.waitFor("接回文件会话", 10*time.Second, func() bool { return a.session(sid) != nil })
	if s := a.session(sid); s["kind"] != "files" || s["exited"] != false || s["title"] != "文件重启机" {
		t.Fatalf("接回的文件会话信息不对: %v", s)
	}
	if probe := a.must("GET", slot+"/upload?path=big.bin", nil); probe["partSize"] != float64(half) {
		t.Fatalf("重启后应能查到已传的部分: %v", probe)
	}
	if out := put(half, data[half:]); out["done"] != true {
		t.Fatalf("接着传完: %v", out)
	}
	if got, _ := os.ReadFile(filepath.Join(home, "big.bin")); !bytes.Equal(got, data) {
		t.Fatal("续传后的内容和原文件不一样")
	}
	code, body := a.raw("GET", slot+"/download?path=big.bin", nil)
	if code != 200 || !bytes.Equal(body, data) {
		t.Fatalf("下载: %d，%d 字节", code, len(body))
	}

	// 文件操作记在 files.log，不在 agent.log。
	fl, _ := os.ReadFile(filepath.Join(a.dir, "files.log"))
	for _, want := range []string{"已打开文件会话", "开始上传", "上传完成", "下载完成", "big.bin", "文件重启机"} {
		if !strings.Contains(string(fl), want) {
			t.Fatalf("files.log 里少了 %q:\n%s", want, fl)
		}
	}
	if strings.Contains(a.log(), "上传完成") {
		t.Fatal("文件操作不应记进 agent.log")
	}

	// 命令行：会话列表里标出是文件会话；logs -files 看文件操作，按机器筛选。
	if out, _, code := a.cli("", "sessions"); code != 0 || !strings.Contains(out, "文件重启机（文件）") {
		t.Fatalf("sessions: %d %q", code, out)
	}
	if out, _, code := a.cli("", "logs", "-files", "-machine", "文件重启机"); code != 0 || !strings.Contains(out, "下载完成") || !strings.Contains(out, "big.bin") {
		t.Fatalf("logs -files: %d %q", code, out)
	}
	if out, _, code := a.cli("", "logs", "-n", "500"); code != 0 || strings.Contains(out, "下载完成") {
		t.Fatalf("运行日志里不应有文件操作: %d %q", code, out)
	}

	a.must("DELETE", "/sessions/"+sid, nil)
	a.waitFor("会话进程退出", 5*time.Second, func() bool { return len(a.holders()) == 0 })
	a.stop()
}

func (a *agentProc) job(sid, id string) map[string]any {
	for _, j := range a.must("GET", "/files/"+sid+"/jobs", nil)["jobs"].([]any) {
		if m := j.(map[string]any); m["id"] == id {
			return m
		}
	}
	return nil
}

// 用真实的可执行文件验证复制任务：主进程被杀掉再启动，任务不停；到主机的连接断开后
// 任务留在盘上，重新打开文件会话接回来，从确认写下的位置接着传，内容一致。
func TestCopyJobSurvivesRestartAndDisconnect(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 复制任务"
	email := vaulttest.Register(t, base, password)
	sshd := sshtest.Start(t, "host-pw", nil)
	home := t.TempDir()
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	sshd.ServeSFTP(home)
	host, portStr, _ := strings.Cut(sshd.Addr, ":")
	sshPort, _ := strconv.Atoi(portStr)

	// 来源：一个够大的文件，传的过程里来得及做别的事。
	const size = 400 << 20
	src := filepath.Join(home, "big.bin")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 1<<20)
	rand.Read(head)
	f.Write(head)
	f.Truncate(size)
	f.WriteAt(head, size-int64(len(head)))
	f.Close()
	os.Mkdir(filepath.Join(home, "d1"), 0o755)
	os.Mkdir(filepath.Join(home, "d2"), 0o755)

	a := newAgentProc(t, "jobs")
	a.start()
	a.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
	a.must("POST", "/login", map[string]any{"password": password})
	asset := a.must("POST", "/assets", map[string]any{"name": "任务重启机", "host": host, "port": sshPort, "username": "u", "password": "host-pw"})
	fp := ssh.FingerprintSHA256(sshd.HostKey.PublicKey())
	open := func() string {
		t.Helper()
		return a.must("POST", "/files", map[string]any{"assetId": asset["id"], "acceptHostKey": fp})["session"].(map[string]any)["id"].(string)
	}
	same := func(p string) bool {
		got, err := os.Open(p)
		if err != nil {
			return false
		}
		defer got.Close()
		st, _ := got.Stat()
		a, b := make([]byte, len(head)), make([]byte, len(head))
		got.ReadAt(a, 0)
		got.ReadAt(b, size-int64(len(head)))
		mid := make([]byte, 4096)
		got.ReadAt(mid, size/2)
		return st.Size() == size && bytes.Equal(a, head) && bytes.Equal(b, head) && bytes.Equal(mid, make([]byte, 4096))
	}

	// 一、任务在跑的时候主进程被杀掉再启动：任务不停。
	sid := open()
	j1 := a.must("POST", "/files/"+sid+"/jobs", map[string]any{"kind": "copy", "sources": []string{src}, "dest": filepath.Join(home, "d1")})["job"].(map[string]any)["id"].(string)
	a.waitFor("任务开始传", 10*time.Second, func() bool { return a.job(sid, j1)["bytesDone"].(float64) > 0 })
	a.kill()
	a.start()
	a.must("POST", "/login", map[string]any{"password": password})
	a.waitFor("接回文件会话", 10*time.Second, func() bool { return a.session(sid) != nil })
	a.waitFor("任务完成", 60*time.Second, func() bool {
		j := a.job(sid, j1)
		if j != nil && j["state"] != "running" && j["state"] != "done" {
			t.Fatalf("主进程重启不应打断任务: %v\n%s", j, a.log())
		}
		return j != nil && j["state"] == "done"
	})
	if !same(filepath.Join(home, "d1", "big.bin")) {
		t.Fatal("主进程重启期间复制出来的文件不对")
	}

	// 二、传到一半，到主机的连接断了。
	j2 := a.must("POST", "/files/"+sid+"/jobs", map[string]any{"kind": "copy", "sources": []string{src}, "dest": filepath.Join(home, "d2")})["job"].(map[string]any)["id"].(string)
	a.waitFor("第二个任务传过一段", 20*time.Second, func() bool { return a.job(sid, j2)["bytesDone"].(float64) > 40<<20 })
	sshd.DropConns()
	a.waitFor("文件会话结束", 10*time.Second, func() bool { s := a.session(sid); return s == nil || s["exited"] == true })
	if _, err := os.Stat(filepath.Join(home, "d2", "big.bin")); err == nil {
		t.Fatal("没传完不应出现正式的文件")
	}
	time.Sleep(500 * time.Millisecond)
	sid2 := open()
	var j map[string]any
	a.waitFor("任务被接回来", 5*time.Second, func() bool { j = a.job(sid2, j2); return j != nil })
	if j["state"] != "interrupted" {
		t.Fatalf("接回来的任务应该是已中断: %v", j)
	}
	a.must("PATCH", "/files/"+sid2+"/jobs/"+j2, map[string]any{"action": "resume"})
	a.waitFor("接着传完", 60*time.Second, func() bool { j = a.job(sid2, j2); return j != nil && j["state"] == "done" })
	if !same(filepath.Join(home, "d2", "big.bin")) {
		t.Fatal("续传之后的文件不对")
	}
	fl, _ := os.ReadFile(filepath.Join(a.dir, "files.log"))
	i := strings.LastIndex(string(fl), "resumedFrom=")
	if i < 0 || strings.HasPrefix(string(fl)[i:], "resumedFrom=0 ") {
		t.Fatalf("第二次应该是接着传的，不是从头:\n%s", fl)
	}
	for _, want := range []string{"复制任务开始", "任务中断", "接回没完成的任务", "任务继续", "任务完成", "任务重启机"} {
		if !strings.Contains(string(fl), want) {
			t.Fatalf("files.log 里少了 %q:\n%s", want, fl)
		}
	}
	if m, _ := filepath.Glob(filepath.Join(a.dir, "jobs", "*")); len(m) != 0 {
		t.Fatalf("完成的任务不应留在盘上: %v", m)
	}
	a.must("DELETE", "/sessions/"+sid2, nil)
	a.stop()
}
