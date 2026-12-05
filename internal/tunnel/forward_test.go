package tunnel

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func udpEcho(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, MaxDatagram)
		for {
			n, src, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			pc.WriteTo(append([]byte("echo:"), buf[:n]...), src)
		}
	}()
	return pc.LocalAddr().String()
}

// 两端都是版本 5：数据报经 udp@webssh 通道往返，边界保持不变。
func TestUDPChannel(t *testing.T) {
	e := setup(t)
	e.exit.Proxy = (&fakeProxy{}).handle
	addr := udpEcho(t)

	dc, err := e.dialer.DialUDP(context.Background(), "office", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close()
	buf := make([]byte, MaxDatagram)
	for _, msg := range []string{"a", "second packet", string(make([]byte, 1400))} {
		if err := dc.WritePacket([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		got := make(chan string, 1)
		go func() {
			n, err := dc.ReadPacket(buf)
			if err != nil {
				got <- "ERR " + err.Error()
				return
			}
			got <- string(buf[:n])
		}()
		select {
		case g := <-got:
			if g != "echo:"+msg {
				t.Fatalf("收到 %d 字节，期望 %d 字节", len(g), len(msg)+5)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("没有等到回包")
		}
	}
	caps, err := e.dialer.Caps(context.Background(), "office")
	if err != nil || !caps.UDP {
		t.Fatalf("caps=%+v err=%v", caps, err)
	}
}

// 出口节点只会旧版本：明确告诉调用方它不支持 UDP，已有的 TCP 转发不受影响。
func TestUDPUnsupportedByOldExit(t *testing.T) {
	e := setup(t) // 没有 Proxy 的出口节点只提供版本 1
	if _, err := e.dialer.DialUDP(context.Background(), "office", udpEcho(t)); !errors.Is(err, ErrUDPUnsupported) {
		t.Fatalf("err=%v", err)
	}
	conn, err := e.dialer.Dial(context.Background(), "office", echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, conn, "tcp still works")
	conn.Close()
}

// 出口节点不替别人拨自己 Agent 的端口，别的端口照常。
func TestExitRefusesOwnAgentPort(t *testing.T) {
	e := setup(t)
	agent := echoServer(t)
	_, portStr, _ := net.SplitHostPort(agent)
	port, _ := strconv.Atoi(portStr)
	e.exit.AgentPort = func() int { return port }

	var te *TargetError
	for _, host := range []string{"127.0.0.1", "localhost"} {
		_, err := e.dialer.Dial(context.Background(), "office", net.JoinHostPort(host, portStr))
		if !errors.As(err, &te) || te.Reason != reasonSelf {
			t.Fatalf("%s: err=%v", host, err)
		}
	}
	conn, err := e.dialer.Dial(context.Background(), "office", echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, conn, "other port")
	conn.Close()
}

// 禁止访问的网段对域名同样有效，检查的和拨的是同一次解析的结果。
func TestTargetsChecksResolvedAddresses(t *testing.T) {
	_, loop, _ := net.ParseCIDR("127.0.0.0/8")
	_, loop6, _ := net.ParseCIDR("::1/128")
	e := &Exit{Deny: []*net.IPNet{loop, loop6}, Log: quiet}
	if _, reason := e.targets("localhost", 80); reason != reasonDenied {
		t.Fatalf("域名解析到被禁止的地址应被拒绝，reason=%q", reason)
	}
	if _, reason := e.targets("127.0.0.1", 80); reason != reasonDenied {
		t.Fatalf("reason=%q", reason)
	}
	if ips, reason := e.targets("192.0.2.1", 80); reason != "" || len(ips) != 1 {
		t.Fatalf("ips=%v reason=%q", ips, reason)
	}
	if _, reason := e.targets("no-such-host.invalid", 80); reason != reasonNoResolve {
		t.Fatalf("reason=%q", reason)
	}
}

// 发完请求就关掉写方向、再等应答：应答要能完整送回来。
func TestHalfClose(t *testing.T) {
	e := setup(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		req, _ := io.ReadAll(c) // 读到对方关写为止
		time.Sleep(200 * time.Millisecond)
		c.Write(append([]byte("got:"), req...))
	}()
	conn, err := e.dialer.Dial(context.Background(), "office", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Write([]byte("request"))
	if err := conn.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	done := make(chan string, 1)
	go func() { b, _ := io.ReadAll(conn); done <- string(b) }()
	select {
	case got := <-done:
		if got != "got:request" {
			t.Fatalf("got %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("没有等到应答")
	}
}

// 保险库锁定后查不到节点名单：已经建好的隧道照常使用，没有隧道时不能新建。
func TestLockedKeepsExistingTunnel(t *testing.T) {
	e := setup(t)
	var locked atomic.Bool
	node := e.node.PublicKey()
	e.dialer.NodeKey = func(id string) (ssh.PublicKey, bool) {
		if locked.Load() {
			return nil, false
		}
		return node, true
	}
	e.dialer.TunnelKey = func() (ssh.Signer, error) {
		if locked.Load() {
			return nil, errors.New("locked")
		}
		return e.tunnelKey, nil
	}
	e.dialer.Locked = locked.Load
	addr := echoServer(t)
	conn, err := e.dialer.Dial(context.Background(), "office", addr)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()

	locked.Store(true)
	conn, err = e.dialer.Dial(context.Background(), "office", addr)
	if err != nil {
		t.Fatalf("锁定后应沿用已有的隧道: %v", err)
	}
	roundTrip(t, conn, "while locked")
	conn.Close()

	e.dialer.Close()
	if _, err := e.dialer.Dial(context.Background(), "office", addr); err == nil {
		t.Fatal("锁定后不应能新建隧道")
	}
}
