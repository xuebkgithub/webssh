package webapi

import (
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

// 保险库中转用的 Relay 副本带着证书指纹，只换了指纹也算 Relay 设置变了；重启后读回来还在。
func TestVaultRelayCopyCarriesPin(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	pinA, pinB := "SHA256:"+strings.Repeat("A", 43), "SHA256:"+strings.Repeat("B", 43)
	acc := &node.Account{Relay: tunnel.RelayConfig{URL: "wss://192.0.2.10:8443", Token: "tok-0123456789abcdef", Pin: pinA}}
	s.refreshVaultRelay(acc)
	if rr, ok := s.vaultRelay(); !ok || rr.Pin != pinA {
		t.Fatalf("副本里应有指纹: %+v", rr)
	}
	acc.Relay.Pin = pinB
	s.refreshVaultRelay(acc)
	if rr, _ := s.vaultRelay(); rr.Pin != pinB {
		t.Fatalf("只换了指纹，副本应跟着变: %+v", rr)
	}
	b, _ := os.ReadFile(cfg.Path(vaultRelayFileName))
	if !strings.Contains(string(b), pinB) {
		t.Fatalf("本机文件里应有新的指纹:\n%s", b)
	}
	s2 := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s2.loadVaultRelay()
	if rr, _ := s2.vaultRelay(); rr.Pin != pinB {
		t.Fatalf("重启后读回来的副本应有指纹: %+v", rr)
	}
}
