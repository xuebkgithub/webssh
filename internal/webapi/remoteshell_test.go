//go:build !windows

package webapi

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// 远程终端：home 打开开关后，away 能列出并打开 home 机器上的 shell；隧道断了能续上；
// home 关掉开关时已开的终端结束，之后打不开。开关只能在 home 自己的界面上改。
func TestRemoteShell(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	base := vaulttest.LocalServer(t)
	const password = "master password 远程终端"
	email := vaulttest.Register(t, base, password)

	const token = "relay-token-0123456789"
	rs := relay.New(relay.Config{Token: token}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rts := httptest.NewUnstartedServer(rs.Handler())
	tracked := &trackingListener{Listener: rts.Listener}
	rts.Listener = tracked
	rts.Start()
	defer rts.Close()

	home, away := harnessAt(t, t.TempDir()), harnessAt(t, t.TempDir())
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

	// 只数能新开终端的（shell 为真）。在线的 Agent 默认允许查看和接入它的会话，所以它本来就在
	// 列表里，只是 shell 为假：那是另一项功能，见 TestPeerSessions。
	remotes := func() []any {
		var out []any
		for _, r := range away.must("GET", "/terminals?refresh=1", nil)["remotes"].([]any) {
			if r.(map[string]any)["shell"] == true {
				out = append(out, r)
			}
		}
		return out
	}
	open := map[string]any{"kind": "remote", "node": nodeID, "cols": 100, "rows": 30}

	// 默认关闭：列表里没有，硬要打开被拒绝。问完功能不留隧道。
	if got := remotes(); len(got) != 0 {
		t.Fatalf("默认不应列出远程终端: %v", got)
	}
	if n := away.api.dialer.Active(); n != 0 {
		t.Fatalf("只是查询功能，不应留下隧道（%d 条）", n)
	}
	away.expect("POST", "/sessions", open, 403, "REMOTE_SHELL_DISABLED")
	away.expect("POST", "/sessions", map[string]any{"kind": "remote", "node": "nope"}, 404, "NODE_OFFLINE")

	// 开关只能在 home 自己的浏览器里改。
	var lan atomic.Bool
	home.api.fromThisMachine = func(*http.Request) bool { return !lan.Load() }
	lan.Store(true)
	home.expect("PUT", "/settings", map[string]any{"remoteShell": true}, 403, "LOCAL_ONLY")
	lan.Store(false)
	if st := home.must("PUT", "/settings", map[string]any{"remoteShell": true}); st["remoteShell"] != true {
		t.Fatalf("设置: %v", st)
	}

	got := remotes()
	if len(got) != 1 || got[0].(map[string]any)["node"] != nodeID || got[0].(map[string]any)["name"] != "家里" {
		t.Fatalf("应列出 home: %v", got)
	}
	info := away.must("POST", "/sessions", open)["session"].(map[string]any)
	sid := info["id"].(string)
	if info["kind"] != "remote" || info["path"] != nodeID || info["title"] != "终端 · 家里" {
		t.Fatalf("会话信息: %v", info)
	}
	ws := away.stream(sid)
	send(t, ws, "echo remote-$((30+4)); stty size\n")
	if out, _ := readUntil(t, ws, "30 100"); !strings.Contains(out, "remote-34") {
		t.Fatalf("输出不对: %q", out)
	}
	// 窗口尺寸传到对端的伪终端。
	if err := ws.Write(t.Context(), 1, []byte(`{"t":"resize","cols":120,"rows":40}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	send(t, ws, "stty size\n")
	readUntil(t, ws, "40 120")

	// 隧道被掐断：终端还在，自己重新接上，之后照常使用。断开期间的输入不补发
	// （和接入另一台 Agent 的会话是同一条规则，见 TestRemoteShellHostDirect）。
	tracked.killAll()
	waitReattached(t, ws, 30*time.Second)
	send(t, ws, "echo sur-$((1+1))vived\n")
	readUntilWithin(t, ws, "sur-2vived", 30*time.Second)

	// home 关掉开关：已开的终端结束，之后列不出、打不开。
	home.must("PUT", "/settings", map[string]any{"remoteShell": false})
	eventually(t, "远程终端结束", func() bool {
		for _, s := range away.must("GET", "/sessions", nil)["sessions"].([]any) {
			if m := s.(map[string]any); m["id"] == sid {
				return m["exited"] == true && m["exitError"] != nil
			}
		}
		return false
	})
	if got := remotes(); len(got) != 0 {
		t.Fatalf("关掉后不应再列出: %v", got)
	}
	away.expect("POST", "/sessions", open, 403, "REMOTE_SHELL_DISABLED")

	// shell 自己退出：是正常结束，带退出码。
	home.must("PUT", "/settings", map[string]any{"remoteShell": true})
	sid = away.must("POST", "/sessions", open)["session"].(map[string]any)["id"].(string)
	ws = away.stream(sid)
	send(t, ws, "exit 5\n")
	eventually(t, "shell 退出", func() bool {
		for _, s := range away.must("GET", "/sessions", nil)["sessions"].([]any) {
			if m := s.(map[string]any); m["id"] == sid {
				return m["exited"] == true && m["exitCode"] == float64(5) && m["exitError"] == nil
			}
		}
		return false
	})
}
