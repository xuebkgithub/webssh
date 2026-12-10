package node

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/relaypin"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

// 本机保存的 Relay 设置读出来时带上本机配置的邮箱；邮箱不写进节点文件。
func TestLocalRelayCarriesUser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.json")
	raw, _ := json.Marshal(Local{NodeID: "n-0123456789ab", Name: "测试",
		Relay: tunnel.RelayConfig{URL: "wss://relay.example.com", Token: "tok-0123456789abcdef", User: "不该落盘@example.com"}})
	if strings.Contains(string(raw), "不该落盘") {
		t.Fatalf("邮箱被写进了节点文件: %s", raw)
	}
	_ = os.WriteFile(path, raw, 0o600)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	m := Open(path, log)
	if l := m.Local(); l == nil || l.Relay.User != "" {
		t.Fatalf("没有设置 User 时不该有邮箱: %+v", l)
	}
	email := "alice@example.com"
	m.User = func() string { return email }
	if l := m.Local(); l.Relay.User != "alice@example.com" || l.Relay.Token != "tok-0123456789abcdef" {
		t.Fatalf("Local().Relay = %+v", l.Relay)
	}
	// 邮箱换了（重新配置了账号）之后跟着变。
	email = "bob@example.com"
	if l := m.Local(); l.Relay.User != "bob@example.com" {
		t.Fatalf("换邮箱之后 Local().Relay.User = %q", l.Relay.User)
	}
	if got := m.relayWithUser(tunnel.RelayConfig{URL: "wss://x"}); got.User != "bob@example.com" {
		t.Fatalf("出口节点用的 Relay 设置没有带邮箱: %+v", got)
	}
}

// 『证书指纹的保存与同步』的"出口节点跟上新的指纹"：出口节点按旧的指纹连不上换了证书的
// Relay；配置条目里的指纹更新、同步之后，本机节点文件里是新的指纹，它重新连上。
func TestExitFollowsNewPin(t *testing.T) {
	const token = "tok-0123456789abcdef"
	rs := relay.New(relay.Config{Token: token}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ts := httptest.NewTLSServer(rs.Handler())
	t.Cleanup(ts.Close)
	newPin := relaypin.OfCert(ts.Certificate())
	oldPin := "SHA256:" + strings.Repeat("A", 43)
	url := "wss://" + strings.TrimPrefix(ts.URL, "https://")

	acc := &Account{Version: 1, Transport: TransportRelay, Relay: tunnel.RelayConfig{URL: url, Token: token, Pin: oldPin}}
	if _, err := acc.EnsureTunnelKey(); err != nil {
		t.Fatal(err)
	}
	identity, hostPub, err := newKey("test node")
	if err != nil {
		t.Fatal(err)
	}
	acc.Nodes = []Entry{{ID: "n-0123456789ab", Name: "出口", HostKey: hostPub}}
	path := filepath.Join(t.TempDir(), "node.json")
	raw, _ := json.Marshal(Local{NodeID: "n-0123456789ab", Name: "出口", IdentityKey: identity, TunnelPub: acc.TunnelPub(),
		Transport: TransportRelay, Relay: acc.Relay})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	m := Open(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.Start("test")
	t.Cleanup(m.Close)
	waitUntil(t, func() bool { return strings.Contains(m.Status().Error, "指纹") })

	acc.Relay.Pin = newPin
	if m.Reconcile(acc) {
		t.Fatal("不需要重新登记")
	}
	b, _ := os.ReadFile(path)
	var saved Local
	if json.Unmarshal(b, &saved) != nil || saved.Relay.Pin != newPin {
		t.Fatalf("本机节点文件里应是新的指纹:\n%s", b)
	}
	waitUntil(t, func() bool { return m.Status().Connected })
}

func waitUntil(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}
