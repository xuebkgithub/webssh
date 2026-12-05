package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"testing"

	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// 管理接口：只在内部套接字上、要令牌；通过后算已登录、算本机；需要保险库的操作仍要解锁。
func TestAdminInterface(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 管理接口"
	email := vaulttest.Register(t, base, password)
	h := newHarness(t)
	// 模拟局域网来的浏览器：只有管理接口算本机。
	h.api.fromThisMachine = func(r *http.Request) bool { return fromAdmin(r) }
	if err := h.api.ListenInternal(); err != nil {
		t.Fatal(err)
	}
	socket := h.api.internal.socket
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}}}
	admin := func(token, method, path string, body any) (int, map[string]any) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			json.NewEncoder(&buf).Encode(body)
		}
		req, _ := http.NewRequest(method, "http://agent"+ipc.PathAdmin+path, &buf)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	secret, err := ipc.ReadSecret(h.api.cfg.Dir())
	if err != nil {
		t.Fatal(err)
	}
	token := ipc.AdminToken(secret)

	// 没有令牌、令牌不对、拿会话进程的令牌来用，都不行。
	for _, bad := range []string{"", "wrong", ipc.Token(secret, "admin")} {
		if code, _ := admin(bad, "GET", "/settings", nil); code != http.StatusUnauthorized {
			t.Fatalf("令牌 %q 应被拒绝，得到 %d", bad, code)
		}
	}
	// 对外的端口上没有管理接口。
	req, _ := http.NewRequest("GET", h.ts.URL+ipc.PathAdmin+"/settings", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if resp, err := http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	} else if resp.Body.Close(); resp.StatusCode == http.StatusOK {
		t.Fatal("对外的端口不应提供管理接口")
	}

	// 不用登录就能读设置；算本机，可以改终端的开关。
	code, st := admin(token, "GET", "/settings", nil)
	if code != http.StatusOK || st["localShellEditable"] != true {
		t.Fatalf("读设置: %d %v", code, st)
	}
	if code, st = admin(token, "PUT", "/settings", map[string]any{"remoteShell": true}); code != http.StatusOK || st["remoteShell"] != true {
		t.Fatalf("改开关: %d %v", code, st)
	}
	if code, _ = admin(token, "POST", "/setup", map[string]any{"serverUrl": base, "email": email}); code != http.StatusOK {
		t.Fatalf("setup: %d", code)
	}
	// 需要保险库的操作在解锁前被拒绝。
	if code, out := admin(token, "GET", "/nodes", nil); code == http.StatusOK || out["code"] != "VAULT_LOCKED" {
		t.Fatalf("锁定时列节点: %d %v", code, out)
	}
	if code, out := admin(token, "POST", "/login", map[string]any{"password": "不对的密码"}); code == http.StatusOK || out["code"] != "LOGIN_FAILED" {
		t.Fatalf("错误的主密码: %d %v", code, out)
	}
	h.api.mu.Lock()
	h.api.loginBlocked = h.api.loginBlocked.AddDate(-1, 0, 0)
	h.api.mu.Unlock()
	if code, out := admin(token, "POST", "/login", map[string]any{"password": password}); code != http.StatusOK {
		t.Fatalf("登录: %d %v", code, out)
	}
	if code, out := admin(token, "GET", "/nodes", nil); code != http.StatusOK {
		t.Fatalf("解锁后列节点: %d %v", code, out)
	}
	if code, st := admin(token, "GET", "/status", nil); code != http.StatusOK || st["unlocked"] != true || st["authenticated"] != true {
		t.Fatalf("状态: %d %v", code, st)
	}
	// 同样的修改，局域网来的浏览器即使登录了也不行。
	h.must("POST", "/login", map[string]any{"password": password})
	h.expect("PUT", "/settings", map[string]any{"remoteShell": false}, 403, "LOCAL_ONLY")

	// 命令行能打开本机磁盘，哪怕"本机终端"的开关关着；它开的文件会话浏览器看不到、碰不了。
	t.Setenv("HOME", t.TempDir())
	h.expect("POST", "/files", map[string]any{"local": true}, 403, "LOCAL_SHELL_DISABLED")
	code, out := admin(token, "POST", "/files", map[string]any{"local": true})
	if code != http.StatusCreated {
		t.Fatalf("命令行打开本机磁盘: %d %v", code, out)
	}
	info := out["session"].(map[string]any)
	sid := info["id"].(string)
	if info["by"] != "cli" {
		t.Fatalf("应记着是命令行开的: %v", info)
	}
	if code, out := admin(token, "GET", "/files/"+sid+"/slots/0/list", nil); code != http.StatusOK {
		t.Fatalf("命令行列目录: %d %v", code, out)
	}
	if list := h.must("GET", "/sessions", nil)["sessions"].([]any); len(list) != 0 {
		t.Fatalf("浏览器不该看到命令行开的会话: %v", list)
	}
	h.expect("GET", "/files/"+sid+"/slots/0/list", nil, 404, "SESSION_GONE")
	if _, out := admin(token, "GET", "/sessions", nil); len(out["sessions"].([]any)) != 1 {
		t.Fatalf("命令行自己看得到: %v", out)
	}
	if code, _ := admin(token, "DELETE", "/sessions/"+sid, nil); code != http.StatusOK {
		t.Fatalf("关闭: %d", code)
	}
}
