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

	mu           sync.Mutex
	connected    bool
	relayVersion string
	relayLatest  string
	lastErr      string
	tunnels      atomic.Int32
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

	want := e.TunnelPub.Marshal()
	cfg := &ssh.ServerConfig{
		ServerVersion: versionPrefix + strconv.Itoa(ProtoVersion),
		MaxAuthTries:  2,
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), want) {
				return nil, nil
			}
			return nil, errors.New("不是登记的账号隧道密钥")
		},
	}
	cfg.AddHostKey(e.HostKey)
	nc.SetDeadline(time.Now().Add(20 * time.Second))
	conn, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		e.Log.Warn("隧道握手失败（对方没有通过认证）", "err", err)
		return
	}
	nc.SetDeadline(time.Time{})
	defer conn.Close()
	e.tunnels.Add(1)
	defer e.tunnels.Add(-1)
	e.Log.Info("隧道已建立")

	// 只回应保活，拒绝端口监听等其余全局请求。
	go func() {
		for r := range reqs {
			if r.WantReply {
				r.Reply(r.Type == "keepalive@webssh", nil)
			}
		}
	}()
	for nc := range chans {
		if nc.ChannelType() != "direct-tcpip" {
			nc.Reject(ssh.Prohibited, "只允许 direct-tcpip")
			continue
		}
		go e.forward(nc)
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
