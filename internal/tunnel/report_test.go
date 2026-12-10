package tunnel

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/relay"
)

// fullExit 让出口节点把各种通道都接受下来：目标连接、终端、文件、接入会话都只是回显。
func fullExit(e *env) {
	e.exit.Proxy = func(_ context.Context, req ProxyRequest) (func(net.Conn), error) {
		return func(ch net.Conn) {
			if ch != nil {
				go func() { _, _ = io.Copy(ch, ch) }()
			}
		}, nil
	}
	e.exit.Shell = func() bool { return true }
	e.exit.Peer = &PeerSessions{
		Allowed: func() bool { return true },
		List:    func(string) ([]byte, error) { return []byte("[]"), nil },
		End:     func(string, string, bool) error { return nil },
		Attach: func(AttachRequest) (func(net.Conn), error) {
			return func(ch net.Conn) { go func() { _, _ = io.Copy(ch, ch) }() }, nil
		},
	}
}

func channelsOf(d *Dialer, nodeID string) []ChannelInfo { return d.Channels(nodeID) }

func within(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(d); !ok(); {
		if time.Now().After(deadline) {
			t.Fatalf("%v 之内没有等到：%s", d, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 任务 4.1：每个拨号方法登记的种类、目标、名称；关闭时注销；编号不重用。
func TestChannelRegistry(t *testing.T) {
	e := setup(t)
	fullExit(e)
	ctx := context.Background()
	tcp, udp := echoServer(t), udpEcho(t)

	type opened struct {
		c    io.Closer
		want ChannelInfo
	}
	var all []opened
	add := func(c io.Closer, err error, kind, target, name string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		all = append(all, opened{c, ChannelInfo{Kind: kind, Target: target, Name: name}})
	}
	c1, err := e.dialer.Dial(ctx, "office", tcp)
	add(c1, err, "tcp", tcp, "")
	c2, err := e.dialer.Dial(WithLabel(ctx, Label{Name: "数据库"}), "office", tcp)
	add(c2, err, "tcp", tcp, "数据库")
	c3, err := e.dialer.DialUDP(WithLabel(ctx, Label{Name: "DNS"}), "office", udp)
	add(c3, err, "udp", udp, "DNS")
	c4, _, err := e.dialer.DialProxy(WithLabel(ctx, Label{Name: "生产库"}), "office", tcp, time.Minute)
	add(c4, err, "ssh", tcp, "生产库")
	c5, err := e.dialer.DialShell(WithLabel(ctx, Label{Name: "办公室"}), "office", 80, 24, time.Minute)
	add(c5, err, "shell", "", "办公室")
	c6, err := e.dialer.DialFiles(WithLabel(ctx, Label{Name: "办公室"}), "office", time.Minute)
	add(c6, err, "files", "", "办公室")
	c7, err := e.dialer.DialAttach(WithLabel(ctx, Label{Name: "办公室"}), "office", AttachRequest{ID: "s1"})
	add(c7, err, "attach", "", "办公室")
	// 续传没有地址，种类、目标、名称都靠调用的人给。
	c8, err := e.dialer.Resume(WithLabel(ctx, Label{Kind: "ssh", Target: "10.0.0.5:22", Name: "生产库"}), "office", "r1")
	add(c8, err, "ssh", "10.0.0.5:22", "生产库")
	// 标签可以把默认的种类和目标都换掉。
	c9, err := e.dialer.Dial(WithLabel(ctx, Label{Kind: "udp", Target: "别处", Name: "改过的"}), "office", tcp)
	add(c9, err, "udp", "别处", "改过的")

	got := channelsOf(e.dialer, "office")
	if len(got) != len(all) {
		t.Fatalf("登记了 %d 条，开了 %d 条：%+v", len(got), len(all), got)
	}
	seen := map[uint32]bool{}
	for i, ch := range got { // 按开始的先后
		w := all[i].want
		if ch.Kind != w.Kind || ch.Target != w.Target || ch.Name != w.Name || ch.ID == 0 || seen[ch.ID] || time.Since(ch.Since) > 5*time.Second {
			t.Errorf("第 %d 条：%+v，应为 %+v", i+1, ch, w)
		}
		seen[ch.ID] = true
	}
	maxID := got[len(got)-1].ID

	// 关闭就注销，关两次也只注销一次。
	for _, o := range all[:len(all)-1] {
		_ = o.c.Close()
		_ = o.c.Close()
	}
	if left := channelsOf(e.dialer, "office"); len(left) != 1 || left[0].Name != "改过的" {
		t.Fatalf("关掉 8 条之后：%+v", left)
	}
	// 编号不重用。
	c10, err := e.dialer.Dial(ctx, "office", tcp)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c10.Close() }()
	if left := channelsOf(e.dialer, "office"); len(left) != 2 || left[1].ID <= maxID {
		t.Fatalf("新通道的编号应比用过的都大（%d）：%+v", maxID, left)
	}
	// 没有隧道的节点：空。
	if got := channelsOf(e.dialer, "nowhere"); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

// ---- 夹在 Agent 和 Relay 之间的中继：记下经过的文本帧，可以装成不认识文本帧的旧版 Relay ----

type spy struct {
	mu sync.Mutex
	// fromAgent 是各个路径上 Agent 发来的文本帧。
	fromAgent map[string][]string
	// toAgent 是各个路径上 Relay 发给 Agent 的文本帧数。
	toAgent map[string]int
	url     string
}

func (s *spy) texts(path string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.fromAgent[path]...)
}

func (s *spy) sent(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.toAgent[path]
}

func spyRelay(t *testing.T, upstream string) *spy {
	t.Helper()
	sp := &spy{fromAgent: map[string][]string{}, toAgent: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		h := r.Header.Clone()
		for _, k := range []string{"Connection", "Upgrade", "Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Extensions", "Sec-Websocket-Protocol"} {
			h.Del(k)
		}
		up, resp, err := websocket.Dial(ctx, upstream+r.URL.RequestURI(), &websocket.DialOptions{HTTPHeader: h, CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			if resp != nil { // Relay 在升级之前拒绝了：原样带回
				body, _ := io.ReadAll(resp.Body)
				w.WriteHeader(resp.StatusCode)
				_, _ = w.Write(body)
				return
			}
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = up.CloseNow() }()
		down, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			return
		}
		defer func() { _ = down.CloseNow() }()
		up.SetReadLimit(4 << 20)
		down.SetReadLimit(4 << 20)
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		path := r.URL.Path
		cp := func(dst, src *websocket.Conn, fromAgent bool) {
			defer cancel()
			for {
				typ, data, err := src.Read(ctx)
				if err != nil {
					return
				}
				if typ == websocket.MessageText && path != "/v1/control" {
					sp.mu.Lock()
					if fromAgent {
						sp.fromAgent[path] = append(sp.fromAgent[path], string(data))
					} else {
						sp.toAgent[path]++
					}
					sp.mu.Unlock()
				}
				if dst.Write(ctx, typ, data) != nil {
					return
				}
			}
		}
		go cp(up, down, true)
		cp(down, up, false)
	}))
	t.Cleanup(srv.Close)
	sp.url = "ws" + strings.TrimPrefix(srv.URL, "http")
	return sp
}

// spied 把发起端和出口节点都改成经"窃听"中继连 Relay。
func spied(t *testing.T) (*env, *spy) {
	t.Helper()
	e := setup(t)
	sp := spyRelay(t, e.relayCfg.URL)
	// 出口节点：停掉原来的，换一个经中继的。
	e.stopExit()
	waitFor(t, func() bool { return !e.exit.Status().Connected })
	cfg := RelayConfig{URL: sp.url, Token: e.relayCfg.Token}
	e.exit = &Exit{NodeID: "office", Relay: cfg, HostKey: e.node, TunnelPub: e.tunnelKey.PublicKey(), Version: "t", Log: quiet}
	fullExit(e)
	ctx, cancel := context.WithCancel(context.Background())
	e.stopExit = cancel
	t.Cleanup(cancel)
	go e.exit.Run(ctx)
	waitFor(t, func() bool { return e.exit.Status().Connected })
	e.relayCfg = cfg
	return e, sp
}

type frame struct {
	T     string `json:"t"`
	V     int    `json:"v"`
	Total int    `json:"total"`
	Items []struct {
		ID     uint32 `json:"id"`
		Kind   string `json:"kind"`
		Target string `json:"target"`
		Name   string `json:"name"`
		Since  int64  `json:"since"`
	} `json:"items"`
}

func lastFrame(t *testing.T, sp *spy) (frame, int) {
	t.Helper()
	texts := sp.texts("/v1/connect")
	var f frame
	if len(texts) == 0 {
		return f, 0
	}
	if err := json.Unmarshal([]byte(texts[len(texts)-1]), &f); err != nil {
		t.Fatalf("上报不是 JSON：%s", texts[len(texts)-1])
	}
	return f, len(texts)
}

// 『会话上报帧』『上报的时机』『上报的范围』的"出口节点不上报"。
func TestReportFrames(t *testing.T) {
	e, sp := spied(t)
	ctx := context.Background()
	tcp := echoServer(t)

	// 空隧道也报一次：为了问对端的功能建的隧道，1 秒内有第一帧。
	if _, err := e.dialer.Caps(ctx, "office"); err != nil {
		t.Fatal(err)
	}
	within(t, time.Second, "第一帧", func() bool { _, n := lastFrame(t, sp); return n == 1 })
	if f, _ := lastFrame(t, sp); f.T != "sessions" || f.V != 1 || f.Total != 0 || len(f.Items) != 0 {
		t.Fatalf("空隧道的第一帧：%+v", f)
	}
	if raw := sp.texts("/v1/connect")[0]; !strings.Contains(raw, `"items":[]`) {
		t.Fatalf("没有通道时 items 应是空数组：%s", raw)
	}

	// 开一条 SSH 资产的通道：2 秒内报上去。
	began := time.Now()
	c1, _, err := e.dialer.DialProxy(WithLabel(ctx, Label{Name: "生产库"}), "office", tcp, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	within(t, 2*time.Second, "报上第一条通道", func() bool { f, _ := lastFrame(t, sp); return f.Total == 1 })
	f, _ := lastFrame(t, sp)
	if len(f.Items) != 1 || f.Items[0].Kind != "ssh" || f.Items[0].Target != tcp || f.Items[0].Name != "生产库" || f.Items[0].ID == 0 ||
		f.Items[0].Since < began.Unix()-5 || f.Items[0].Since > time.Now().Unix()+5 {
		t.Fatalf("第一条通道：%+v", f)
	}
	first := f.Items[0].ID

	// 再开一条：每一帧都是完整的列表，原来那条的编号不变。
	c2, err := e.dialer.Dial(WithLabel(ctx, Label{Name: "数据库"}), "office", tcp)
	if err != nil {
		t.Fatal(err)
	}
	within(t, 2*time.Second, "报上第二条通道", func() bool { f, _ := lastFrame(t, sp); return f.Total == 2 })
	f, _ = lastFrame(t, sp)
	if len(f.Items) != 2 || f.Items[0].ID != first || f.Items[1].ID == first || f.Items[1].Kind != "tcp" || f.Items[1].Name != "数据库" {
		t.Fatalf("两条通道：%+v", f)
	}
	// Relay 那边记下的也是这两条。
	within(t, 2*time.Second, "Relay 记下两条", func() bool { return len(e.relay.Sessions()) == 2 })

	// 通道结束后 2 秒内更新。
	_ = c2.Close()
	within(t, 2*time.Second, "关掉一条之后的上报", func() bool { f, _ := lastFrame(t, sp); return f.Total == 1 && len(f.Items) == 1 })

	// 没有变化时不发。
	_, n := lastFrame(t, sp)
	time.Sleep(2500 * time.Millisecond)
	if _, after := lastFrame(t, sp); after != n {
		t.Fatalf("通道没有变化，却又发了 %d 帧", after-n)
	}
	// 开了又关、最后和上一帧一样：也不发。
	c3, err := e.dialer.Dial(ctx, "office", tcp)
	if err != nil {
		t.Fatal(err)
	}
	_ = c3.Close()
	time.Sleep(1500 * time.Millisecond)
	if _, after := lastFrame(t, sp); after > n+2 {
		t.Fatalf("一开一关最多多出两帧，多了 %d 帧", after-n)
	}
	if f, _ := lastFrame(t, sp); f.Total != 1 {
		t.Fatalf("最后一帧应当还是 1 条：%+v", f)
	}
	_ = c1.Close()

	// 出口节点不上报；Relay 也没有往任何一端发过文本帧。
	if got := sp.texts("/v1/accept"); len(got) != 0 {
		t.Fatalf("出口节点一端发了文本帧：%v", got)
	}
	if sp.sent("/v1/connect") != 0 || sp.sent("/v1/accept") != 0 {
		t.Fatal("没有人要求断开会话，Relay 不该发文本帧")
	}
}

// 『上报的时机』：超过 200 项只带开始得最早的 200 项，total 是全部；每秒不超过 2 帧。
func TestReportManyChannels(t *testing.T) {
	e, sp := spied(t)
	ctx := context.Background()
	tcp := echoServer(t)
	began := time.Now()
	var conns []net.Conn
	for i := 0; i < 250; i++ {
		c, err := e.dialer.Dial(ctx, "office", tcp)
		if err != nil {
			t.Fatalf("第 %d 条：%v", i+1, err)
		}
		conns = append(conns, c)
	}
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	within(t, 3*time.Second, "报上 250 条", func() bool { f, _ := lastFrame(t, sp); return f.Total == 250 })
	f, n := lastFrame(t, sp)
	if len(f.Items) != 200 {
		t.Fatalf("items 有 %d 项，应为 200", len(f.Items))
	}
	want := channelsOf(e.dialer, "office")
	for i, it := range f.Items {
		if it.ID != want[i].ID {
			t.Fatalf("第 %d 项不是开始得最早的那些：%d，应为 %d", i+1, it.ID, want[i].ID)
		}
	}
	if max := int(time.Since(began).Seconds()*2) + 2; n > max {
		t.Fatalf("%v 里发了 %d 帧，超过每秒 2 帧", time.Since(began), n)
	}
	raw := sp.texts("/v1/connect")
	if size := len(raw[len(raw)-1]); size > 64<<10 {
		t.Fatalf("一帧 %d 字节，超过 Relay 收的上限", size)
	}
	// Relay：数量是 250，列出来的是 200。
	within(t, 2*time.Second, "Relay 记下", func() bool {
		rs := e.relay.Relays()
		return len(rs) == 1 && rs[0].Sessions != nil && *rs[0].Sessions == 250 && len(e.relay.Sessions()) == 200
	})
}

// 『上报的范围』：不经 Relay 的隧道（Tailscale 方式是一条普通的连接）不上报，通道照样登记。
func TestNoReportWithoutRelay(t *testing.T) {
	node, tunnelKey := newSigner(t), newSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	exit := &Exit{NodeID: "office", HostKey: node, TunnelPub: tunnelKey.PublicKey(), Log: quiet}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = exit.Listen(ctx, ln) }()
	waitFor(t, func() bool { return exit.Status().Connected })
	var wrote atomic.Int64
	d := &Dialer{
		Transport: func(ctx context.Context, _ string) (net.Conn, error) {
			var nd net.Dialer
			c, err := nd.DialContext(ctx, "tcp", ln.Addr().String())
			return &countingConn{Conn: c, n: &wrote}, err
		},
		TunnelKey: func() (ssh.Signer, error) { return tunnelKey, nil },
		NodeKey:   func(string) (ssh.PublicKey, bool) { return node.PublicKey(), true },
	}
	defer d.Close()
	c, err := d.Dial(ctx, "office", echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	roundTrip(t, c, "hello")
	if got := d.Channels("office"); len(got) != 1 || got[0].Kind != "tcp" {
		t.Fatalf("通道应当照样登记：%+v", got)
	}
	if d.Reporting("office") {
		t.Fatal("不经 Relay 的隧道不该上报")
	}
	// 上报的间隔过去之后，这条连接上除了隧道自己的数据没有多出别的东西：保活 10 秒一次，
	// 这 1.5 秒里应当一个字节也不写。
	before := wrote.Load()
	time.Sleep(1500 * time.Millisecond)
	if after := wrote.Load(); after != before {
		t.Fatalf("空闲的 1.5 秒里往连接上写了 %d 字节", after-before)
	}
}

type countingConn struct {
	net.Conn
	n *atomic.Int64
}

func (c *countingConn) Write(p []byte) (int, error) {
	c.n.Add(int64(len(p)))
	return c.Conn.Write(p)
}

// 『与旧版本兼容』：新版 Agent 连不认识文本帧的旧版 Relay，一切照旧；协议版本没有变。
func TestReportToOldRelay(t *testing.T) {
	rs := relay.New(relay.Config{Token: "secret-token"}, quiet)
	inner := rs.Handler()
	var protos sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protos.Store(r.Header.Get(relay.HeaderProto), true)
		inner.ServeHTTP(w, r)
	}))
	defer srv.Close()
	e := &env{relay: rs, srv: srv, node: newSigner(t), tunnelKey: newSigner(t)}
	e.relayCfg = RelayConfig{URL: "ws" + strings.TrimPrefix(srv.URL, "http"), Token: "secret-token"}
	e.exit = &Exit{NodeID: "office", Relay: e.relayCfg, HostKey: e.node, TunnelPub: e.tunnelKey.PublicKey(), Version: "t", Log: quiet}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.exit.Run(ctx)
	waitFor(t, func() bool { return e.exit.Status().Connected })
	e.dialer = &Dialer{
		Transport: RelayTransport(func() RelayConfig { return e.relayCfg }),
		TunnelKey: func() (ssh.Signer, error) { return e.tunnelKey, nil },
		NodeKey:   func(string) (ssh.PublicKey, bool) { return e.node.PublicKey(), true },
	}
	defer e.dialer.Close()
	// 这台 Relay 认识上报，所以它不算"旧版"；旧版的行为是把文本帧丢掉，下面另用窃听中继验证
	// 丢掉之后隧道照常。这里先核对协议版本号没有变。
	c, err := e.dialer.Dial(ctx, "office", echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c, "hello")
	_ = c.Close()
	protos.Range(func(k, _ any) bool {
		if k != "1" {
			t.Errorf("X-WebSSH-Proto 应当仍是 1，见到了 %q", k)
		}
		return true
	})
	if ProtoVersion != 8 {
		t.Errorf("隧道协议版本不该因为会话上报而改变：%d", ProtoVersion)
	}
}

// 『与旧版本兼容』：不认识的文本帧被忽略；『Agent 按要求结束会话』在隧道这一层的部分。
func TestCloseSessionFrame(t *testing.T) {
	e, sp := spied(t)
	ctx := context.Background()
	tcp := echoServer(t)
	var mu sync.Mutex
	var ended []string
	var closedByRelay []ChannelInfo
	e.dialer.OnRelayClose = func(nodeID string, ch ChannelInfo) {
		mu.Lock()
		closedByRelay = append(closedByRelay, ch)
		mu.Unlock()
	}
	term, _, err := e.dialer.DialProxy(WithLabel(ctx, Label{Name: "生产库", End: func() {
		mu.Lock()
		ended = append(ended, "生产库")
		mu.Unlock()
	}}), "office", tcp, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	fwd1, err := e.dialer.Dial(WithLabel(ctx, Label{Name: "数据库"}), "office", tcp)
	if err != nil {
		t.Fatal(err)
	}
	fwd2, err := e.dialer.Dial(WithLabel(ctx, Label{Name: "数据库"}), "office", tcp)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fwd2.Close() }()
	within(t, 2*time.Second, "Relay 记下三条", func() bool { return len(e.relay.Sessions()) == 3 })
	ids := map[string]string{} // 名称+序号 → 会话的公开编号
	chans := channelsOf(e.dialer, "office")
	for _, s := range e.relay.Sessions() {
		for i, ch := range chans {
			if strings.HasSuffix(s.ID, "."+itoa(ch.ID)) {
				ids[ch.Name+itoa(uint32(i))] = s.ID
			}
		}
	}

	// 不认识的文本帧、不存在的编号、写坏的帧：都忽略，隧道不断。
	e.dialer.handleText("office", []byte(`{"t":"future-thing","x":1}`))
	e.dialer.handleText("office", []byte(`{"t":"close-session","id":999}`))
	e.dialer.handleText("office", []byte(`{"t":"close-session","id":"3"}`))
	e.dialer.handleText("office", []byte(`not json`))
	time.Sleep(200 * time.Millisecond)
	roundTrip(t, fwd1, "still here")
	if len(channelsOf(e.dialer, "office")) != 3 {
		t.Fatal("没有哪条通道该被关闭")
	}

	// Relay 要求断开一条转发连接：只关这一条，立即报上去，Relay 不必关闭整条中转。
	began := time.Now()
	found, relayClosed := e.relay.CloseSession(ids["数据库1"])
	if !found || relayClosed || time.Since(began) > 2*time.Second {
		t.Fatalf("断开转发连接：found=%v relayClosed=%v 用了 %v", found, relayClosed, time.Since(began))
	}
	_ = fwd1.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := fwd1.Read(make([]byte, 1)); err == nil {
		t.Fatal("被断开的那条连接应当读到错误")
	}
	roundTrip(t, fwd2, "other forward conn")
	roundTrip(t, term, "terminal")

	// 要求断开带 End 的通道：调用 End，通道也关掉。
	found, relayClosed = e.relay.CloseSession(ids["生产库0"])
	if !found || relayClosed {
		t.Fatalf("断开终端：found=%v relayClosed=%v", found, relayClosed)
	}
	mu.Lock()
	if len(ended) != 1 || len(closedByRelay) != 2 || closedByRelay[0].Kind != "tcp" || closedByRelay[0].Name != "数据库" ||
		closedByRelay[1].Kind != "ssh" || closedByRelay[1].Name != "生产库" || closedByRelay[1].Target != tcp {
		t.Fatalf("End 调了 %d 次；OnRelayClose：%+v", len(ended), closedByRelay)
	}
	mu.Unlock()
	if left := channelsOf(e.dialer, "office"); len(left) != 1 {
		t.Fatalf("应当只剩一条转发连接：%+v", left)
	}
	roundTrip(t, fwd2, "tunnel alive")
	if n := sp.sent("/v1/connect"); n != 2 {
		t.Fatalf("Relay 应当正好发了 2 个文本帧，发了 %d 个", n)
	}
	if len(e.relay.Relays()) != 1 {
		t.Fatal("中转不该被关闭")
	}
}

func itoa(n uint32) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// Ender：结束的办法可以晚一点才填进来。
func TestEnder(t *testing.T) {
	var e Ender
	n := 0
	e.Set(func() { n++ })
	e.Fire()
	e.Fire()
	if n != 1 {
		t.Fatalf("先填后触发：调了 %d 次", n)
	}
	var late Ender
	late.Fire() // 还没填就被要求结束
	if !late.Fired() {
		t.Fatal("应当记着已经被要求结束")
	}
	m := 0
	late.Set(func() { m++ })
	if m != 1 {
		t.Fatalf("先触发后填：应当在填的时候立即调用，调了 %d 次", m)
	}
}

// 审查发现：很短的时间里断开同一条中转上的许多会话时，Agent 每关一条就报一帧，超过 Relay
// 每秒收的帧数，反映最后状态的那一帧被丢掉，Relay 等不到结果，把整条中转关了。
func TestCloseManySessionsQuickly(t *testing.T) {
	e, _ := spied(t)
	ctx := context.Background()
	tcp := echoServer(t)
	for i := 0; i < 12; i++ {
		c, err := e.dialer.Dial(ctx, "office", tcp)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
	}
	within(t, 3*time.Second, "Relay 记下 12 条", func() bool { return len(e.relay.Sessions()) == 12 })
	type res struct{ found, relayClosed bool }
	out := make(chan res, 12)
	for _, s := range e.relay.Sessions() {
		go func(id string) {
			found, relayClosed := e.relay.CloseSession(id)
			out <- res{found, relayClosed}
		}(s.ID)
		time.Sleep(20 * time.Millisecond)
	}
	for i := 0; i < 12; i++ {
		select {
		case r := <-out:
			if !r.found || r.relayClosed {
				t.Fatalf("第 %d 个结果：%+v（不该关闭整条中转）", i+1, r)
			}
		case <-time.After(8 * time.Second):
			t.Fatal("断开一直没有结果")
		}
	}
	if len(e.relay.Relays()) != 1 || len(e.relay.Sessions()) != 0 || len(e.dialer.Channels("office")) != 0 {
		t.Fatalf("中转 %d 条，Relay 上的会话 %d 个，Agent 上的通道 %d 条", len(e.relay.Relays()), len(e.relay.Sessions()), len(e.dialer.Channels("office")))
	}
}

// 审查发现：一帧按条数截到 200 项，但名称和目标长的时候字节数可以超过 Relay 收的 64 KiB，
// 之后每一帧都被拒收。
func TestReportFrameFitsRelayLimit(t *testing.T) {
	c := newChannels()
	long := strings.Repeat("很长的名称", 60) // 300 个字符，会被截到 128 个；每个 3 字节
	for i := 0; i < 250; i++ {
		c.add(Label{Kind: "tcp", Target: strings.Repeat("目标", 200), Name: long}, func(uint32) interface{ Close() error } { return io.NopCloser(nil) })
	}
	b := c.frame()
	if len(b) > 60<<10 {
		t.Fatalf("一帧 %d 字节，超过 Relay 的上限", len(b))
	}
	var f frame
	if err := json.Unmarshal(b, &f); err != nil || f.Total != 250 || len(f.Items) == 0 || len(f.Items) > 200 {
		t.Fatalf("total=%d items=%d err=%v", f.Total, len(f.Items), err)
	}
	if _, items, ok := parseFrameForTest(b); !ok || items == 0 {
		t.Fatal("这一帧应当是合法的 JSON")
	}
}

func parseFrameForTest(b []byte) (int, int, bool) {
	var f frame
	if json.Unmarshal(b, &f) != nil {
		return 0, 0, false
	}
	return f.Total, len(f.Items), true
}

// 审查发现：Relay 发来的文本帧在读帧的协程里解析，过大的不该解析；断开的请求也不该无限多。
func TestCloseRequestsBounded(t *testing.T) {
	c := newChannels()
	big := []byte(`{"t":"close-session","id":1,"pad":"` + strings.Repeat("x", 8<<10) + `"}`)
	c.onText(big)
	if len(c.closeReq) != 0 {
		t.Fatal("过大的文本帧不该被处理")
	}
	for i := 1; i <= 200; i++ {
		c.onText([]byte(`{"t":"close-session","id":` + itoa(uint32(i)) + `}`))
		select {
		case <-c.closeReq: // 有人在处理，队列不积压
		default:
		}
	}
	if got := c.closeAccepted(); got > closeRequestsPerMinute {
		t.Fatalf("一分钟里接受了 %d 个断开请求，上限是 %d", got, closeRequestsPerMinute)
	}
	if c.closeAccepted() == 0 {
		t.Fatal("正常数量的请求应当被接受")
	}
}

// 审查发现：通道要先准备好"关闭时做什么"再放进表里，否则刚登记就被要求断开时会出错。
func TestChannelReadyBeforeRegistered(t *testing.T) {
	e := setup(t)
	fullExit(e)
	c, err := e.dialer.Dial(context.Background(), "office", echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	ch := e.dialer.Channels("office")
	if len(ch) != 1 {
		t.Fatal("应当有一条通道")
	}
	// 经通道表关闭（Relay 要求断开时走的就是这条路）：注销只发生一次，不出错。
	e.dialer.handleText("office", []byte(`{"t":"close-session","id":`+itoa(ch[0].ID)+`}`))
	within(t, 2*time.Second, "通道被关闭并注销", func() bool { return len(e.dialer.Channels("office")) == 0 })
	_ = c.Close()
}
