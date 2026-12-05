//go:build !windows

package webapi

import (
	"bytes"
	"crypto/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// 本机磁盘，和端点之间的传输：两台主机互传、主机和本机磁盘互传、来源断开后接着传、
// 本机终端的开关管着本机磁盘。
func TestFileCross(t *testing.T) {
	// 本机磁盘的"主目录"换成临时目录。
	local := t.TempDir()
	if real, err := filepath.EvalSymlinks(local); err == nil {
		local = real
	}
	t.Setenv("HOME", local)

	base := vaulttest.LocalServer(t)
	const password = "master password 互传"
	email := vaulttest.Register(t, base, password)
	fileLogs, _ := logx.Open(filepath.Join(t.TempDir(), "files.log"), nil)
	t.Cleanup(fileLogs.Close)
	mainLogs, _ := logx.Open("", nil)
	h := newHarnessWithLogs(t, mainLogs)
	h.api.SetFileLogs(fileLogs)
	var lan atomic.Bool
	h.api.fromThisMachine = func(*http.Request) bool { return !lan.Load() }
	h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
	h.must("POST", "/login", map[string]any{"password": password})

	idA, sshA, homeA := fileHost(t, h, "甲", true)
	idB, sshB, homeB := fileHost(t, h, "乙", true)
	fpA, fpB := ssh.FingerprintSHA256(sshA.HostKey.PublicKey()), ssh.FingerprintSHA256(sshB.HostKey.PublicKey())
	sidOf := func(res map[string]any) string { return res["session"].(map[string]any)["id"].(string) }
	same := func(a, b string) {
		t.Helper()
		x, err1 := os.ReadFile(a)
		y, err2 := os.ReadFile(b)
		if err1 != nil || err2 != nil || !bytes.Equal(x, y) {
			t.Fatalf("内容不一致: %s %s (%v %v)", a, b, err1, err2)
		}
	}

	// 甲上准备一个目录：小文件、大文件、子目录、链接。
	big := make([]byte, 20<<20)
	rand.Read(big)
	os.MkdirAll(filepath.Join(homeA, "site", "sub"), 0o755)
	os.WriteFile(filepath.Join(homeA, "site", "a.txt"), []byte("甲的文件"), 0o640)
	os.WriteFile(filepath.Join(homeA, "site", "sub", "big.bin"), big, 0o644)
	os.Symlink("a.txt", filepath.Join(homeA, "site", "link"))

	sa := sidOf(h.must("POST", "/files", map[string]any{"assetId": idA, "acceptHostKey": fpA}))

	// ---- 来源的主机还没确认过指纹：不在这里确认 ----
	h.expect("POST", "/files/"+sa+"/jobs", map[string]any{"kind": "copy", "from": "asset:" + idB, "sources": []string{homeB}, "dest": homeA}, 409, "FILE_PEER_HOSTKEY")
	h.expect("POST", "/files/"+sa+"/jobs", map[string]any{"kind": "copy", "from": "别的", "sources": []string{"/x"}, "dest": homeA}, 400, "BAD_REQUEST")
	h.expect("POST", "/files/"+sa+"/jobs", map[string]any{"kind": "copy", "from": "asset:没有", "sources": []string{"/x"}, "dest": homeA}, 404, "NOT_FOUND")

	sb := sidOf(h.must("POST", "/files", map[string]any{"assetId": idB, "acceptHostKey": fpB}))

	// ---- 甲 → 乙：任务在乙的文件会话里，来源是甲 ----
	job := h.must("POST", "/files/"+sb+"/jobs", map[string]any{"kind": "copy", "from": "asset:" + idA, "fromName": "界面乱填的", "sources": []string{filepath.Join(homeA, "site")}, "dest": homeB})["job"].(map[string]any)
	if job["from"] != "asset:"+idA || job["fromName"] != "甲" {
		t.Fatalf("任务的来源不对: %v", job)
	}
	st := h.waitJob(sb, job["id"].(string), "done", "failed", "conflict", "interrupted")
	if st["state"] != "done" || st["filesDone"] != float64(3) {
		t.Fatalf("甲到乙: %v", st)
	}
	same(filepath.Join(homeA, "site", "sub", "big.bin"), filepath.Join(homeB, "site", "sub", "big.bin"))
	same(filepath.Join(homeA, "site", "a.txt"), filepath.Join(homeB, "site", "a.txt"))
	if target, _ := os.Readlink(filepath.Join(homeB, "site", "link")); target != "a.txt" {
		t.Fatalf("链接应重建成链接: %q", target)
	}
	if fi, _ := os.Stat(filepath.Join(homeB, "site", "a.txt")); fi == nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("权限应保留: %v", fi)
	}

	// 来源和目的地是同一条资产时，就是同一台机器里的复制。
	os.Mkdir(filepath.Join(homeB, "copy"), 0o755)
	job = h.must("POST", "/files/"+sb+"/jobs", map[string]any{"kind": "copy", "from": "asset:" + idB, "sources": []string{filepath.Join(homeB, "site", "a.txt")}, "dest": filepath.Join(homeB, "copy")})["job"].(map[string]any)
	if job["from"] != "" {
		t.Fatalf("同一条资产不该算跨机器: %v", job)
	}
	h.waitJob(sb, job["id"].(string), "done")

	// ---- 来源断开：任务转成"已中断"，继续时重新连上来源，从确认的位置接着传 ----
	huge := filepath.Join(homeA, "huge.bin")
	f, _ := os.Create(huge)
	f.Truncate(600 << 20)
	f.Close()
	job = h.must("POST", "/files/"+sb+"/jobs", map[string]any{"kind": "copy", "from": "asset:" + idA, "sources": []string{huge}, "dest": homeB})["job"].(map[string]any)
	jid := job["id"].(string)
	part := filepath.Join(homeB, "huge.bin.webssh-part")
	for {
		if fi, err := os.Stat(part); err == nil && fi.Size() > 40<<20 {
			break
		}
		if st := h.waitJob(sb, jid, "running", "done", "failed"); st["state"] != "running" {
			t.Fatalf("还没来得及断开任务就结束了: %v", st)
		}
	}
	sshA.DropConns()
	st = h.waitJob(sb, jid, "interrupted", "done", "failed")
	if st["state"] != "interrupted" || !strings.Contains(st["message"].(string), "甲") {
		t.Fatalf("来源断开后应是已中断: %v", st)
	}
	// 乙自己的文件会话不受影响（甲的那个文件会话断了，和它无关）。
	h.must("GET", "/files/"+sb+"/slots/0/list", nil)
	h.must("PATCH", "/files/"+sb+"/jobs/"+jid, map[string]any{"action": "resume"})
	st = h.waitJob(sb, jid, "done", "failed", "interrupted")
	if fi, _ := os.Stat(filepath.Join(homeB, "huge.bin")); st["state"] != "done" || fi == nil || fi.Size() != 600<<20 {
		t.Fatalf("接着传完: %v %v\n%s", st["state"], fi, h.fileLogText(idB))
	}
	if _, err := os.Stat(part); err == nil {
		t.Fatal("传完后不应留着临时文件")
	}
	logB := h.fileLogText(idB)
	if !strings.Contains(logB, "已连上来源") || !strings.Contains(logB, "source=甲") || !strings.Contains(logB, "任务中断") {
		t.Fatalf("乙的日志不全:\n%s", logB)
	}
	if !strings.Contains(logB, "resumedFrom=") || strings.Contains(logB, "huge.bin size=629145600 resumedFrom=0 ") {
		t.Fatalf("应该从中间接着传:\n%s", logB)
	}
	// 从甲读走了什么，按甲查日志也查得到。
	if logA := h.fileLogText(idA); !strings.Contains(logA, "文件被复制到别的机器") || !strings.Contains(logA, "to=乙") {
		t.Fatalf("甲的日志里应有被读走的记录:\n%s", logA)
	}

	// ---- 目的地断开：文件会话结束，任务留在盘上；新的文件会话接回来，继续时重新连上来源 ----
	os.Remove(filepath.Join(homeB, "huge.bin"))
	job = h.must("POST", "/files/"+sb+"/jobs", map[string]any{"kind": "copy", "from": "asset:" + idA, "sources": []string{huge}, "dest": homeB})["job"].(map[string]any)
	jid = job["id"].(string)
	for {
		if fi, err := os.Stat(part); err == nil && fi.Size() > 40<<20 {
			break
		}
		if st := h.waitJob(sb, jid, "running", "done", "failed"); st["state"] != "running" {
			t.Fatalf("还没来得及断开任务就结束了: %v", st)
		}
	}
	sshB.DropConns()
	deadline := time.Now().Add(10 * time.Second)
	for code, _ := h.do("GET", "/files/"+sb+"/slots/0/list", nil); code == 200; code, _ = h.do("GET", "/files/"+sb+"/slots/0/list", nil) {
		if time.Now().After(deadline) {
			t.Fatal("乙的文件会话应该结束")
		}
		time.Sleep(50 * time.Millisecond)
	}
	h.do("DELETE", "/sessions/"+sb, nil)
	sb = sidOf(h.must("POST", "/files", map[string]any{"assetId": idB}))
	st = h.waitJob(sb, jid, "interrupted")
	if st["from"] != "asset:"+idA || st["fromName"] != "甲" {
		t.Fatalf("接回的任务应记着来源: %v", st)
	}
	h.must("PATCH", "/files/"+sb+"/jobs/"+jid, map[string]any{"action": "resume"})
	st = h.waitJob(sb, jid, "done", "failed", "interrupted")
	if fi, _ := os.Stat(filepath.Join(homeB, "huge.bin")); st["state"] != "done" || fi == nil || fi.Size() != 600<<20 {
		t.Fatalf("新会话接着传完: %v %v", st["state"], fi)
	}

	// ---- 本机磁盘 ----
	h.expect("POST", "/files", map[string]any{"local": true}, 403, "LOCAL_SHELL_DISABLED")
	h.expect("POST", "/files/"+sb+"/jobs", map[string]any{"kind": "copy", "from": "local", "sources": []string{local}, "dest": homeB}, 403, "LOCAL_SHELL_DISABLED")
	h.must("PUT", "/settings", map[string]any{"localShell": true})
	res := h.must("POST", "/files", map[string]any{"local": true})
	sl := sidOf(res)
	if info := res["session"].(map[string]any); info["kind"] != "files" || info["path"] != "local" {
		t.Fatalf("本机磁盘的会话信息不对: %v", info)
	}
	list := h.must("GET", "/files/"+sl+"/slots/0/list", nil)
	if list["path"] != local || list["home"] != local {
		t.Fatalf("本机磁盘应从主目录开始: %v（应为 %s）", list["path"], local)
	}
	h.must("POST", "/files/"+sl+"/slots/0/mkdir", map[string]any{"path": "下载"})
	if fi, err := os.Stat(filepath.Join(local, "下载")); err != nil || !fi.IsDir() {
		t.Fatal("本机磁盘上应建出目录")
	}
	// 浏览器直接往本机磁盘传一个文件。
	code, _, body := h.raw("PUT", "/files/"+sl+"/slots/0/upload?path="+filepath.Join(local, "up.txt")+"&offset=0&total=5", []byte("hello"), "Content-Type", "application/octet-stream")
	if code != 200 {
		t.Fatalf("上传到本机磁盘: %d %s", code, body)
	}
	same(filepath.Join(local, "up.txt"), filepath.Join(local, "up.txt"))

	// 乙 → 本机：任务在本机磁盘的文件会话里。
	job = h.must("POST", "/files/"+sl+"/jobs", map[string]any{"kind": "copy", "from": "asset:" + idB, "sources": []string{filepath.Join(homeB, "site")}, "dest": filepath.Join(local, "下载")})["job"].(map[string]any)
	if st = h.waitJob(sl, job["id"].(string), "done", "failed", "interrupted"); st["state"] != "done" {
		t.Fatalf("乙到本机: %v", st)
	}
	same(filepath.Join(homeA, "site", "sub", "big.bin"), filepath.Join(local, "下载", "site", "sub", "big.bin"))

	// 本机 → 乙：任务在乙的文件会话里，来源是本机磁盘。
	os.Mkdir(filepath.Join(homeB, "from-local"), 0o755)
	job = h.must("POST", "/files/"+sb+"/jobs", map[string]any{"kind": "copy", "from": "local", "sources": []string{filepath.Join(local, "up.txt"), filepath.Join(local, "下载")}, "dest": filepath.Join(homeB, "from-local")})["job"].(map[string]any)
	if job["from"] != "local" || job["fromName"] == "" {
		t.Fatalf("任务的来源不对: %v", job)
	}
	if st = h.waitJob(sb, job["id"].(string), "done", "failed", "interrupted"); st["state"] != "done" || st["filesDone"] != float64(4) {
		t.Fatalf("本机到乙: %v", st)
	}
	same(filepath.Join(local, "up.txt"), filepath.Join(homeB, "from-local", "up.txt"))
	if logL := h.fileLogText(logx.MachineLocal); !strings.Contains(logL, "文件被复制到别的机器") || !strings.Contains(logL, "已打开文件会话") {
		t.Fatalf("本机的日志不全:\n%s", logL)
	}
	// 本机磁盘的会话里，来源写本机就是同一台机器里的复制。
	job = h.must("POST", "/files/"+sl+"/jobs", map[string]any{"kind": "copy", "from": "local", "sources": []string{filepath.Join(local, "up.txt")}, "dest": filepath.Join(local, "下载")})["job"].(map[string]any)
	if job["from"] != "" {
		t.Fatalf("本机到本机不该算跨机器: %v", job)
	}
	h.waitJob(sl, job["id"].(string), "done")

	// ---- 局域网里的浏览器：看不到本机磁盘的会话，也不能拿本机磁盘当来源 ----
	lan.Store(true)
	h.expect("GET", "/files/"+sl+"/slots/0/list", nil, 404, "SESSION_GONE")
	h.expect("POST", "/files/"+sb+"/jobs", map[string]any{"kind": "copy", "from": "local", "sources": []string{filepath.Join(local, "up.txt")}, "dest": homeB}, 403, "LOCAL_SHELL_DISABLED")
	h.expect("POST", "/files", map[string]any{"local": true}, 403, "LOCAL_SHELL_DISABLED")
	lan.Store(false)

	// ---- 关掉开关：本机磁盘的会话结束，正从本机读的任务停下，也不能再继续 ----
	slow := filepath.Join(local, "slow.bin")
	f, _ = os.Create(slow)
	f.Truncate(3 << 30)
	f.Close()
	job = h.must("POST", "/files/"+sb+"/jobs", map[string]any{"kind": "copy", "from": "local", "sources": []string{slow}, "dest": homeB})["job"].(map[string]any)
	jid = job["id"].(string)
	h.waitJob(sb, jid, "running")
	h.must("PUT", "/settings", map[string]any{"localShell": false})
	if st = h.waitJob(sb, jid, "interrupted", "done", "failed"); st["state"] != "interrupted" {
		t.Fatalf("关掉开关后任务应中断: %v", st)
	}
	h.expect("PATCH", "/files/"+sb+"/jobs/"+jid, map[string]any{"action": "resume"}, 403, "LOCAL_SHELL_DISABLED")
	h.expect("GET", "/files/"+sl+"/slots/0/list", nil, 404, "SESSION_GONE")
	h.must("PATCH", "/files/"+sb+"/jobs/"+jid, map[string]any{"action": "cancel"})
	h.waitJob(sb, jid, "canceled")
	if _, err := os.Stat(filepath.Join(homeB, "slow.bin.webssh-part")); err == nil {
		t.Fatal("取消后临时文件应清掉")
	}
	_ = sa
}
