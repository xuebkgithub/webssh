package tunnel

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/relay"
)

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// echoServer 是隧道另一头的“目标主机”。
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	return ln.Addr().String()
}

type env struct {
	relay     *relay.Server
	relayCfg  RelayConfig
	srv       *httptest.Server
	node      ssh.Signer
	tunnelKey ssh.Signer
	exit      *Exit
	dialer    *Dialer
	stopExit  context.CancelFunc
}

func setup(t *testing.T) *env {
	t.Helper()
	rs := relay.New(relay.Config{Token: "secret-token"}, quiet)
	rs.Version = "1.2.3"
	srv := httptest.NewServer(rs.Handler())
	t.Cleanup(srv.Close)
	e := &env{relay: rs, srv: srv, node: newSigner(t), tunnelKey: newSigner(t)}
	e.relayCfg = RelayConfig{URL: "ws" + strings.TrimPrefix(srv.URL, "http"), Token: "secret-token"}
	e.exit = &Exit{NodeID: "office", Relay: e.relayCfg, HostKey: e.node, TunnelPub: e.tunnelKey.PublicKey(), Version: "t", Log: quiet}
	ctx, cancel := context.WithCancel(context.Background())
	e.stopExit = cancel
	t.Cleanup(cancel)
	go e.exit.Run(ctx)
	e.dialer = &Dialer{
		Transport: RelayTransport(func() RelayConfig { return e.relayCfg }),
		TunnelKey: func() (ssh.Signer, error) { return e.tunnelKey, nil },
		NodeKey: func(id string) (ssh.PublicKey, bool) {
			if id == "office" || id == "ghost" {
				return e.node.PublicKey(), true
			}
			return nil, false
		},
	}
	t.Cleanup(e.dialer.Close)
	waitFor(t, func() bool { return e.exit.Status().Connected })
	return e
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}

func roundTrip(t *testing.T, c net.Conn, msg string) {
	t.Helper()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != msg {
		t.Fatalf("回显不一致: %q", buf)
	}
}

func TestTunnelEndToEnd(t *testing.T) {
	e := setup(t)
	target := echoServer(t)
	ctx := context.Background()

	c1, err := e.dialer.Dial(ctx, "office", target)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c1, "hello through relay")
	// 第二条连接复用同一条隧道。
	c2, err := e.dialer.Dial(ctx, "office", target)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c2, "second")
	if n := e.dialer.Active(); n != 1 {
		t.Fatalf("隧道数 = %d，应复用为 1", n)
	}
	waitFor(t, func() bool { return e.exit.Tunnels() == 1 })
	// 大块数据。
	big := strings.Repeat("x", 3<<20)
	go c1.Write([]byte(big))
	c1.SetDeadline(time.Now().Add(20 * time.Second))
	if n, err := io.CopyN(io.Discard, c1, int64(len(big))); err != nil {
		t.Fatalf("大块数据只收到 %d: %v", n, err)
	}
	c1.Close()
	c2.Close()

	st, err := QueryRelay(ctx, e.relayCfg)
	if err != nil {
		t.Fatal(err)
	}
	if st.Version != "1.2.3" || len(st.Nodes) != 1 || st.Nodes[0].ID != "office" {
		t.Fatalf("节点列表不对: %+v", st)
	}
}

// 探测：没有隧道时新建一条、探测完关掉；有隧道时复用，并且记下往返时间；保活也会记。
func TestTunnelPing(t *testing.T) {
	old := clientKeepalive
	clientKeepalive = 50 * time.Millisecond
	defer func() { clientKeepalive = old }()
	e := setup(t)
	ctx := context.Background()
	if e.dialer.RTT("office") != 0 {
		t.Fatal("没有隧道时不该有往返时间")
	}
	res, err := e.dialer.Ping(ctx, "office")
	if err != nil || res.Reused || res.RTT <= 0 || res.Setup <= 0 {
		t.Fatalf("第一次探测: %+v %v", res, err)
	}
	if n := e.dialer.Active(); n != 0 {
		t.Fatalf("只为探测建的隧道探测完应当关掉，还剩 %d 条", n)
	}
	c, err := e.dialer.Dial(ctx, "office", echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	res, err = e.dialer.Ping(ctx, "office")
	if err != nil || !res.Reused || res.RTT <= 0 || res.Setup != 0 {
		t.Fatalf("有隧道时的探测: %+v %v", res, err)
	}
	if e.dialer.RTT("office") <= 0 || e.dialer.Active() != 1 {
		t.Fatalf("探测后应当记下往返时间，隧道还在: rtt=%v active=%d", e.dialer.RTT("office"), e.dialer.Active())
	}
	// 保活量到的值会覆盖它。
	e.dialer.mu.Lock()
	tn := e.dialer.tunnels["office"]
	e.dialer.mu.Unlock()
	tn.rtt.Store(0)
	waitFor(t, func() bool { return e.dialer.RTT("office") > 0 })
	if _, err := e.dialer.Ping(ctx, "ghost"); !errors.Is(err, ErrNodeOffline) {
		t.Fatalf("不存在的节点: %v", err)
	}
}

func TestTunnelErrors(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// 节点不在线。
	if _, err := e.dialer.Dial(ctx, "ghost", "127.0.0.1:1"); !errors.Is(err, ErrNodeOffline) {
		t.Fatalf("离线节点: %v", err)
	}
	// 出口节点连不上目标：隧道是通的，错误要能区分。
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	closed := ln.Addr().String()
	ln.Close()
	var te *TargetError
	if _, err := e.dialer.Dial(ctx, "office", closed); !errors.As(err, &te) {
		t.Fatalf("目标不可达: %v", err)
	}
	// 令牌错误。
	bad := &Dialer{TunnelKey: e.dialer.TunnelKey, NodeKey: e.dialer.NodeKey,
		Transport: RelayTransport(func() RelayConfig { return RelayConfig{URL: e.relayCfg.URL, Token: "wrong"} })}
	if _, err := bad.Dial(ctx, "office", closed); !errors.Is(err, ErrRelayUnavailable) {
		t.Fatalf("令牌错误: %v", err)
	}
	if _, err := QueryRelay(ctx, RelayConfig{URL: e.relayCfg.URL, Token: "wrong"}); !errors.Is(err, ErrRelayUnavailable) {
		t.Fatalf("令牌错误（查询）: %v", err)
	}
}

func TestTunnelMutualAuth(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	target := echoServer(t)

	// 发起端拿着别的隧道密钥：出口节点拒绝。
	stranger := &Dialer{Transport: e.dialer.Transport, NodeKey: e.dialer.NodeKey,
		TunnelKey: func() (ssh.Signer, error) { return newSigner(t), nil }}
	defer stranger.Close()
	if _, err := stranger.Dial(ctx, "office", target); !errors.Is(err, ErrTunnelAuth) {
		t.Fatalf("陌生隧道密钥: %v", err)
	}
	// 保险库里登记的节点公钥和实际不符（有人冒充节点）：发起端拒绝，不发送任何东西。
	other := newSigner(t).PublicKey()
	fooled := &Dialer{Transport: e.dialer.Transport, TunnelKey: e.dialer.TunnelKey,
		NodeKey: func(string) (ssh.PublicKey, bool) { return other, true }}
	defer fooled.Close()
	if _, err := fooled.Dial(ctx, "office", target); !errors.Is(err, ErrTunnelAuth) {
		t.Fatalf("节点公钥不符: %v", err)
	}
	if e.exit.Tunnels() != 0 {
		t.Fatal("认证失败后不应留下隧道")
	}
}

func TestTunnelDenyList(t *testing.T) {
	e := setup(t)
	_, loop, _ := net.ParseCIDR("127.0.0.0/8")
	e.exit.Deny = []*net.IPNet{loop}
	var te *TargetError
	if _, err := e.dialer.Dial(context.Background(), "office", echoServer(t)); !errors.As(err, &te) {
		t.Fatalf("禁止网段: %v", err)
	}
}

// 出口节点重启后，发起端下一次连接自动重建隧道。
func TestTunnelRebuildAfterExitRestart(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	target := echoServer(t)
	c, err := e.dialer.Dial(ctx, "office", target)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c, "before")
	e.stopExit()
	waitFor(t, func() bool { return e.dialer.Active() == 0 })
	c.Close()

	again := &Exit{NodeID: "office", Relay: e.relayCfg, HostKey: e.node, TunnelPub: e.tunnelKey.PublicKey(), Log: quiet}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go again.Run(rctx)
	waitFor(t, func() bool { return again.Status().Connected })
	var c2 net.Conn
	waitFor(t, func() bool { c2, err = e.dialer.Dial(ctx, "office", target); return err == nil })
	roundTrip(t, c2, "after")
	c2.Close()
}

// 不经 Relay：出口节点在一个普通监听器上接受连接，发起端用自定义传输直接拨它。
// 内嵌 Tailscale 的传输走的就是这条路。
func TestTunnelOverListener(t *testing.T) {
	node, tunnelKey := newSigner(t), newSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var busy atomic.Bool
	exit := &Exit{NodeID: "office", HostKey: node, TunnelPub: tunnelKey.PublicKey(), Log: quiet,
		Busy: busy.Load}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- exit.Listen(ctx, ln) }()
	waitFor(t, func() bool { return exit.Status().Connected })

	direct := func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", ln.Addr().String())
	}
	newDialer := func(key ssh.Signer) *Dialer {
		d := &Dialer{Transport: direct,
			TunnelKey: func() (ssh.Signer, error) { return key, nil },
			NodeKey:   func(string) (ssh.PublicKey, bool) { return node.PublicKey(), true }}
		t.Cleanup(d.Close)
		return d
	}
	target := echoServer(t)

	d := newDialer(tunnelKey)
	c, err := d.Dial(ctx, "office", target)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c, "hello")
	if exit.Tunnels() != 1 {
		t.Fatalf("隧道数量 = %d，应为 1", exit.Tunnels())
	}
	c.Close()

	// 认证规则与经 Relay 时相同。
	if _, err := newDialer(newSigner(t)).Dial(ctx, "office", target); !errors.Is(err, ErrTunnelAuth) {
		t.Fatalf("陌生隧道密钥: %v", err)
	}
	// 忙碌时拒绝新的隧道，已有的不受影响。
	busy.Store(true)
	if _, err := newDialer(tunnelKey).Dial(ctx, "office", target); err == nil {
		t.Fatal("忙碌时不应接受新的隧道")
	}
	c, err = d.Dial(ctx, "office", target)
	if err != nil {
		t.Fatalf("已有隧道应继续可用: %v", err)
	}
	roundTrip(t, c, "still")
	c.Close()

	// 停止后监听器关闭，已有隧道随之断开。
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Listen 返回 %v", err)
	}
	waitFor(t, func() bool { return exit.Tunnels() == 0 && !exit.Status().Connected })
	if _, err := net.Dial("tcp", ln.Addr().String()); err == nil {
		t.Fatal("停止后不应还能连上")
	}
}
