package node

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
