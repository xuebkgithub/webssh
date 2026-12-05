package forward

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"
)

func echoTCP(t *testing.T) string {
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

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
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
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != msg {
		t.Fatalf("got %q err=%v", buf, err)
	}
}

// directManager 的"出口节点"就是本机：直接拨。dialed 记下每次要连的目标。
func directManager(dialed *[]string) *Manager {
	var mu sync.Mutex
	return &Manager{
		DialTCP: func(ctx context.Context, _ Spec, addr string) (net.Conn, error) {
			mu.Lock()
			if dialed != nil {
				*dialed = append(*dialed, addr)
			}
			mu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		},
		DialUDP: func(_ context.Context, _ Spec, addr string) (PacketConn, error) {
			ua, err := net.ResolveUDPAddr("udp", addr)
			if err != nil {
				return nil, err
			}
			c, err := net.DialUDP("udp", nil, ua)
			if err != nil {
				return nil, err
			}
			return DirectUDP(c), nil
		},
	}
}

func TestTCPForward(t *testing.T) {
	m := directManager(nil)
	defer m.Close()
	spec := Spec{ID: "a1", Kind: KindTCP, Target: echoTCP(t), Port: freePort(t)}
	if err := m.Start(spec); err != nil {
		t.Fatal(err)
	}
	if spec.Addr() != "127.0.0.1:"+strconv.Itoa(spec.Port) {
		t.Fatalf("默认应只绑回环地址: %s", spec.Addr())
	}
	c, err := net.Dial("tcp", spec.Addr())
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c, "hello forward")
	// 字节数是转发的那一头写完之后才记的，回显可能先到：等它记上，不立刻读。
	waitFor(t, func() bool {
		st, ok := m.Status("a1")
		return ok && st.Conns == 1 && st.Total == 1 && st.BytesUp == 13 && st.BytesDown == 13 && st.Ready
	})

	// 端口已被这条转发占着：另一条绑同一个端口要报"被占用"，原来的不受影响。
	if err := m.Start(Spec{ID: "a2", Kind: KindTCP, Target: spec.Target, Port: spec.Port}); !errors.Is(err, ErrPortInUse) {
		t.Fatalf("err=%v", err)
	}
	roundTrip(t, c, "still here")

	// 停止：已有的连接断开，端口不再监听。
	if !m.Stop("a1") {
		t.Fatal("应该停掉了一条")
	}
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("停止后连接应该断开")
	}
	if c2, err := net.DialTimeout("tcp", spec.Addr(), time.Second); err == nil {
		c2.Close()
		t.Fatal("停止后端口不应还在监听")
	}
	if m.Count() != 0 {
		t.Fatal("不应还有运行中的转发")
	}
}

// 拨不通时记下原因，监听器还在；之后能拨通了就恢复。
func TestForwardRecordsFailureAndRecovers(t *testing.T) {
	var mu sync.Mutex
	down := true
	target := echoTCP(t)
	m := &Manager{DialTCP: func(ctx context.Context, _ Spec, addr string) (net.Conn, error) {
		mu.Lock()
		defer mu.Unlock()
		if down {
			return nil, errors.New("出口节点不在线")
		}
		return net.Dial("tcp", addr)
	}}
	defer m.Close()
	spec := Spec{ID: "a1", Kind: KindTCP, Target: target, Port: freePort(t)}
	if err := m.Start(spec); err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", spec.Addr())
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("拨不通时这条连接应该被关闭")
	}
	c.Close()
	waitFor(t, func() bool { st, _ := m.Status("a1"); return st.LastError == "出口节点不在线" && !st.Ready })

	mu.Lock()
	down = false
	mu.Unlock()
	c, err = net.Dial("tcp", spec.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	roundTrip(t, c, "back")
	if st, _ := m.Status("a1"); st.LastError != "" || !st.Ready {
		t.Fatalf("恢复后不应还带着错误: %+v", st)
	}
}

func socksConnect(t *testing.T, c net.Conn, auth []byte, host string, port int) byte {
	t.Helper()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	method := byte(socksNoAuth)
	if auth != nil {
		method = socksUserPass
	}
	c.Write([]byte{5, 1, method})
	rep := make([]byte, 2)
	if _, err := io.ReadFull(c, rep); err != nil {
		t.Fatal(err)
	}
	if rep[1] == socksNoMethods {
		return socksNoMethods
	}
	if auth != nil {
		c.Write(auth)
		if _, err := io.ReadFull(c, rep); err != nil {
			t.Fatal(err)
		}
		if rep[1] != 0 {
			return 0xfe
		}
	}
	req := []byte{5, 1, 0, socksAtypDomain, byte(len(host))}
	req = append(req, host...)
	req = append(req, byte(port>>8), byte(port))
	c.Write(req)
	out := make([]byte, 10)
	if _, err := io.ReadFull(c, out); err != nil {
		t.Fatal(err)
	}
	return out[1]
}

func TestSOCKS5(t *testing.T) {
	var dialed []string
	m := directManager(&dialed)
	defer m.Close()
	target := echoTCP(t)
	_, portStr, _ := net.SplitHostPort(target)
	port, _ := strconv.Atoi(portStr)
	spec := Spec{ID: "s1", Kind: KindSOCKS5, Port: freePort(t)}
	if err := m.Start(spec); err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", spec.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if code := socksConnect(t, c, nil, "localhost", port); code != socksReplyOK {
		t.Fatalf("应答码 %d", code)
	}
	roundTrip(t, c, "through socks")
	// 域名原样交给拨号的一方，由出口节点解析。
	if len(dialed) != 1 || dialed[0] != "localhost:"+portStr {
		t.Fatalf("拨的目标不对: %v", dialed)
	}

	// 目标连不上：回"不可达"。
	c2, _ := net.Dial("tcp", spec.Addr())
	defer c2.Close()
	if code := socksConnect(t, c2, nil, "127.0.0.1", freePort(t)); code != socksReplyUnreachable {
		t.Fatalf("应答码 %d", code)
	}
}

func TestSOCKS5RequiresAuthWhenConfigured(t *testing.T) {
	m := directManager(nil)
	defer m.Close()
	target := echoTCP(t)
	_, portStr, _ := net.SplitHostPort(target)
	port, _ := strconv.Atoi(portStr)
	spec := Spec{ID: "s1", Kind: KindSOCKS5, Port: freePort(t), Username: "u", Password: "p"}
	if err := m.Start(spec); err != nil {
		t.Fatal(err)
	}
	dial := func() net.Conn {
		c, err := net.Dial("tcp", spec.Addr())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	if code := socksConnect(t, dial(), nil, "127.0.0.1", port); code != socksNoMethods {
		t.Fatalf("不带认证的客户端应被拒绝，得到 %d", code)
	}
	if code := socksConnect(t, dial(), []byte{1, 1, 'u', 1, 'x'}, "127.0.0.1", port); code != 0xfe {
		t.Fatalf("密码不对应被拒绝，得到 %d", code)
	}
	c := dial()
	if code := socksConnect(t, c, []byte{1, 1, 'u', 1, 'p'}, "127.0.0.1", port); code != socksReplyOK {
		t.Fatalf("应答码 %d", code)
	}
	roundTrip(t, c, "authed")
}

func TestUDPForward(t *testing.T) {
	old := udpFlowIdle
	udpFlowIdle = 300 * time.Millisecond
	defer func() { udpFlowIdle = old }()

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	go func() {
		buf := make([]byte, 65507)
		for {
			n, src, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			pc.WriteTo(append([]byte("echo:"), buf[:n]...), src)
		}
	}()
	m := directManager(nil)
	defer m.Close()
	// UDP 和 TCP 的端口各算各的，找一个空着的 UDP 端口。
	probe, _ := net.ListenPacket("udp", "127.0.0.1:0")
	port := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()
	spec := Spec{ID: "u1", Kind: KindUDP, Target: pc.LocalAddr().String(), Port: port}
	if err := m.Start(spec); err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("udp", spec.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 2048)
	for _, msg := range []string{"one", "two"} {
		// 第一个包到的时候通道还没建好，会排着队等。
		c.Write([]byte(msg))
		n, err := c.Read(buf)
		if err != nil || string(buf[:n]) != "echo:"+msg {
			t.Fatalf("got %q err=%v", buf[:n], err)
		}
	}
	// 同上：字节数可能比回显晚一步记上。
	waitFor(t, func() bool {
		st, _ := m.Status("u1")
		return st.Conns == 1 && st.BytesUp == 6 && st.BytesDown == 16
	})
	// 没有数据之后，这个来源的通道被回收。
	waitFor(t, func() bool { st, _ := m.Status("u1"); return st.Conns == 0 })
	if !m.Stop("u1") {
		t.Fatal("应该停掉了一条")
	}
}
