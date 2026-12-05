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
	NodeID    string
	Relay     RelayConfig   // 只有 Run 使用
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
	// Retire 在通过认证的对端告知"本节点已被移除"时调用。可为 nil。
	Retire func()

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

func (e *Exit) control(ctx context.Context) error {
	c, err := dialWS(ctx, e.Relay, "/v1/control", nil, e.NodeID)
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
			T       string `json:"t"`
			Conn    string `json:"conn"`
			Version string `json:"version"`
			Latest  string `json:"latest"`
		}
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.T {
		case "hello":
			e.mu.Lock()
			e.relayVersion, e.relayLatest = m.Version, m.Latest
			e.mu.Unlock()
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
	ws, err := dialWS(ctx, e.Relay, "/v1/accept", url.Values{"conn": {connID}}, e.NodeID)
	if err != nil {
		e.Log.Warn("拨入数据连接失败", "err", err)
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
				b, _ := json.Marshal(Caps{Shell: e.shellAllowed(), Files: proto >= 4 && e.shellAllowed()})
				r.Reply(true, b)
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
		default:
			nc.Reject(ssh.Prohibited, "不支持的通道类型")
		}
	}
	e.Log.Info("隧道已关闭")
}

func (e *Exit) denied(host string) bool {
	if len(e.Deny) == 0 {
		return false
	}
	ips := []net.IP{net.ParseIP(host)}
	if ips[0] == nil {
		ips, _ = net.LookupIP(host)
	}
	for _, ip := range ips {
		for _, n := range e.Deny {
			if n.Contains(ip) {
				return true
			}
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
		req.Addr = net.JoinHostPort(open.Host, strconv.Itoa(int(open.Port)))
		if e.denied(open.Host) {
			e.Log.Warn("拒绝替对方拨号：地址在禁止访问的网段里", "target", req.Addr)
			nc.Reject(ssh.Prohibited, "这个出口节点禁止访问该地址")
			return
		}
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
	if e.denied(req.Host) {
		e.Log.Warn("拒绝替对方拨号：地址在禁止访问的网段里", "target", addr)
		nc.Reject(ssh.Prohibited, "这个出口节点禁止访问该地址")
		return
	}
	e.forwards.Add(1)
	defer e.forwards.Add(-1)
	started := time.Now()
	target, err := net.DialTimeout("tcp", addr, 5*time.Second)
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
	e.Log.Info("替对方拨号成功", "target", addr, "took", time.Since(started))
	defer func() { e.Log.Info("代理的连接已结束", "target", addr, "lasted", time.Since(started)) }()
	ch, reqs, err := nc.Accept()
	if err != nil {
		target.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	pipeConns(ch, target)
}
