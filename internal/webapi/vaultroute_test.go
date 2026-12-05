package webapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// 一台直连不上 Vaultwarden 的机器，经 Relay 完成首次配置、解锁、读写和重启后的再次解锁。
func TestVaultViaRelay(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 中转"
	email := vaulttest.Register(t, base, password)

	const token = "relay-token-0123456789"
	rs := relay.New(relay.Config{Token: token, MaxPerSource: -1, VaultUpstream: base}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rts := httptest.NewServer(rs.Handler())
	defer rts.Close()

	// home 直连，把 Relay 写进保险库。
	homeDir := t.TempDir()
	home := harnessAt(t, homeDir)
	home.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
	home.must("POST", "/login", map[string]any{"password": password})
	if info := home.must("GET", "/settings", nil)["vaultRouteInfo"].(map[string]any); info["relayKnown"] != false || info["via"] != "direct" {
		t.Fatalf("还没有配置 Relay: %v", info)
	}
	home.must("PUT", "/transport", map[string]any{"transport": "relay"})
	home.must("PUT", "/relay", map[string]any{"url": rts.URL, "token": token})
	copyFile := filepath.Join(homeDir, vaultRelayFileName)
	st, err := os.Stat(copyFile)
	if err != nil {
		t.Fatalf("保存 Relay 设置后应当有本机副本: %v", err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("副本的权限 %v，应为 0600", st.Mode().Perm())
	}
	set := home.must("GET", "/settings", nil)
	if info := set["vaultRouteInfo"].(map[string]any); set["vaultRoute"] != "auto" || info["relayKnown"] != true || info["via"] != "direct" {
		t.Fatalf("settings=%v %v", set["vaultRoute"], info)
	}
	// 探测：直连和备用线路都通。
	probe := home.must("POST", "/diag/vault", nil)
	if rp, _ := probe["relay"].(map[string]any); rp == nil || rp["ok"] != true || rp["mode"] != "http" || probe["via"] != "direct" {
		t.Fatalf("probe=%v", probe)
	}

	// away 到保险库的地址不通（没人监听的端口），只能经 Relay。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + ln.Addr().String()
	ln.Close()
	awayDir := t.TempDir()
	away := harnessAt(t, awayDir)
	away.expect("POST", "/setup", map[string]any{"serverUrl": dead, "email": email}, 503, "VAULT_UNREACHABLE")
	away.expect("POST", "/setup", map[string]any{"serverUrl": dead, "email": email, "relayUrl": rts.URL}, 400, "BAD_REQUEST")
	away.expect("POST", "/setup", map[string]any{"serverUrl": dead, "email": email, "relayUrl": rts.URL, "relayToken": "wrong"}, 502, "VAULT_RELAY_FAILED")
	if out := away.must("POST", "/setup", map[string]any{"serverUrl": dead, "email": email, "relayUrl": rts.URL, "relayToken": token}); out["via"] != "relay" {
		t.Fatalf("setup=%v", out)
	}
	source := func(dir string) string {
		b, err := os.ReadFile(filepath.Join(dir, vaultRelayFileName))
		if err != nil {
			return ""
		}
		var f vaultRelayFile
		json.Unmarshal(b, &f)
		return f.Source
	}
	if source(awayDir) != relayFromManual {
		t.Fatalf("手填的副本: %q", source(awayDir))
	}
	away.must("POST", "/login", map[string]any{"password": password})
	status := away.must("GET", "/status", nil)
	if status["online"] != true || status["vaultVia"] != "relay" {
		t.Fatalf("status=%v", status)
	}
	// 解锁之后副本改成跟着保险库走。
	if source(awayDir) != relayFromVault {
		t.Fatalf("解锁后的副本: %q", source(awayDir))
	}
	// 经 Relay 写，home 直连能读到。
	created := away.must("POST", "/assets", map[string]any{"name": "经中转新建", "host": "10.0.0.9", "port": 22, "username": "root", "password": "x"})
	id := created["id"].(string)
	home.must("POST", "/sync", nil)
	found := false
	for _, a := range home.must("GET", "/assets", nil)["assets"].([]any) {
		found = found || a.(map[string]any)["id"] == id
	}
	if !found {
		t.Fatal("经 Relay 新建的资产没有写进保险库")
	}

	// 线路的设置：只直连时同步失败转离线，只经 Relay 时恢复。
	away.expect("PUT", "/settings", map[string]any{"vaultRoute": "tor"}, 400, "BAD_REQUEST")
	away.must("PUT", "/settings", map[string]any{"vaultRoute": "direct", "vaultRetries": 0, "vaultConnectSeconds": 3})
	if code, _ := away.do("POST", "/sync", nil); code == 200 {
		t.Fatal("只直连时同步不该成功")
	}
	if away.must("GET", "/status", nil)["online"] != false {
		t.Fatal("应当转为离线")
	}
	away.must("PUT", "/settings", map[string]any{"vaultRoute": "relay"})
	away.must("POST", "/sync", nil)
	if s := away.must("GET", "/status", nil); s["online"] != true || s["vaultVia"] != "relay" {
		t.Fatalf("status=%v", s)
	}
	if rp, _ := away.must("POST", "/diag/vault", nil)["relay"].(map[string]any); rp == nil || rp["ok"] != true {
		t.Fatalf("经 Relay 的探测: %v", rp)
	}
	away.must("PUT", "/settings", map[string]any{"vaultRoute": "auto"})

	// 重启：还没解锁就要用到 Relay，靠本机的副本。
	away.ts.Close()
	away.api.Close()
	again := harnessAt(t, awayDir)
	again.must("POST", "/login", map[string]any{"password": password})
	if s := again.must("GET", "/status", nil); s["online"] != true || s["vaultVia"] != "relay" {
		t.Fatalf("重启后 status=%v", s)
	}

	// 保险库里删掉 Relay 设置，副本跟着删。
	home.must("PUT", "/transport", map[string]any{"transport": "tailscale"})
	home.must("PUT", "/relay", map[string]any{"url": "", "token": ""})
	if _, err := os.Stat(copyFile); !os.IsNotExist(err) {
		t.Fatalf("Relay 设置删掉后副本应当删除: %v", err)
	}
}
