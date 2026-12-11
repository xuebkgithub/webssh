package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// gateRig 是一个监听在本机回环地址上的 Gate，认识的客户端公钥登记在 keys 里。
type gateRig struct {
	g    *Gate
	addr string
	host ssh.Signer

	mu    sync.Mutex
	keys  map[string]ClientGrant // 公钥 -> 授权
	joins atomic.Int32
	seen  sync.Map
}

func (r *gateRig) allow(key ssh.PublicKey, id string, scopes ...string) {
	r.mu.Lock()
	r.keys[string(key.Marshal())] = ClientGrant{ID: id, Scopes: scopes}
	r.mu.Unlock()
}

var allScopes = []string{"node", "config", "sessions", "files"}

func newGateRig(t *testing.T) *gateRig {
	t.Helper()
	r := &gateRig{host: newSigner(t), keys: map[string]ClientGrant{}}
	var joinUsed atomic.Bool
	r.g = &Gate{
		NodeID:  "g-test",
		HostKey: r.host,
		Version: "t",
		Log:     quiet,
		Auth: func(key ssh.PublicKey) (ClientGrant, bool) {
			r.mu.Lock()
			defer r.mu.Unlock()
			g, ok := r.keys[string(key.Marshal())]
			return g, ok
		},
		CheckJoin: func(id, secret string) bool {
			return id == "c-new" && secret == "join-secret" && joinUsed.CompareAndSwap(false, true)
		},
		Join: func(id, secret string, key ssh.PublicKey, host, version string) ([]byte, error) {
			if id != "c-new" || secret != "join-secret" {
				return nil, errors.New("bad")
			}
			r.allow(key, id, allScopes...)
			r.joins.Add(1)
			return []byte(`{"client":{"id":"c-new"}}`), nil
		},
		Config: func(g ClientGrant, req []byte) []byte { return []byte(`{"revision":"r1","for":"` + g.ID + `"}`) },
		Proxy: func(ctx context.Context, req ProxyRequest) (func(net.Conn), error) {
			return func(c net.Conn) {
				if c != nil {
					_, _ = io.Copy(c, c)
					_ = c.Close()
				}
			}, nil
		},
		Peer: &PeerSessions{
			Allowed: func() bool { return true },
			List:    func(from string) ([]byte, error) { return []byte(`[{"id":"s1","from":"` + from + `"}]`), nil },
			End:     func(id, from string, ifUnused bool) error { return nil },
		},
		Seen: func(id string) { r.seen.Store(id, true) },
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.addr = ln.Addr().String()
	r.listen(t, ln)
	return r
}

func (r *gateRig) listen(t *testing.T, ln net.Listener) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() { _ = r.g.Listen(ctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func (r *gateRig) sshConfig(user string, auth ssh.AuthMethod) *ssh.ClientConfig {
	return &ssh.ClientConfig{
		User:              user,
		Auth:              []ssh.AuthMethod{auth},
		ClientVersion:     versionPrefix + "8",
		HostKeyCallback:   ssh.FixedHostKey(r.host.PublicKey()),
		HostKeyAlgorithms: []string{r.host.PublicKey().Type()},
		Timeout:           5 * time.Second,
	}
}

func (r *gateRig) rawKey(t *testing.T, key ssh.Signer) (*ssh.Client, error) {
	t.Helper()
	c, err := ssh.Dial("tcp", r.addr, r.sshConfig("anyone", ssh.PublicKeys(key)))
	if err == nil {
		t.Cleanup(func() { _ = c.Close() })
	}
	return c, err
}

func (r *gateRig) dialer(key ssh.Signer) *Dialer {
	d := &Dialer{
		Transport: func(ctx context.Context, nodeID string) (net.Conn, error) {
			var nd net.Dialer
			return nd.DialContext(ctx, "tcp", r.addr)
		},
		TunnelKey: func() (ssh.Signer, error) { return key, nil },
		NodeKey:   func(string) (ssh.PublicKey, bool) { return r.host.PublicKey(), true },
		User:      "whoever",
	}
	return d
}

func joinPayload(key ssh.PublicKey) []byte {
	b, _ := json.Marshal(map[string]string{"key": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), "host": "laptop", "version": "v1"})
	return b
}

func (r *gateRig) join(t *testing.T, key ssh.Signer) ([]byte, error) {
	t.Helper()
	c, err := ssh.Dial("tcp", r.addr, r.sshConfig("c-new", ssh.Password("join-secret")))
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	ok, reply, err := c.SendRequest(joinRequest, true, joinPayload(key.PublicKey()))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("join 被拒绝")
	}
	return reply, nil
}

func TestGateJoinThenKey(t *testing.T) {
	r := newGateRig(t)
	key := newSigner(t)
	reply, err := r.join(t, key)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(reply), "c-new") {
		t.Fatalf("join 应答: %s", reply)
	}
	d := r.dialer(key)
	defer d.Close()
	out, err := d.Sessions(context.Background(), "g-test", "c-new")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"from":"c-new"`) {
		t.Fatalf("会话列表: %s", out)
	}
	waitFor(t, func() bool { _, ok := r.seen.Load("c-new"); return ok })
}

func TestGateJoinReplay(t *testing.T) {
	r := newGateRig(t)
	if _, err := r.join(t, newSigner(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.join(t, newSigner(t)); err == nil {
		t.Fatal("加入密钥第二次使用应当被拒绝")
	}
	if r.joins.Load() != 1 {
		t.Fatalf("joins = %d", r.joins.Load())
	}
}

// 口令认证出来的连接只能发 join@webssh，其余请求和通道都不行。
func TestGateJoinSessionIsRestricted(t *testing.T) {
	r := newGateRig(t)
	c, err := ssh.Dial("tcp", r.addr, r.sshConfig("c-new", ssh.Password("join-secret")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if ok, _, _ := c.SendRequest(sessionsRequest, true, ssh.Marshal(&sessionsQuery{From: "x"})); ok {
		t.Fatal("加入连接不应能列会话")
	}
	if ok, _, _ := c.SendRequest(configRequest, true, nil); ok {
		t.Fatal("加入连接不应能取配置")
	}
	if _, _, err := c.OpenChannel(filesChannel, ssh.Marshal(&filesOpen{})); err == nil {
		t.Fatal("加入连接不应能开文件通道")
	}
}

func TestGateScope(t *testing.T) {
	r := newGateRig(t)
	key := newSigner(t)
	r.allow(key.PublicKey(), "c-a", "node")
	d := r.dialer(key)
	defer d.Close()
	ctx := context.Background()
	if _, err := d.Sessions(ctx, "g-test", "c-a"); !errors.Is(err, ErrSessionsDisabled) {
		t.Fatalf("Sessions err = %v", err)
	}
	if _, err := d.DialFiles(ctx, "g-test", time.Minute); !errors.Is(err, ErrShellDisabled) {
		t.Fatalf("DialFiles err = %v", err)
	}
	out, err := d.Request(ctx, "g-test", configRequest, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), scopeDenied) {
		t.Fatalf("config 应答: %s", out)
	}

	// 有 config 范围则拿到应答。
	key2 := newSigner(t)
	r.allow(key2.PublicKey(), "c-b", "node", "config")
	d2 := r.dialer(key2)
	defer d2.Close()
	out, err = d2.Request(ctx, "g-test", configRequest, nil)
	if err != nil || !strings.Contains(string(out), `"for":"c-b"`) || strings.Contains(string(out), scopeDenied) {
		t.Fatalf("config 应答: %s, %v", out, err)
	}
}

func TestGateIgnoresAgentSwitches(t *testing.T) {
	r := newGateRig(t)
	// Agent 上"允许其他 Agent 查看会话"恒为假，也没有 Shell 开关：只看令牌范围。
	r.g.Peer.Allowed = func() bool { return false }
	key := newSigner(t)
	r.allow(key.PublicKey(), "c-a", "sessions", "files")
	d := r.dialer(key)
	defer d.Close()
	ctx := context.Background()
	out, err := d.Sessions(ctx, "g-test", "c-a")
	if err != nil || !strings.Contains(string(out), "s1") {
		t.Fatalf("Sessions = %s, %v", out, err)
	}
	conn, err := d.DialFiles(ctx, "g-test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	roundTrip(t, conn, "hello")
}

// 客户端自报的 from 被换成它的客户端 ID。
func TestGateForcesFrom(t *testing.T) {
	r := newGateRig(t)
	key := newSigner(t)
	r.allow(key.PublicKey(), "c-real", "sessions")
	d := r.dialer(key)
	defer d.Close()
	out, err := d.Sessions(context.Background(), "g-test", "c-someone-else")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"from":"c-real"`) {
		t.Fatalf("from 没有被改写: %s", out)
	}
}

func TestGateRejectsNonWhitelisted(t *testing.T) {
	r := newGateRig(t)
	key := newSigner(t)
	r.allow(key.PublicKey(), "c-all", allScopes...)
	c, err := r.rawKey(t, key)
	if err != nil {
		t.Fatal(err)
	}
	type tcp struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}
	channels := []struct {
		typ     string
		payload []byte
	}{
		{"direct-tcpip", ssh.Marshal(&tcp{Host: "127.0.0.1", Port: 22, OriginHost: "127.0.0.1"})},
		{proxyChannel, ssh.Marshal(&proxyOpen{Host: "127.0.0.1", Port: 22})},
		{shellChannel, ssh.Marshal(&shellOpen{Cols: 80, Rows: 24})},
		{udpChannel, nil},
		{"session", nil},
		{"x11", nil},
	}
	for _, tc := range channels {
		t.Run("channel/"+tc.typ, func(t *testing.T) {
			ch, _, err := c.OpenChannel(tc.typ, tc.payload)
			if err == nil {
				_ = ch.Close()
				t.Fatal("通道应当被拒绝")
			}
			var oe *ssh.OpenChannelError
			if !errors.As(err, &oe) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	requests := []string{openShellRequest, forwardsRequest, forwardCtlRequest, retireRequest, "tcpip-forward", "no-such@webssh", joinRequest}
	for _, typ := range requests {
		t.Run("request/"+typ, func(t *testing.T) {
			ok, _, err := c.SendRequest(typ, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				t.Fatal("请求应当回 false")
			}
		})
	}
	// 白名单里的请求照常可用。
	if ok, _, err := c.SendRequest("keepalive@webssh", true, nil); err != nil || !ok {
		t.Fatalf("keepalive: %v %v", ok, err)
	}
}

func TestGateUnknownKey(t *testing.T) {
	r := newGateRig(t)
	if _, err := r.rawKey(t, newSigner(t)); err == nil {
		t.Fatal("不认识的公钥应当认证失败")
	}
}

// Kick 之后该客户端的连接 2 秒内断开，别的客户端不受影响。
func TestGateKick(t *testing.T) {
	r := newGateRig(t)
	key := newSigner(t)
	r.allow(key.PublicKey(), "c-kick", allScopes...)
	other := newSigner(t)
	r.allow(other.PublicKey(), "c-other", allScopes...)
	c, err := r.rawKey(t, key)
	if err != nil {
		t.Fatal(err)
	}
	o, err := r.rawKey(t, other)
	if err != nil {
		t.Fatal(err)
	}
	if r.g.Kick("c-nobody") != 0 {
		t.Fatal("没有这个客户端的连接，Kick 应返回 0")
	}
	var n int
	waitFor(t, func() bool { n = r.g.Kick("c-kick"); return n > 0 })
	if n != 1 {
		t.Fatalf("Kick = %d", n)
	}
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Kick 之后连接没有断开")
	}
	if ok, _, err := o.SendRequest("keepalive@webssh", true, nil); err != nil || !ok {
		t.Fatalf("别的客户端受到影响: %v %v", ok, err)
	}
}

// srcListener 按接受的顺序给每条连接指定来源地址。
type srcListener struct {
	net.Listener
	mu  sync.Mutex
	src []string
	n   int
}

type srcConn struct {
	net.Conn
	addr net.Addr
}

func (c srcConn) RemoteAddr() net.Addr { return c.addr }

func (l *srcListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	ip := l.src[min(l.n, len(l.src)-1)]
	l.n++
	return srcConn{c, &net.TCPAddr{IP: net.ParseIP(ip), Port: 40000 + l.n}}, nil
}

func TestGateLimit(t *testing.T) {
	r := &gateRig{host: newSigner(t), keys: map[string]ClientGrant{}}
	base := time.Now()
	var offset atomic.Int64
	good := newSigner(t)
	r.allow(good.PublicKey(), "c-ok", "node")
	r.g = &Gate{NodeID: "g-test", HostKey: r.host, Log: quiet,
		Auth: func(key ssh.PublicKey) (ClientGrant, bool) {
			r.mu.Lock()
			defer r.mu.Unlock()
			g, ok := r.keys[string(key.Marshal())]
			return g, ok
		},
		now: func() time.Time { return base.Add(time.Duration(offset.Load())) },
	}
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.addr = inner.Addr().String()
	// 前 6 条和第 8、9 条来自 10.0.0.1，第 7 条来自 10.0.0.2。
	r.listen(t, &srcListener{Listener: inner, src: []string{"10.0.0.1", "10.0.0.1", "10.0.0.1", "10.0.0.1", "10.0.0.1", "10.0.0.1", "10.0.0.2", "10.0.0.1", "10.0.0.1"}})

	for i := 1; i <= 5; i++ {
		if _, err := r.rawKey(t, newSigner(t)); err == nil {
			t.Fatal("不认识的公钥应当失败")
		}
		want := i
		waitFor(t, func() bool { return r.g.lim().count("10.0.0.1") == want || r.g.lim().banned("10.0.0.1") })
	}
	waitFor(t, func() bool { return r.g.lim().banned("10.0.0.1") })
	// 第 6 条：来源已被封禁，哪怕用的是对的密钥也被立即关闭。
	start := time.Now()
	if _, err := r.rawKey(t, good); err == nil {
		t.Fatal("被封禁来源的连接应当被关闭")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("没有立即关闭")
	}
	// 第 7 条：另一个来源不受影响。
	if _, err := r.rawKey(t, good); err != nil {
		t.Fatalf("其他来源不应受影响: %v", err)
	}
	// 推进 5 分钟后恢复。
	offset.Store(int64(5*time.Minute + time.Second))
	if _, err := r.rawKey(t, good); err != nil {
		t.Fatalf("封禁到期后应恢复: %v", err)
	}
}

func TestGatePreauthCap(t *testing.T) {
	r := newGateRig(t)
	var idle []net.Conn
	for i := 0; i < preauthLimit; i++ {
		c, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		idle = append(idle, c)
		t.Cleanup(func() { _ = c.Close() })
	}
	waitFor(t, func() bool { return int(r.g.pre.Load()) == preauthLimit })
	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("第 %d 条未认证连接应当被立即关闭，Read err = %v", preauthLimit+1, err)
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("第 %d 条未认证连接没有被立即关闭", preauthLimit+1)
	}
	// 释放一条后又可以连。
	_ = idle[0].Close()
	waitFor(t, func() bool { return int(r.g.pre.Load()) < preauthLimit })
}

func TestGateRelayEntry(t *testing.T) {
	e := setup(t)
	r := newGateRig(t)
	r.g.NodeID = "g-relay"
	r.g.Relay = func() RelayConfig { return e.relayCfg }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan struct{})
	go func() { r.g.Run(ctx); close(runDone) }()
	defer func() { cancel(); <-runDone }()
	key := newSigner(t)
	r.allow(key.PublicKey(), "c-r", "sessions")
	d := &Dialer{
		Transport: RelayTransport(func() RelayConfig { return e.relayCfg }),
		TunnelKey: func() (ssh.Signer, error) { return key, nil },
		NodeKey:   func(string) (ssh.PublicKey, bool) { return r.host.PublicKey(), true },
	}
	defer d.Close()
	var out []byte
	var err error
	waitFor(t, func() bool {
		out, err = d.Sessions(ctx, "g-relay", "c-r")
		return err == nil
	})
	if !strings.Contains(string(out), "s1") {
		t.Fatalf("Sessions = %s", out)
	}
}

// 沉默的连接（不发版本行）也算失败：同一来源 5 条之后第 6 条被封。
func TestGateSilentConnsAreCounted(t *testing.T) {
	r := &gateRig{host: newSigner(t), keys: map[string]ClientGrant{}}
	r.g = &Gate{NodeID: "g-test", HostKey: r.host, Log: quiet, handshake: 100 * time.Millisecond,
		Auth: func(ssh.PublicKey) (ClientGrant, bool) { return ClientGrant{}, false }}
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.addr = inner.Addr().String()
	r.listen(t, &srcListener{Listener: inner, src: []string{"10.0.0.9"}})
	for i := 0; i < failMax; i++ {
		c, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
	}
	waitFor(t, func() bool { return r.g.lim().banned("10.0.0.9") })
	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("读到了数据")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("被封禁来源的连接没有被立即关闭")
	}
}

// 经 Relay 进来的连接不做失败计数和封禁。
func TestGateRelaySourceNotBanned(t *testing.T) {
	r := newGateRig(t)
	for i := 0; i < failMax+2; i++ {
		a, b := net.Pipe()
		done := make(chan struct{})
		go func() { r.g.serveConn(context.Background(), b, relaySource); close(done) }()
		_ = a.Close()
		<-done
	}
	if r.g.lim().banned(relaySource) || r.g.lim().count(relaySource) != 0 {
		t.Fatal("Relay 来源不应被记失败或封禁")
	}
	// 另一方面，同样的失败在直连来源上会被记下。
	a, b := net.Pipe()
	done := make(chan struct{})
	go func() { r.g.serveConn(context.Background(), b, "10.9.9.9"); close(done) }()
	_ = a.Close()
	<-done
	if r.g.lim().count("10.9.9.9") != 1 {
		t.Fatal("直连来源的失败应当被记下")
	}
}

// 加入连接通过认证后不发请求也不能无限期占着。
func TestGateJoinIdleDeadline(t *testing.T) {
	r := newGateRig(t)
	r.g.joinIdle = 300 * time.Millisecond
	c, err := ssh.Dial("tcp", r.addr, r.sshConfig("c-new", ssh.Password("join-secret")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("空闲的加入连接没有被断开")
	}
}

// 经 Gate 进来的文件和终端请求、会话接入都带"来自远程客户端"的标记，
// 出口端据此不按 Agent 之间的开关处理它们。
func TestGateMarksClientOrigin(t *testing.T) {
	r := newGateRig(t)
	var mu sync.Mutex
	var proxied []ProxyRequest
	var attached []AttachRequest
	inner := r.g.Proxy
	r.g.Proxy = func(ctx context.Context, req ProxyRequest) (func(net.Conn), error) {
		mu.Lock()
		proxied = append(proxied, req)
		mu.Unlock()
		return inner(ctx, req)
	}
	r.g.Peer.Attach = func(req AttachRequest) (func(net.Conn), error) {
		mu.Lock()
		attached = append(attached, req)
		mu.Unlock()
		return func(c net.Conn) {
			if c != nil {
				_ = c.Close()
			}
		}, nil
	}
	key := newSigner(t)
	r.allow(key.PublicKey(), "c-a", "sessions", "files")
	d := r.dialer(key)
	defer d.Close()
	conn, err := d.DialFiles(context.Background(), "g-test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if c, err := d.DialAttach(context.Background(), "g-test", AttachRequest{ID: "s1", From: "x"}); err == nil {
		_ = c.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if len(proxied) != 1 || !proxied[0].Files || !proxied[0].Client {
		t.Fatalf("文件请求应标为客户端来源: %+v", proxied)
	}
	if len(attached) != 1 || !attached[0].ViaGate || attached[0].From != "c-a" {
		t.Fatalf("接入应标为客户端来源: %+v", attached)
	}
}
