//go:build !windows

package main

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// 其他 Agent 的磁盘，用真实的可执行文件验证：对端的主进程被杀掉再启动（不输入主密码）、
// 这边的主进程重启，文件会话都还在、对端提供磁盘的还是原来那个会话进程；对端把别人做的
// 操作记在自己的 files.log 里；关闭后两边的会话进程都退出。
func TestNodeFilesSurviveRestarts(t *testing.T) {
	// 对端机器的"主目录"：别碰真实的。
	disk := t.TempDir()
	if real, err := filepath.EvalSymlinks(disk); err == nil {
		disk = real
	}
	t.Setenv("HOME", disk)

	base := vaulttest.LocalServer(t)
	const password = "master password 对端磁盘"
	email := vaulttest.Register(t, base, password)
	const token = "relay-token-0123456789"
	rs := relay.New(relay.Config{Token: token}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rts := httptest.NewServer(rs.Handler())
	defer rts.Close()

	home, away := newAgentProc(t, "home"), newAgentProc(t, "away")
	for _, a := range []*agentProc{home, away} {
		a.start()
		a.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
		a.must("POST", "/login", map[string]any{"password": password})
	}
	home.must("PUT", "/transport", map[string]any{"transport": "relay"})
	home.must("PUT", "/relay", map[string]any{"url": rts.URL, "token": token})
	nodeID := home.must("POST", "/nodes/enroll", map[string]any{"name": "家里"})["node"].(map[string]any)["id"].(string)
	home.must("PUT", "/settings", map[string]any{"remoteShell": true})
	away.must("POST", "/sync", nil)
	away.waitFor("节点上线", 20*time.Second, func() bool {
		list := away.must("GET", "/nodes", nil)["nodes"].([]any)
		return len(list) == 1 && list[0].(map[string]any)["online"] == true
	})

	sid := away.must("POST", "/files", map[string]any{"node": nodeID})["session"].(map[string]any)["id"].(string)
	op := "/files/" + sid + "/slots/0/"
	if list := away.must("GET", op+"list", nil); list["path"] != disk {
		t.Fatalf("应从对端的主目录开始: %v", list["path"])
	}
	away.must("POST", op+"mkdir", map[string]any{"path": "一"})
	away.waitFor("两边各有一个会话进程", 5*time.Second, func() bool { return len(away.holders()) == 1 && len(home.holders()) == 1 })
	server := home.holders()[0]

	// 对端的主进程被杀掉再启动，不输入主密码：这边自动接上，接着用。
	home.kill()
	time.Sleep(time.Second)
	if s := away.session(sid); s == nil || s["exited"] != false {
		t.Fatalf("隧道断开期间文件会话应保留: %v\n%s", s, away.log())
	}
	home.start()
	away.must("POST", op+"mkdir", map[string]any{"path": "二"})
	if got := home.holders(); len(got) != 1 || got[0] != server {
		t.Fatalf("对端提供磁盘的会话进程应是原来那个（%s），实际 %v", server, got)
	}

	// 这边的主进程重启：登录后文件会话接回来。
	away.stop()
	time.Sleep(500 * time.Millisecond)
	if len(away.holders()) != 1 || len(home.holders()) != 1 {
		t.Fatalf("主进程退出后，两边的会话进程都应留着: %v %v", away.holders(), home.holders())
	}
	away.start()
	away.must("POST", "/login", map[string]any{"password": password})
	away.waitFor("接回文件会话", 10*time.Second, func() bool { return away.session(sid) != nil })
	if s := away.session(sid); s["kind"] != "files" || s["node"] != nodeID {
		t.Fatalf("接回的会话信息不对: %v", s)
	}
	away.waitFor("接回后能用", 60*time.Second, func() bool {
		code, _ := away.do("POST", op+"mkdir", map[string]any{"path": "三"})
		return code == 200
	})
	for _, name := range []string{"一", "二", "三"} {
		if fi, err := os.Stat(filepath.Join(disk, name)); err != nil || !fi.IsDir() {
			t.Fatalf("对端磁盘上应有目录 %s", name)
		}
	}

	// 对端自己的文件日志里有别人做的操作。
	home.must("POST", "/login", map[string]any{"password": password})
	// 重启之前的在文件里，重启之后的界面上也查得到。
	home.waitFor("对端记下操作", 10*time.Second, func() bool {
		text := ""
		for _, e := range home.must("GET", "/logs?source=files&machine=local", nil)["entries"].([]any) {
			text += e.(map[string]any)["msg"].(string) + "\n"
		}
		b, _ := os.ReadFile(filepath.Join(home.dir, "files.log"))
		return strings.Contains(text, "新建目录") && strings.Contains(string(b), "另一台 Agent 打开了本机的文件") && strings.Count(string(b), "新建目录") >= 3
	})

	// 关闭：两边的会话进程都退出。
	away.must("DELETE", "/sessions/"+sid, nil)
	away.waitFor("两边的会话进程退出", 15*time.Second, func() bool { return len(away.holders()) == 0 && len(home.holders()) == 0 })
}
