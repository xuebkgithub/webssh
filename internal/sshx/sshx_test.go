package sshx

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/sshx/sshtest"
)

func newKey(t *testing.T) (ssh.Signer, ed25519.PrivateKey) {
	t.Helper()
	return sshtest.NewKey(t)
}

func startServer(t *testing.T, password string, authorized ssh.PublicKey) *sshtest.Server {
	t.Helper()
	return sshtest.Start(t, password, authorized)
}

func dial(t *testing.T, s *sshtest.Server, tg Target) (*ssh.Client, string, error) {
	t.Helper()
	conn, err := DialTCP(context.Background(), s.Addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return Connect(context.Background(), conn, s.Addr, tg)
}

func TestHostKeyFlow(t *testing.T) {
	s := startServer(t, "pw", nil)
	want := FormatHostKey(s.HostKey.PublicKey())
	fp := ssh.FingerprintSHA256(s.HostKey.PublicKey())

	// 首次连接：返回指纹，不发送凭据。
	_, _, err := dial(t, s, Target{User: "u", Password: "pw"})
	var hk *HostKeyError
	if !errors.As(err, &hk) || hk.Mismatch || hk.Key != want || hk.Fingerprint != fp {
		t.Fatalf("应返回未知主机公钥，得到 %v", err)
	}
	if n := s.AuthAttempts.Load(); n != 0 {
		t.Fatalf("公钥未确认前不应发送凭据，服务器收到 %d 次认证", n)
	}

	// 用户确认的指纹不对：仍然拒绝。
	_, _, err = dial(t, s, Target{User: "u", Password: "pw", AcceptFingerprint: "SHA256:wrong"})
	if !errors.As(err, &hk) || s.AuthAttempts.Load() != 0 {
		t.Fatalf("指纹不符应拒绝，得到 %v", err)
	}

	// 确认正确的指纹：连接成功并返回公钥。
	c, got, err := dial(t, s, Target{User: "u", Password: "pw", AcceptFingerprint: fp})
	if err != nil || got != want {
		t.Fatalf("确认后应成功: %v", err)
	}
	c.Close()

	// 已信任的公钥一致：成功。带注释的写法也接受。
	c, _, err = dial(t, s, Target{User: "u", Password: "pw", KnownHostKey: want + " comment"})
	if err != nil {
		t.Fatal(err)
	}
	c.Close()

	// 已信任的公钥不一致：停止，不发送凭据。
	other, _ := newKey(t)
	before := s.AuthAttempts.Load()
	_, _, err = dial(t, s, Target{User: "u", Password: "pw", KnownHostKey: FormatHostKey(other.PublicKey())})
	if !errors.As(err, &hk) || !hk.Mismatch {
		t.Fatalf("应返回公钥不一致，得到 %v", err)
	}
	if s.AuthAttempts.Load() != before {
		t.Fatal("公钥不一致时不应发送凭据")
	}
}

func TestAuth(t *testing.T) {
	clientSigner, clientPriv := newKey(t)
	s := startServer(t, "pw", clientSigner.PublicKey())
	known := FormatHostKey(s.HostKey.PublicKey())

	// 密码错误：明确报错。
	_, _, err := dial(t, s, Target{User: "u", Password: "bad", KnownHostKey: known})
	if !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("应返回认证失败，得到 %v", err)
	}

	// 没有任何凭据。
	_, _, err = dial(t, s, Target{User: "u", KnownHostKey: known})
	if !errors.Is(err, ErrNoCredential) {
		t.Fatalf("得到 %v", err)
	}

	// 不带口令的私钥。
	plain, _ := ssh.MarshalPrivateKey(clientPriv, "")
	c, _, err := dial(t, s, Target{User: "u", PrivateKey: string(pem.EncodeToMemory(plain)), KnownHostKey: known})
	if err != nil {
		t.Fatalf("私钥登录失败: %v", err)
	}
	c.Close()

	// 带口令的私钥：口令正确、缺失、错误。
	enc, _ := ssh.MarshalPrivateKeyWithPassphrase(clientPriv, "", []byte("口令"))
	encPEM := string(pem.EncodeToMemory(enc))
	c, _, err = dial(t, s, Target{User: "u", PrivateKey: encPEM, Passphrase: "口令", KnownHostKey: known})
	if err != nil {
		t.Fatalf("带口令的私钥登录失败: %v", err)
	}
	c.Close()
	for _, pass := range []string{"", "wrong"} {
		_, _, err = dial(t, s, Target{User: "u", PrivateKey: encPEM, Passphrase: pass, KnownHostKey: known})
		if !errors.Is(err, ErrBadPrivateKey) {
			t.Fatalf("口令 %q 应失败，得到 %v", pass, err)
		}
	}
	if _, _, err = dial(t, s, Target{User: "u", PrivateKey: "not a key", KnownHostKey: known}); !errors.Is(err, ErrBadPrivateKey) {
		t.Fatalf("得到 %v", err)
	}
}

func TestShell(t *testing.T) {
	s := startServer(t, "pw", nil)
	c, _, err := dial(t, s, Target{User: "u", Password: "pw", KnownHostKey: FormatHostKey(s.HostKey.PublicKey())})
	if err != nil {
		t.Fatal(err)
	}
	sh, err := StartShell(c, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	r := bufio.NewReader(sh)
	expect := func(want string) {
		t.Helper()
		line, err := r.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != want {
			t.Fatalf("期望 %q，得到 %q (%v)", want, line, err)
		}
	}
	io.WriteString(sh, "hello\n")
	expect("echo:hello")
	if err := sh.Resize(100, 30); err != nil {
		t.Fatal(err)
	}
	expect("size:100x30")
	io.WriteString(sh, "exit\n")
	code, err := sh.Wait()
	if err != nil || code != 7 {
		t.Fatalf("退出码应为 7，得到 %d %v", code, err)
	}
}

func TestDialErrors(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	if _, err := DialTCP(context.Background(), addr, time.Second); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("应返回不可达，得到 %v", err)
	}
	// 192.0.2.0/24 是文档保留网段，不会有响应。
	if _, err := DialTCP(context.Background(), "192.0.2.1:22", 300*time.Millisecond); !errors.Is(err, ErrDialTimeout) && !errors.Is(err, ErrUnreachable) {
		t.Fatalf("得到 %v", err)
	}
}
