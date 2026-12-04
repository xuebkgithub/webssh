package ipc

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xuebkgithub/webssh/internal/sshx"
)

func TestErrorRoundTrip(t *testing.T) {
	for _, sentinel := range []error{
		sshx.ErrAuthFailed, sshx.ErrNoCredential, sshx.ErrBadPrivateKey,
		sshx.ErrDialTimeout, sshx.ErrUnreachable, sshx.ErrHandshake, context.Canceled,
	} {
		got := EncodeError(fmt.Errorf("%w: 细节", sentinel)).Decode()
		if !errors.Is(got, sentinel) {
			t.Errorf("%v 往返后变成 %v", sentinel, got)
		}
	}
	// 带细节的种类，细节要保留。
	got := EncodeError(fmt.Errorf("%w: connection refused", sshx.ErrUnreachable)).Decode()
	if !strings.Contains(got.Error(), "connection refused") {
		t.Errorf("细节丢失: %v", got)
	}

	var hk *sshx.HostKeyError
	err := EncodeError(&sshx.HostKeyError{Mismatch: true, Key: "ssh-ed25519 AAAA", Fingerprint: "SHA256:x"}).Decode()
	if !errors.As(err, &hk) || !hk.Mismatch || hk.Key != "ssh-ed25519 AAAA" || hk.Fingerprint != "SHA256:x" {
		t.Errorf("主机密钥错误往返后不对: %#v", err)
	}

	if e := EncodeError(errors.New("别的")); e.Kind != "other" || !strings.Contains(e.Decode().Error(), "别的") {
		t.Errorf("未知错误: %#v", e)
	}
}

func TestToken(t *testing.T) {
	dir := t.TempDir()
	a, err := LoadSecret(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadSecret(dir)
	if err != nil || string(a) != string(b) {
		t.Fatalf("第二次读到的密钥不一样: %v", err)
	}
	tok := Token(a, "s1")
	if !CheckToken(a, "s1", tok) {
		t.Error("自己的令牌没有通过")
	}
	if CheckToken(a, "s2", tok) || CheckToken(a, "s1", "") {
		t.Error("别的会话的令牌或空令牌通过了")
	}
}

func TestSocketPath(t *testing.T) {
	if got := SocketPath("/var/lib/webssh"); got != filepath.Join("/var/lib/webssh", "agent.sock") {
		t.Errorf("短路径: %s", got)
	}
	deep := "/" + strings.Repeat("d", 120)
	got := SocketPath(deep)
	if len(got) > 100 || got != SocketPath(deep) || got == SocketPath(deep+"x") {
		t.Errorf("长路径: %s", got)
	}
}
