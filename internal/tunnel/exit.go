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

// Exit 是出口节点：对 Relay 保持一条出站控制连接，有人要连时再拨一条数据连接，
// 在上面充当隧道的 SSH 服务端，替对方拨目标地址。
// 它只需要本机保存的节点身份密钥、账号隧道公钥和 Relay 令牌，不需要主密码。
type Exit struct {
	NodeID    string
	Relay     RelayConfig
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

// ExitStatus 是出口节点与 Relay 的连接状态。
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

// serve 拨入数据连接，并在上面充当隧道的 SSH 服务端。
func (e *Exit) serve(ctx context.Context, connID string) {
	ws, err := dialWS(ctx, e.Relay, "/v1/accept", url.Values{"conn": {connID}}, e.NodeID)
	if err != nil {
		e.Log.Warn("拨入数据连接失败", "err", err)
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	nc := wsNetConn(ctx, ws)
	defer nc.Close()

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
	if e.denied(req.Host) {
		nc.Reject(ssh.Prohibited, "这个出口节点禁止访问该地址")
		return
	}
	target, err := net.DialTimeout("tcp", net.JoinHostPort(req.Host, strconv.Itoa(int(req.Port))), 5*time.Second)
	if err != nil {
		reason := "连接被拒绝或不可达"
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			reason = "连接超时"
		}
		nc.Reject(ssh.ConnectionFailed, reason)
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		target.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	pipeConns(ch, target)
}
