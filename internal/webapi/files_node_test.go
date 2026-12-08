//go:build !windows

package webapi

import (
	"bytes"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// 其他 Agent 的磁盘：home 打开开关后，away 能打开 home 机器上的文件、和自己的主机互传；
// 隧道断了能续上；home 关掉开关时已开的一并断开。两边各自记日志。
func TestNodeFiles(t *testing.T) {
	// home 机器的"主目录"。两个 Agent 在同一个进程里，away 不用本机磁盘。
	disk := t.TempDir()
	if real, err := filepath.EvalSymlinks(disk); err == nil {
		disk = real
	}
	t.Setenv("HOME", disk)

	base := vaulttest.LocalServer(t)
	const password = "master password 其他 Agent 的磁盘"
	email := vaulttest.Register(t, base, password)

	const token = "relay-token-0123456789"
	rs := relay.New(relay.Config{Token: token}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rts := httptest.NewUnstartedServer(rs.Handler())
	tracked := &trackingListener{Listener: rts.Listener}
	rts.Listener = tracked
	rts.Start()
	defer rts.Close()

	withLogs := func(s *Server) {
		fl, _ := logx.Open(filepath.Join(t.TempDir(), "files.log"), nil)
		t.Cleanup(fl.Close)
		s.Logs, _ = logx.Open("", nil)
		s.SetFileLogs(fl)
	}
	home, away := harnessBuild(t, t.TempDir(), withLogs), harnessBuild(t, t.TempDir(), withLogs)
	for _, h := range []*harness{home, away} {
		h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
		h.must("POST", "/login", map[string]any{"password": password})
	}
	home.must("PUT", "/transport", map[string]any{"transport": "relay"})
	home.must("PUT", "/relay", map[string]any{"url": rts.URL, "token": token})
	nodeID := home.must("POST", "/nodes/enroll", map[string]any{"name": "家里"})["node"].(map[string]any)["id"].(string)
	away.must("POST", "/sync", nil)
	eventually(t, "节点上线", func() bool {
		list := away.must("GET", "/nodes", nil)["nodes"].([]any)
		return len(list) == 1 && list[0].(map[string]any)["online"] == true
	})
	// 只数允许打开终端和文件的（shell 为真）。在线的 Agent 默认允许查看和接入它的会话，
	// 所以它本来就在列表里，那是另一项功能，见 TestPeerSessions。
	remotes := func() []any {
		var out []any
		for _, r := range away.must("GET", "/terminals?refresh=1", nil)["remotes"].([]any) {
			if r.(map[string]any)["shell"] == true {
				out = append(out, r)
			}
		}
		return out
	}
	sidOf := func(res map[string]any) string { return res["session"].(map[string]any)["id"].(string) }
	open := map[string]any{"node": nodeID}

	// 默认关闭：打不开。
	away.expect("POST", "/files", open, 403, "REMOTE_SHELL_DISABLED")
	away.expect("POST", "/files", map[string]any{"node": "nope"}, 404, "NODE_OFFLINE")
	home.must("PUT", "/settings", map[string]any{"remoteShell": true})
	if got := remotes(); len(got) != 1 || got[0].(map[string]any)["files"] != true {
		t.Fatalf("应列出 home 并说明能开文件: %v", got)
	}

	// ---- 打开、浏览、操作 ----
	res := away.must("POST", "/files", open)
	sn := sidOf(res)
	if info := res["session"].(map[string]any); info["kind"] != "files" || info["node"] != nodeID || info["path"] != nodeID || info["title"] != "家里" {
		t.Fatalf("会话信息: %v", info)
	}
	list := away.must("GET", "/files/"+sn+"/slots/0/list", nil)
	if list["path"] != disk || list["home"] != disk {
		t.Fatalf("应从对端的主目录开始: %v（应为 %s）", list["path"], disk)
	}
	away.must("POST", "/files/"+sn+"/slots/0/mkdir", map[string]any{"path": "收件"})
	if fi, err := os.Stat(filepath.Join(disk, "收件")); err != nil || !fi.IsDir() {
		t.Fatal("对端磁盘上应建出目录")
	}
	code, _, body := away.raw("PUT", "/files/"+sn+"/slots/0/upload?path="+filepath.Join(disk, "up.txt")+"&offset=0&total=5", []byte("hello"), "Content-Type", "application/octet-stream")
	if code != 200 {
		t.Fatalf("上传到对端磁盘: %d %s", code, body)
	}
	if b, _ := os.ReadFile(filepath.Join(disk, "up.txt")); string(b) != "hello" {
		t.Fatalf("上传的内容不对: %q", b)
	}
	code, _, body = away.raw("GET", "/files/"+sn+"/slots/0/download?path="+filepath.Join(disk, "up.txt"), nil)
	if code != 200 || string(body) != "hello" {
		t.Fatalf("从对端磁盘下载: %d %q", code, body)
	}

	// ---- 隧道被掐断：文件会话还在，接上后照常用 ----
	tracked.killAll()
	away.must("POST", "/files/"+sn+"/slots/0/mkdir", map[string]any{"path": "断线之后"})
	if _, err := os.Stat(filepath.Join(disk, "断线之后")); err != nil {
		t.Fatal("隧道重建后操作应成功")
	}

	// ---- 和 away 自己的主机互传 ----
	idA, sshA, homeA := fileHost(t, away, "甲", true)
	fpA := ssh.FingerprintSHA256(sshA.HostKey.PublicKey())
	sa := sidOf(away.must("POST", "/files", map[string]any{"assetId": idA, "acceptHostKey": fpA}))
	big := make([]byte, 12<<20)
	rand.Read(big)
	os.MkdirAll(filepath.Join(homeA, "site", "sub"), 0o755)
	os.WriteFile(filepath.Join(homeA, "site", "sub", "big.bin"), big, 0o644)
	os.WriteFile(filepath.Join(homeA, "site", "a.txt"), []byte("甲的文件"), 0o640)

	// 甲 → 对端 Agent：任务在对端磁盘的文件会话里。
	job := away.must("POST", "/files/"+sn+"/jobs", map[string]any{"kind": "copy", "from": "asset:" + idA, "sources": []string{filepath.Join(homeA, "site")}, "dest": filepath.Join(disk, "收件")})["job"].(map[string]any)
	if st := away.waitJob(sn, job["id"].(string), "done", "failed", "interrupted"); st["state"] != "done" || st["filesDone"] != float64(2) {
		t.Fatalf("甲到对端 Agent: %v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(disk, "收件", "site", "sub", "big.bin")); !bytes.Equal(b, big) {
		t.Fatal("传到对端磁盘的内容不一致")
	}

	// 对端 Agent → 甲：任务在甲的文件会话里，来源是那台 Agent。
	job = away.must("POST", "/files/"+sa+"/jobs", map[string]any{"kind": "copy", "from": "node:" + nodeID, "fromName": "乱填", "sources": []string{filepath.Join(disk, "收件", "site", "sub", "big.bin"), filepath.Join(disk, "up.txt")}, "dest": homeA})["job"].(map[string]any)
	if job["from"] != "node:"+nodeID || job["fromName"] != "家里" {
		t.Fatalf("任务的来源不对: %v", job)
	}
	if st := away.waitJob(sa, job["id"].(string), "done", "failed", "interrupted"); st["state"] != "done" || st["filesDone"] != float64(2) {
		t.Fatalf("对端 Agent 到甲: %v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(homeA, "big.bin")); !bytes.Equal(b, big) {
		t.Fatal("从对端磁盘传来的内容不一致")
	}
	// 对端磁盘的会话里，来源写它自己就是同一台机器里的复制。
	job = away.must("POST", "/files/"+sn+"/jobs", map[string]any{"kind": "copy", "from": "node:" + nodeID, "sources": []string{filepath.Join(disk, "up.txt")}, "dest": filepath.Join(disk, "收件")})["job"].(map[string]any)
	if job["from"] != "" {
		t.Fatalf("同一台 Agent 不该算跨机器: %v", job)
	}
	away.waitJob(sn, job["id"].(string), "done")
	away.expect("POST", "/files/"+sa+"/jobs", map[string]any{"kind": "copy", "from": "node:没有", "sources": []string{"/x"}, "dest": homeA}, 404, "NODE_OFFLINE")

	// ---- 日志：away 记在那台 Agent 名下，home 记在自己的本机名下 ----
	if text := away.fileLogText(nodeID); !strings.Contains(text, "已打开文件会话") || !strings.Contains(text, "新建目录") || !strings.Contains(text, "文件被复制到别的机器") {
		t.Fatalf("away 按那台 Agent 查的日志不全:\n%s", text)
	}
	eventually(t, "home 记下对方做的操作", func() bool {
		text := home.fileLogText(logx.MachineLocal)
		return strings.Contains(text, "另一台 Agent 打开了本机的文件") && strings.Contains(text, "新建目录") &&
			strings.Contains(text, "写入文件") && strings.Contains(text, "读取文件") && strings.Contains(text, "up.txt")
	})

	// ---- home 关掉开关：已开的文件会话结束，正从它读的任务中断，之后打不开 ----
	slow := filepath.Join(disk, "slow.bin")
	f, _ := os.Create(slow)
	f.Truncate(3 << 30)
	f.Close()
	job = away.must("POST", "/files/"+sa+"/jobs", map[string]any{"kind": "copy", "from": "node:" + nodeID, "sources": []string{slow}, "dest": homeA})["job"].(map[string]any)
	jid := job["id"].(string)
	away.waitJob(sa, jid, "running")
	home.must("PUT", "/settings", map[string]any{"remoteShell": false})
	if st := away.waitJob(sa, jid, "interrupted", "done", "failed"); st["state"] != "interrupted" || !strings.Contains(st["message"].(string), "家里") {
		t.Fatalf("关掉开关后任务应中断: %v", st)
	}
	deadline := time.Now().Add(10 * time.Second)
	for code, _ := away.do("GET", "/files/"+sn+"/slots/0/list", nil); code == 200; code, _ = away.do("GET", "/files/"+sn+"/slots/0/list", nil) {
		if time.Now().After(deadline) {
			t.Fatal("对端磁盘的文件会话应该结束")
		}
		time.Sleep(50 * time.Millisecond)
	}
	away.expect("POST", "/files", open, 403, "REMOTE_SHELL_DISABLED")
	away.expect("PATCH", "/files/"+sa+"/jobs/"+jid, map[string]any{"action": "resume"}, 403, "REMOTE_SHELL_DISABLED")
	if got := remotes(); len(got) != 0 {
		t.Fatalf("关掉后不应再列出: %v", got)
	}
	if text := home.fileLogText(logx.MachineLocal); !strings.Contains(text, "已断开其他 Agent 对本机文件的访问") {
		t.Fatalf("home 应记下断开:\n%s", text)
	}

	// ---- 再打开开关：又能传了 ----
	home.must("PUT", "/settings", map[string]any{"remoteShell": true})
	os.Truncate(slow, 30<<20)
	away.must("PATCH", "/files/"+sa+"/jobs/"+jid, map[string]any{"action": "cancel"})
	away.waitJob(sa, jid, "canceled")
	job = away.must("POST", "/files/"+sa+"/jobs", map[string]any{"kind": "copy", "from": "node:" + nodeID, "sources": []string{slow}, "dest": homeA})["job"].(map[string]any)
	if st := away.waitJob(sa, job["id"].(string), "done", "failed", "interrupted"); st["state"] != "done" {
		t.Fatalf("重新打开开关后应能再传: %v", st)
	}
}
