package tunnel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

// Exit 是出口节点：在每条进来的连接上充当隧道的 SSH 服务端，替对方拨目标地址。
// 连接的来源有两种：Run 对 Relay 保持一条出站控制连接，有人要连时再拨一条数据
// 连接；Listen 从一个监听器上接受连接。
// 它只需要本机保存的节点身份密钥和账号隧道公钥（Relay 模式再加令牌），不需要主密码。
type Exit struct {
	NodeID string
	Relay  RelayConfig // 只有 Run 使用
	// RelayFunc 非 nil 时覆盖 Relay：控制连接和数据连接每次建立时都重新读取，
	// 这样令牌轮换后新连接用新令牌。
	RelayFunc func() RelayConfig
	// OnToken 在 Relay 通过控制连接下发新的子令牌时调用（见 subtoken.go）。可为 nil，此时忽略。
	OnToken   func(id, token string, expires time.Time)
	HostKey   ssh.Signer    // 节点身份密钥
	TunnelPub ssh.PublicKey // 只接受这一把账号隧道公钥
	Deny      []*net.IPNet  // 禁止替别人访问的网段，可空
	Version   string
	Log       *slog.Logger
	// Busy 返回 true 时拒绝新的隧道（例如正在更新）。
	Busy func() bool
	// Proxy 把一条目标连接交给出口端的会话进程持有，这样隧道断开后可以续传。
	// 为 nil 时本节点只提供版本 1 的隧道。
	Proxy func(ctx context.Context, req ProxyRequest) (attach func(net.Conn), err error)
	// Shell 报告本机现在是否允许其他 Agent 打开它的终端。为 nil 表示不允许。
	Shell func() bool
	// Peer 提供"其他 Agent 列出、接入、结束本机的终端会话"。为 nil 表示不提供。
	Peer *PeerSessions
	// PeerForwards 提供"其他 Agent 列出、启动、停止本机的端口转发"。为 nil 表示不提供。
	PeerForwards *PeerForwards
	// MaxProto 不为 0 时，本节点应答的协议版本不超过它。测试用它模拟旧版本的节点。
	MaxProto atomic.Int32
	// Retire 在通过认证的对端告知"本节点已被移除"时调用。可为 nil。
	Retire func()
	// AgentPort 返回本机 Agent 界面监听的端口。出口节点不替别人拨这个端口：经转发进来的
	// 连接在 Agent 看来来自本机，能改只允许本机改的开关。为 nil 时不检查。
	AgentPort func() int

	// serveFn 非 nil 时，Relay 数据连接交给它处理，不走账号隧道密钥的认证（Gate 用）。
	serveFn func(ctx context.Context, nc net.Conn)

	mu           sync.Mutex
	connected    bool
	relayVersion string
	relayLatest  string
	lastErr      string
	tunnels      atomic.Int32
	forwards     atomic.Int32
}

// ProxyRequest 是发起端要一条由会话进程持有的目标连接。
type ProxyRequest struct {
	// Resume 非空表示接回名为 Resume 的那条连接，其余字段不用。
	Resume string
	// Addr 是要连的目标地址。已经过禁止访问网段的检查。
	Addr string
	// Keep 是发起端不回来时保留连接的时长。
	Keep time.Duration
	// Shell 为 true 时不连目标地址，而是打开本机的终端，Cols 和 Rows 是窗口尺寸。
	Shell      bool
	Cols, Rows int
	// Files 为 true 时也不连目标地址，而是在续传流上提供本机磁盘的 SFTP 服务。
	Files bool
	// Client 为 true 表示请求来自远程客户端（经 Gate 进来），不是本账号的另一台 Agent。
	// 客户端的终端和文件只看令牌的范围，不受"允许其他 Agent 打开本机终端"之类开关的约束。
	Client bool
}

// ExitStatus 是出口节点的在线状态。Relay 模式下 Connected 表示控制连接在线，
// 监听模式下表示正在接受连接。
type ExitStatus struct {
	Connected    bool   `json:"connected"`
	RelayVersion string `json:"relayVersion,omitempty"`
	RelayLatest  string `json:"relayLatest,omitempty"`
	Tunnels      int    `json:"tunnels"`
	Error        string `json:"error,omitempty"`
}

// Status 返回当前状态。
func (e *Exit) Status() ExitStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	return ExitStatus{Connected: e.connected, RelayVersion: e.relayVersion, RelayLatest: e.relayLatest,
		Tunnels: int(e.tunnels.Load()), Error: e.lastErr}
}

// Tunnels 返回正在服务的隧道数量。
func (e *Exit) Tunnels() int { return int(e.tunnels.Load()) }

// Forwards 返回由本进程直接转发的目标连接数量（旧版本对端的 direct-tcpip 通道）。
// 这些连接随本进程结束而断开；会话进程持有的那些不算。
func (e *Exit) Forwards() int { return int(e.forwards.Load()) }

// Run 保持控制连接，断开后指数退避重连，直到 ctx 结束。
func (e *Exit) Run(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := e.control(ctx)
		e.mu.Lock()
		e.connected = false
		if err != nil && ctx.Err() == nil {
			e.lastErr = err.Error()
		}
		e.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		e.Log.Warn("与 Relay 的控制连接断开，稍后重连", "err", err, "wait", backoff.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

// relayConfig 返回当前应使用的 Relay 设置。
func (e *Exit) relayConfig() RelayConfig {
	if e.RelayFunc != nil {
		return e.RelayFunc()
	}
	return e.Relay
}

func (e *Exit) control(ctx context.Context) error {
	c, err := dialWS(ctx, e.relayConfig(), "/v1/control", nil, e.NodeID)
	if err != nil {
		return err
	}
	defer c.CloseNow()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	hello, _ := json.Marshal(map[string]any{"t": "hello", "proto": ProtoVersion, "version": e.Version})
	if err := c.Write(ctx, websocket.MessageText, hello); err != nil {
		return err
	}
	e.mu.Lock()
	e.connected, e.lastErr = true, ""
	e.mu.Unlock()
	e.Log.Info("已连上 Relay，出口节点在线", "node", e.NodeID)

	go func() {
		t := time.NewTicker(25 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pctx, pc := context.WithTimeout(ctx, 50*time.Second)
				err := c.Ping(pctx)
				pc()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return err
		}
		var m struct {
			T       string    `json:"t"`
			Conn    string    `json:"conn"`
			Version string    `json:"version"`
			Latest  string    `json:"latest"`
			ID      string    `json:"id"`
			Token   string    `json:"token"`
			Expires time.Time `json:"expires"`
		}
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.T {
		case "hello":
			e.mu.Lock()
			e.relayVersion, e.relayLatest = m.Version, m.Latest
			e.mu.Unlock()
		case "token":
			if e.OnToken != nil && m.ID != "" && m.Token != "" {
				e.OnToken(m.ID, m.Token, m.Expires)
			}
		case "incoming":
			if e.Busy != nil && e.Busy() {
				rej, _ := json.Marshal(map[string]any{"t": "reject", "conn": m.Conn, "reason": "busy"})
				c.Write(ctx, websocket.MessageText, rej)
				continue
			}
			go e.serve(ctx, m.Conn)
		}
	}
}

// Listen 从 ln 上接受连接并在每条上提供隧道服务，直到 ctx 结束或 ln 出错。
// 返回前关闭 ln。
func (e *Exit) Listen(ctx context.Context, ln net.Listener) error {
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	defer ln.Close()
	e.mu.Lock()
	e.connected, e.lastErr = true, ""
	e.mu.Unlock()
	e.Log.Info("出口节点在线", "node", e.NodeID, "addr", ln.Addr().String())
	for {
		nc, err := ln.Accept()
		if err != nil {
			e.mu.Lock()
			e.connected = false
			if ctx.Err() == nil {
				e.lastErr = err.Error()
			}
			e.mu.Unlock()
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if e.Busy != nil && e.Busy() {
			nc.Close()
			continue
		}
		go e.serveConn(ctx, nc)
	}
}

// serve 拨入 Relay 的数据连接，并在上面提供隧道服务。
func (e *Exit) serve(ctx context.Context, connID string) {
	ws, err := dialWS(ctx, e.relayConfig(), "/v1/accept", url.Values{"conn": {connID}}, e.NodeID)
	if err != nil {
		e.Log.Warn("拨入数据连接失败", "err", err)
		return
	}
	if e.serveFn != nil {
		e.serveFn(ctx, wsNetConn(ws))
		return
	}
	e.serveConn(ctx, wsNetConn(ws))
}

// serveConn 在 nc 上充当隧道的 SSH 服务端，直到对端断开或 ctx 结束。它负责关闭 nc。
func (e *Exit) serveConn(ctx context.Context, nc net.Conn) {
	defer nc.Close()
	stop := context.AfterFunc(ctx, func() { nc.Close() })
	defer stop()

	// 先看发起端的版本，再回双方都支持的最高版本。
	nc.SetDeadline(time.Now().Add(20 * time.Second))
	peer, ok, wrapped, err := readVersionLine(nc)
	if err != nil {
		e.Log.Warn("隧道握手失败（对方没有发来版本）", "err", err)
		return
	}
	nc = wrapped
	own := ProtoVersion
	if e.Proxy == nil {
		own = 1
	}
	if m := int(e.MaxProto.Load()); m > 0 && m < own {
		own = m
	}
	proto := own
	if ok && peer < proto {
		proto = peer
	}
	if !ok || proto < MinProto {
		// 不认识的版本串：按最低版本应答，对方通不过认证就会被拒绝。
		proto = MinProto
	}

	want := e.TunnelPub.Marshal()
	cfg := &ssh.ServerConfig{
		ServerVersion: versionPrefix + strconv.Itoa(proto),
		MaxAuthTries:  2,
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), want) {
				return nil, nil
			}
			return nil, errors.New("不是登记的账号隧道密钥")
		},
	}
	cfg.AddHostKey(e.HostKey)
	conn, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		e.Log.Warn("隧道握手失败（对方没有通过认证）", "err", err)
		return
	}
	nc.SetDeadline(time.Time{})
	defer conn.Close()
	e.tunnels.Add(1)
	defer e.tunnels.Add(-1)
	e.Log.Info("隧道已建立", "proto", proto)

	// 只回应保活和功能查询，拒绝端口监听等其余全局请求。
	forwardSlots := make(chan struct{}, forwardCtlLimit)
	go func() {
		for r := range reqs {
			if !r.WantReply {
				continue
			}
			if r.Type == retireRequest && e.Retire != nil {
				e.Log.Warn("本账号的另一台 Agent 通知：本机已被从出口节点名单里移除")
				r.Reply(true, nil)
				go e.Retire()
				continue
			}
			if r.Type == capsRequest && proto >= 3 {
				b, _ := json.Marshal(Caps{Shell: e.shellAllowed(), Files: proto >= 4 && e.shellAllowed(), UDP: proto >= 5,
					Sessions: proto >= 6 && e.sessionsAllowed(), Forwards: proto >= 8 && e.forwardsAllowed()})
				r.Reply(true, b)
				continue
			}
			if (r.Type == sessionsRequest || r.Type == endSessionRequest) && proto >= 6 {
				_ = r.Reply(true, e.sessionsRequest(r.Type, r.Payload, proto))
				continue
			}
			if (r.Type == forwardsRequest || r.Type == forwardCtlRequest) && proto >= 8 {
				e.forwardRequest(r, forwardSlots)
				continue
			}
			if r.Type == openShellRequest && proto >= 7 {
				// 起会话进程可能要几秒：不占着这个循环，免得同一条隧道上的保活和别的请求排在后面。
				go e.openShell(r)
				continue
			}
			r.Reply(r.Type == "keepalive@webssh", nil)
		}
	}()
	for nc := range chans {
		switch {
		case nc.ChannelType() == "direct-tcpip":
			go e.forward(nc)
		case nc.ChannelType() == proxyChannel && proto >= 2:
			go e.proxy(ctx, nc)
		case nc.ChannelType() == shellChannel && proto >= 3:
			go e.shell(ctx, nc)
		case nc.ChannelType() == filesChannel && proto >= 4:
			go e.files(ctx, nc)
		case nc.ChannelType() == udpChannel && proto >= 5:
			go e.udp(nc)
		case nc.ChannelType() == attachChannel && proto >= 6:
			go e.attach(nc)
		default:
			nc.Reject(ssh.Prohibited, "不支持的通道类型")
		}
	}
	e.Log.Info("隧道已关闭")
}

// 拒绝替对方拨号的原因，经通道拒绝消息返回给发起端。
const (
	reasonDenied    = "这个出口节点禁止访问该地址"
	reasonSelf      = "出口节点不允许经它访问它自己的 Agent 界面"
	reasonNoResolve = "出口节点解析不了这个域名"
)

// targets 把目标解析成地址，并检查允不允许替对方访问。域名只解析这一次：检查的和
// 随后拨的是同一组地址，不给"检查时是一个地址、拨号时换成另一个"留机会。
// reason 不为空表示拒绝。
func (e *Exit) targets(host string, port int) (ips []net.IP, reason string) {
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		cancel()
		if err != nil || len(addrs) == 0 {
			return nil, reasonNoResolve
		}
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	for _, ip := range ips {
		for _, n := range e.Deny {
			if n.Contains(ip) {
				return nil, reasonDenied
			}
		}
	}
	if e.AgentPort != nil && port == e.AgentPort() {
		for _, ip := range ips {
			if isLocalIP(ip) {
				return nil, reasonSelf
			}
		}
	}
	return ips, ""
}

// isLocalIP 报告 ip 是不是本机的地址。
func isLocalIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsUnspecified() {
		return true
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

func (e *Exit) shellAllowed() bool { return e.Proxy != nil && e.Shell != nil && e.Shell() }

// shell 处理一个 shell@webssh 通道：对方要打开本机的终端。本机没有允许时拒绝。
func (e *Exit) shell(ctx context.Context, nc ssh.NewChannel) {
	var open shellOpen
	if err := ssh.Unmarshal(nc.ExtraData(), &open); err != nil {
		nc.Reject(ssh.ConnectionFailed, "请求格式错误")
		return
	}
	if !e.shellAllowed() {
		e.Log.Warn("拒绝了其他 Agent 打开本机终端的请求：本机没有允许")
		nc.Reject(ssh.Prohibited, shellDisabled)
		return
	}
	e.handOver(ctx, nc, ProxyRequest{Shell: true, Cols: int(open.Cols), Rows: int(open.Rows), Keep: time.Duration(open.KeepSeconds) * time.Second})
}

func (e *Exit) sessionsAllowed() bool {
	return e.Proxy != nil && e.Peer != nil && e.Peer.Allowed != nil && e.Peer.Allowed()
}

// sessionsDenied 记下一次因为没有允许而拒绝的请求。
func (e *Exit) sessionsDenied(what, id, from string) {
	// id 和 from 是对方给的，可能很长：进日志之前截短。
	e.Log.Warn("拒绝了其他 Agent 查看或接入本机会话的请求：本机没有允许", "what", what, "session", clip(id), "from", clip(from))
	if e.Peer != nil && e.Peer.Denied != nil {
		e.Peer.Denied(what, id, from)
	}
}

// clip 把对方给的字符串截到 64 个字节以内。
func clip(s string) string {
	if len(s) > 64 {
		return s[:64] + "…"
	}
	return s
}

// openerAllowed 报告自报为 from 的 Agent 是不是会话 id 的打开者，并且本机仍允许打开终端：
// 是的话，它对这个会话的接入和结束不看"允许查看和接入会话"的开关。ready 为假表示现在
// 说不准，对方应当过一会儿再试。
func (e *Exit) openerAllowed(id, from string) (allowed, ready bool) {
	if !e.shellAllowed() || e.Peer == nil || e.Peer.Opened == nil {
		return false, true
	}
	return e.Peer.Opened(id, from)
}

// openShell 处理 openshell@webssh 请求：对方要本机新建一个本机终端会话。和 shell@webssh
// 受同一个开关限制。应答送不出去（对方已经不等了）时，把刚建的会话收掉。
func (e *Exit) openShell(r *ssh.Request) {
	reply := func(v openShellReply) error {
		b, _ := json.Marshal(v)
		return r.Reply(true, b)
	}
	var q openShellQuery
	if err := ssh.Unmarshal(r.Payload, &q); err != nil {
		_ = reply(openShellReply{Error: "BAD_REQUEST"})
		return
	}
	if e.Peer == nil || e.Peer.Open == nil {
		_ = reply(openShellReply{Error: openShellUnsupported})
		return
	}
	if !e.shellAllowed() {
		e.Log.Warn("拒绝了其他 Agent 打开本机终端的请求：本机没有允许", "from", clip(q.From))
		_ = reply(openShellReply{Error: shellDisabled})
		return
	}
	id, err := e.Peer.Open(int(q.Cols), int(q.Rows), q.From)
	if err != nil {
		_ = reply(openShellReply{Error: err.Error()})
		return
	}
	if err := reply(openShellReply{ID: id}); err != nil && e.Peer.End != nil {
		e.Log.Warn("替其他 Agent 打开的本机终端没能告诉对方，已收掉", "session", id, "err", err)
		_ = e.Peer.End(id, q.From, false)
	}
}

// sessionsRequest 处理 sessions@webssh 和 endsession@webssh 请求，返回应答的内容。
// proto 是这条隧道协商下来的版本：版本 7 起 endsession@webssh 的内容是 endQuery。
func (e *Exit) sessionsRequest(typ string, payload []byte, proto int) []byte {
	reply := func(r sessionsReply) []byte {
		b, _ := json.Marshal(r)
		return b
	}
	end := typ == endSessionRequest
	var q endQuery
	if end && proto >= 7 {
		if err := ssh.Unmarshal(payload, &q); err != nil {
			return reply(sessionsReply{Error: "BAD_REQUEST"})
		}
	} else {
		var old sessionsQuery
		if err := ssh.Unmarshal(payload, &old); err != nil {
			return reply(sessionsReply{Error: "BAD_REQUEST"})
		}
		q.ID, q.From = old.ID, old.From
	}
	allowed := e.sessionsAllowed()
	if !allowed && end {
		var ready bool
		if allowed, ready = e.openerAllowed(q.ID, q.From); !ready {
			return reply(sessionsReply{Error: sessionNotReady})
		}
	}
	if !allowed {
		what := "list"
		if end {
			what = "end"
		}
		e.sessionsDenied(what, q.ID, q.From)
		return reply(sessionsReply{Error: sessionsDisabled})
	}
	if end {
		if err := e.Peer.End(q.ID, q.From, q.IfUnused); err != nil {
			return reply(sessionsReply{Error: sessionGone})
		}
		return reply(sessionsReply{})
	}
	list, err := e.Peer.List(q.From)
	if err != nil {
		return reply(sessionsReply{Error: "INTERNAL"})
	}
	return reply(sessionsReply{Sessions: list})
}

// attach 处理一个 attach@webssh 通道：对方要接入本机一个正在运行的终端会话。
func (e *Exit) attach(nc ssh.NewChannel) {
	var open attachOpen
	if err := ssh.Unmarshal(nc.ExtraData(), &open); err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "请求格式错误")
		return
	}
	allowed := e.sessionsAllowed()
	if !allowed {
		var ready bool
		if allowed, ready = e.openerAllowed(open.ID, open.From); !ready {
			_ = nc.Reject(ssh.ConnectionFailed, sessionNotReady)
			return
		}
	}
	if !allowed {
		e.sessionsDenied("attach", open.ID, open.From)
		_ = nc.Reject(ssh.Prohibited, sessionsDisabled)
		return
	}
	serve, err := e.Peer.Attach(AttachRequest{ID: open.ID, Offset: int64(open.Offset), Client: open.Client, From: open.From})
	if err != nil {
		reason := sessionNotReady
		if errors.Is(err, ErrSessionGone) {
			reason = sessionGone
		}
		_ = nc.Reject(ssh.ConnectionFailed, reason)
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	serve(chanConn{ch})
}

// files 处理一个 files@webssh 通道：对方要读写本机的磁盘。和终端是同一个开关。
func (e *Exit) files(ctx context.Context, nc ssh.NewChannel) {
	var open filesOpen
	if err := ssh.Unmarshal(nc.ExtraData(), &open); err != nil {
		nc.Reject(ssh.ConnectionFailed, "请求格式错误")
		return
	}
	if !e.shellAllowed() {
		e.Log.Warn("拒绝了其他 Agent 访问本机文件的请求：本机没有允许")
		nc.Reject(ssh.Prohibited, shellDisabled)
		return
	}
	e.handOver(ctx, nc, ProxyRequest{Files: true, Keep: time.Duration(open.KeepSeconds) * time.Second})
}

// proxy 处理一个 proxy@webssh 通道：目标连接由会话进程持有，这里只把通道交给它。
func (e *Exit) proxy(ctx context.Context, nc ssh.NewChannel) {
	var open proxyOpen
	if err := ssh.Unmarshal(nc.ExtraData(), &open); err != nil {
		nc.Reject(ssh.ConnectionFailed, "请求格式错误")
		return
	}
	req := ProxyRequest{Resume: open.Resume, Keep: time.Duration(open.KeepSeconds) * time.Second}
	if open.Resume == "" {
		if open.Port == 0 || open.Port > 65535 {
			nc.Reject(ssh.ConnectionFailed, "请求格式错误")
			return
		}
		ips, reason := e.targets(open.Host, int(open.Port))
		if reason != "" {
			e.Log.Warn("拒绝替对方拨号", "target", net.JoinHostPort(open.Host, strconv.Itoa(int(open.Port))), "reason", reason)
			nc.Reject(ssh.Prohibited, reason)
			return
		}
		// 交给会话进程的是解析好的地址，它不再解析一遍。
		req.Addr = net.JoinHostPort(ips[0].String(), strconv.Itoa(int(open.Port)))
	}
	e.handOver(ctx, nc, req)
}

// handOver 让会话进程准备好，然后接受通道并交给它。
func (e *Exit) handOver(ctx context.Context, nc ssh.NewChannel, req ProxyRequest) {
	attach, err := e.Proxy(ctx, req)
	if err != nil {
		var te *TargetError
		reason := "出口节点内部错误"
		switch {
		case errors.Is(err, ErrResumeGone):
			reason = resumeGone
		case errors.As(err, &te):
			reason = te.Reason
		default:
			e.Log.Warn("无法把连接交给会话进程", "target", req.Addr, "resume", req.Resume, "err", err)
		}
		nc.Reject(ssh.ConnectionFailed, reason)
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		attach(nil)
		return
	}
	go ssh.DiscardRequests(reqs)
	attach(chanConn{ch})
}

// forward 处理一个 direct-tcpip 通道：拨目标地址并双向转发。
func (e *Exit) forward(nc ssh.NewChannel) {
	var req struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}
	if err := ssh.Unmarshal(nc.ExtraData(), &req); err != nil || req.Port == 0 || req.Port > 65535 {
		nc.Reject(ssh.ConnectionFailed, "请求格式错误")
		return
	}
	addr := net.JoinHostPort(req.Host, strconv.Itoa(int(req.Port)))
	ips, reason := e.targets(req.Host, int(req.Port))
	if reason != "" {
		e.Log.Warn("拒绝替对方拨号", "target", addr, "reason", reason)
		nc.Reject(ssh.Prohibited, reason)
		return
	}
	e.forwards.Add(1)
	defer e.forwards.Add(-1)
	started := time.Now()
	// 逐个试解析出来的地址，一共 5 秒。
	var target net.Conn
	var err error
	deadline := time.Now().Add(5 * time.Second)
	for _, ip := range ips {
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		if target, err = net.DialTimeout("tcp", net.JoinHostPort(ip.String(), strconv.Itoa(int(req.Port))), left); err == nil {
			break
		}
	}
	if target == nil && err == nil {
		err = context.DeadlineExceeded
	}
	if err != nil {
		reason := "连接被拒绝或不可达"
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			reason = "连接超时"
		}
		e.Log.Warn("替对方拨号失败", "target", addr, "err", err, "took", time.Since(started))
		nc.Reject(ssh.ConnectionFailed, reason)
		return
	}
	// 端口转发时每条连接走一次这里，网页一开就是几十条，所以记在调试级别。
	e.Log.Debug("替对方拨号成功", "target", addr, "took", time.Since(started))
	defer func() { e.Log.Debug("代理的连接已结束", "target", addr, "lasted", time.Since(started)) }()
	ch, reqs, err := nc.Accept()
	if err != nil {
		target.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	pipeConns(ch, target)
}
