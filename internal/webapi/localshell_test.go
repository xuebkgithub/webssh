//go:build !windows

package webapi

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// 本机终端：默认关闭；开关只能在本机改；局域网设备要另一个开关；关掉开关时结束已开的终端。
func TestLocalShell(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	base := vaulttest.LocalServer(t)
	const password = "master password 本机终端"
	email := vaulttest.Register(t, base, password)
	h := newHarness(t)
	var lan atomic.Bool
	h.api.fromThisMachine = func(*http.Request) bool { return !lan.Load() }
	h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
	h.must("POST", "/login", map[string]any{"password": password})

	open := map[string]any{"kind": "local", "cols": 90, "rows": 20}
	if h.must("GET", "/status", nil)["localShell"] != false {
		t.Fatal("本机终端默认应关闭")
	}
	h.expect("POST", "/sessions", open, 403, "LOCAL_SHELL_DISABLED")

	// 局域网里的浏览器不能改开关。
	lan.Store(true)
	h.expect("PUT", "/settings", map[string]any{"localShell": true}, 403, "LOCAL_ONLY")
	if st := h.must("GET", "/settings", nil); st["localShell"] != false || st["localShellEditable"] != false {
		t.Fatalf("设置不对: %v", st)
	}
	// 不涉及这两个开关的修改不受影响。
	h.must("PUT", "/settings", map[string]any{"sessionKeepMinutes": 30, "localShell": false})

	lan.Store(false)
	h.must("PUT", "/settings", map[string]any{"localShell": true})
	if h.must("GET", "/status", nil)["localShell"] != true {
		t.Fatal("打开后本机应可用")
	}
	res := h.must("POST", "/sessions", open)
	info := res["session"].(map[string]any)
	sid := info["id"].(string)
	if info["path"] != "local" || info["title"] == "" {
		t.Fatalf("会话信息不对: %v", info)
	}
	ws := h.stream(sid)
	send(t, ws, "echo local-$((20+3)); stty size\n")
	if out, _ := readUntil(t, ws, "20 90"); !strings.Contains(out, "local-23") {
		t.Fatalf("输出不对: %q", out)
	}
	ws.CloseNow()

	// 局域网里的浏览器：看不到、连不上、关不掉、也开不了。
	lan.Store(true)
	if h.must("GET", "/status", nil)["localShell"] != false {
		t.Fatal("局域网设备不应可用")
	}
	if n := len(h.must("GET", "/sessions", nil)["sessions"].([]any)); n != 0 {
		t.Fatalf("局域网设备不应看到本机终端，看到了 %d 个", n)
	}
	h.expect("POST", "/sessions", open, 403, "LOCAL_SHELL_DISABLED")
	h.expect("DELETE", "/sessions/"+sid, nil, 404, "SESSION_GONE")
	if status, _ := h.do("GET", "/sessions/"+sid+"/stream", nil); status != 404 {
		t.Fatalf("局域网设备附着本机终端应为 404，实际 %d", status)
	}

	// 打开第二个开关后局域网设备可以用。
	lan.Store(false)
	h.must("PUT", "/settings", map[string]any{"localShellLan": true})
	lan.Store(true)
	if n := len(h.must("GET", "/sessions", nil)["sessions"].([]any)); n != 1 {
		t.Fatalf("应看到 1 个会话，实际 %d", n)
	}
	ws = h.stream(sid)
	readUntil(t, ws, "local-23")
	ws.CloseNow()

	// 关掉开关：已开的本机终端结束。
	lan.Store(false)
	h.must("PUT", "/settings", map[string]any{"localShell": false})
	deadline := time.Now().Add(5 * time.Second)
	for len(h.must("GET", "/sessions", nil)["sessions"].([]any)) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("关掉开关后本机终端还在")
		}
		time.Sleep(50 * time.Millisecond)
	}
	h.expect("POST", "/sessions", open, 403, "LOCAL_SHELL_DISABLED")
}
