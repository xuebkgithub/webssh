package tunnel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
)

// Gate 是 Agent 为客户端（webssh-client）开的入口：一个独立于出口节点的隧道 SSH 服务端。
// 认证用客户端加入时绑定的公钥；只接受白名单里的请求和通道（见 serveConn），
// 转发目标连接、打开终端、端口转发一律拒绝。会话和文件的处理复用 Exit 的实现，
// 是否允许只看客户端令牌的范围，不看 Agent 上"允许其他 Agent ……"的开关。
type Gate struct {
	NodeID  string
	HostKey ssh.Signer
	Version string
	Log     *slog.Logger
	// Relay 返回经 Relay 上线用的设置，Run 使用，每次建立连接时读取。
	Relay func() RelayConfig
	// OnToken 在 Relay 下发新的子令牌时调用。可为 nil。
	OnToken func(id, token string, expires time.Time)
	// Auth 按公钥找客户端。找不到、已过期或已吊销时返回 false。
	Auth func(key ssh.PublicKey) (ClientGrant, bool)
	// CheckJoin 检查加入口令（SSH 用户名是客户端 ID）。不消耗它。为 nil 时不接受加入。
	CheckJoin func(clientID, secret string) bool
	// Join 在口令认证通过后处理 join@webssh：登记客户端公钥并返回应答（JSON）。这里消耗口令。
	Join func(clientID, secret string, key ssh.PublicKey, host, version string) (reply []byte, err error)
	// Config 返回 config@webssh 的应答（JSON）。调用前已核对 config 范围。
	Config func(g ClientGrant, req []byte) []byte
	// Peer 是 Agent 的会话钩子。Allowed、Open、Opened 被 Gate 替换，其余沿用。
	Peer *PeerSessions
	// Proxy 把文件通道交给会话进程。
	Proxy func(ctx context.Context, req ProxyRequest) (func(net.Conn), error)
	// OnFiles 在客户端打开一个文件通道时调用，用来记认证日志。可为 nil。
	OnFiles func(clientID string)
	// Seen 在客户端认证成功时调用，记最后连接时间。可为 nil。
	Seen func(clientID string)

	now func() time.Time // 测试用，为 nil 时是 time.Now
	// 测试用，为 0 时分别用 gateHandshake 和 gateJoinIdle。
	handshake, joinIdle time.Duration

	once sync.Once
	lm   *limiter
	pre  atomic.Int32

	mu    sync.Mutex
	conns map[string]map[*ssh.ServerConn]struct{}
}

// ClientGrant 是一个客户端的身份和授权范围。
type ClientGrant struct {
	ID     string
	Scopes []string
}

// Has 报告是否带有某个范围。
func (g ClientGrant) Has(scope string) bool {
	for _, s := range g.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

const (
	joinRequest   = "join@webssh"
	configRequest = "config@webssh"
	scopeDenied   = "SCOPE_DENIED"

	// preauthLimit 是同时处于握手和认证阶段的连接数上限。
	preauthLimit = 16
	// gateHandshake 是握手和认证的总时限。
	gateHandshake = 20 * time.Second
	// gateJoinIdle 是加入连接（口令认证）通过认证后最多保持的时间。
	gateJoinIdle = 60 * time.Second
	// relaySource 标记经 Relay 进来的连接。Relay 已经认证过子令牌，所以这些连接不做失败计数
	// 和封禁（否则一个拿到子令牌的人能让全部经 Relay 的客户端被封），只受未认证并发上限约束。
	relaySource = "relay"
)

// joinQuery 是 join@webssh 请求的内容（JSON）。
type joinQuery struct {
	Key     string `json:"key"` // authorized_keys 格式的客户端公钥
	Host    string `json:"host"`
	Version string `json:"version"`
}

func (g *Gate) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

func (g *Gate) lim() *limiter {
	g.once.Do(func() { g.lm = newLimiter(g.clock) })
	return g.lm
}

func (g *Gate) log() *slog.Logger {
	if g.Log == nil {
		return discard
	}
	return g.Log
}

// Run 经 Relay 上线，直到 ctx 结束。
func (g *Gate) Run(ctx context.Context) {
	e := &Exit{NodeID: g.NodeID, RelayFunc: g.Relay, OnToken: g.OnToken, Version: g.Version, Log: g.log()}
	e.serveFn = func(ctx context.Context, nc net.Conn) { g.serveConn(ctx, nc, relaySource) }
	e.Run(ctx)
}

// Listen 从 ln 上接受直连的客户端，直到 ctx 结束或 ln 出错。返回前关闭 ln。
func (g *Gate) Listen(ctx context.Context, ln net.Listener) error {
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	defer func() { _ = ln.Close() }()
	for {
		nc, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			// 临时性错误（例如文件描述符用尽）：稍等再试，不让入口因此下线。
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() || errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) {
				g.log().Warn("客户端入口：接受连接出错，稍后重试", "err", err)
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(50 * time.Millisecond):
				}
				continue
			}
			return err
		}
		go g.serveConn(ctx, nc, sourceKey(nc.RemoteAddr()))
	}
}

// Kick 断开指定客户端的全部连接，返回断开的数量。
func (g *Gate) Kick(clientID string) int {
	g.mu.Lock()
	set := g.conns[clientID]
	list := make([]*ssh.ServerConn, 0, len(set))
	for c := range set {
		list = append(list, c)
	}
	g.mu.Unlock()
	for _, c := range list {
		_ = c.Close()
	}
	return len(list)
}

func (g *Gate) track(id string, c *ssh.ServerConn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conns == nil {
		g.conns = map[string]map[*ssh.ServerConn]struct{}{}
	}
	if g.conns[id] == nil {
		g.conns[id] = map[*ssh.ServerConn]struct{}{}
	}
	g.conns[id][c] = struct{}{}
}

func (g *Gate) untrack(id string, c *ssh.ServerConn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.conns[id], c)
	if len(g.conns[id]) == 0 {
		delete(g.conns, id)
	}
}

// 认证方式记在 SSH 的 Permissions.Extensions 里。
const (
	extMode   = "mode"
	modeKey   = "key"
	modeJoin  = "join"
	extClient = "client"
	extSecret = "secret"
)

// serveConn 在 nc 上充当 Gate 的 SSH 服务端。source 是限流的键。它负责关闭 nc。
func (g *Gate) serveConn(ctx context.Context, nc net.Conn, source string) {
	raw := nc // 下面 nc 会换成包了版本行的连接，这里留一个不再改动的，给 AfterFunc 和 defer 用
	defer func() { _ = raw.Close() }()
	limited := source != relaySource
	if limited && g.lim().banned(source) {
		return
	}
	if g.pre.Add(1) > preauthLimit {
		g.pre.Add(-1)
		return
	}
	preDone := sync.OnceFunc(func() { g.pre.Add(-1) })
	defer preDone()
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()

	hs := g.handshake
	if hs == 0 {
		hs = gateHandshake
	}
	_ = nc.SetDeadline(time.Now().Add(hs))
	peer, ok, wrapped, err := readVersionLine(nc)
	if err != nil {
		// 沉默、超时或发来乱码：和认证失败一样记一次，免得一个来源占着未认证名额而不被封。
		if limited && ctx.Err() == nil {
			g.lim().fail(source)
		}
		return
	}
	nc = wrapped
	proto := ProtoVersion
	if ok && peer < proto {
		proto = peer
	}
	if !ok || proto < MinProto {
		proto = MinProto
	}

	var authedKey ssh.PublicKey
	cfg := &ssh.ServerConfig{
		ServerVersion: versionPrefix + strconv.Itoa(proto),
		MaxAuthTries:  2,
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if g.Auth == nil {
				return nil, errors.New("未知的客户端")
			}
			grant, ok := g.Auth(key)
			if !ok {
				return nil, errors.New("未知的客户端")
			}
			authedKey = key
			return &ssh.Permissions{Extensions: map[string]string{extMode: modeKey, extClient: grant.ID}}, nil
		},
	}
	if g.CheckJoin != nil && g.Join != nil {
		cfg.PasswordCallback = func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if !g.CheckJoin(c.User(), string(pw)) {
				return nil, errors.New("加入口令无效")
			}
			return &ssh.Permissions{Extensions: map[string]string{extMode: modeJoin, extClient: c.User(), extSecret: string(pw)}}, nil
		}
	}
	cfg.AddHostKey(g.HostKey)
	conn, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		if limited && ctx.Err() == nil {
			g.lim().fail(source)
		}
		g.log().Warn("客户端入口：握手或认证失败", "source", source, "err", err)
		return
	}
	if conn.Permissions.Extensions[extMode] == modeJoin {
		// 加入连接只需要发一条 join@webssh：不让它无限期占着。
		idle := g.joinIdle
		if idle == 0 {
			idle = gateJoinIdle
		}
		_ = nc.SetDeadline(time.Now().Add(idle))
	} else {
		_ = nc.SetDeadline(time.Time{})
	}
	preDone()
	defer func() { _ = conn.Close() }()

	mode := conn.Permissions.Extensions[extMode]
	clientID := conn.Permissions.Extensions[extClient]
	log := g.log().With("client", clip(clientID), "mode", mode)

	var grant ClientGrant
	if mode == modeKey {
		g.track(clientID, conn)
		defer g.untrack(clientID, conn)
		// 登记之后再核对一次：认证与登记之间被吊销的客户端不会漏掉。
		var ok bool
		if grant, ok = g.Auth(authedKey); !ok {
			log.Warn("客户端入口：认证后发现客户端已被吊销")
			return
		}
		if g.Seen != nil {
			g.Seen(grant.ID)
		}
	}
	log.Info("客户端入口：连接已建立")
	defer log.Info("客户端入口：连接已关闭")

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _ = conn.Wait(); cancel() }()

	if mode == modeJoin {
		g.serveJoin(conn, reqs, chans, log, clientID, conn.Permissions.Extensions[extSecret])
		return
	}

	in := &Exit{Log: log, Proxy: g.proxyFor(clientID), Shell: func() bool { return grant.Has("files") }}
	if g.Peer != nil {
		p := *g.Peer
		p.Allowed = func() bool { return grant.Has("sessions") }
		p.Open, p.Opened = nil, nil
		if attach := p.Attach; attach != nil {
			p.Attach = func(req AttachRequest) (func(net.Conn), error) {
				req.ViaGate = true
				return attach(req)
			}
		}
		in.Peer = &p
	}
	go g.serveRequests(reqs, in, grant, proto)
	for nc := range chans {
		switch {
		case nc.ChannelType() == filesChannel && proto >= 4:
			go in.files(cctx, nc)
		case nc.ChannelType() == attachChannel && proto >= 6:
			go g.attach(in, nc, grant)
		default:
			_ = nc.Reject(ssh.Prohibited, "不支持的通道类型")
		}
	}
}

// proxyFor 包一层 g.Proxy：标明请求来自远程客户端，需要时记录文件通道。
func (g *Gate) proxyFor(clientID string) func(ctx context.Context, req ProxyRequest) (func(net.Conn), error) {
	if g.Proxy == nil {
		return nil
	}
	return func(ctx context.Context, req ProxyRequest) (func(net.Conn), error) {
		req.Client = true
		if req.Files && g.OnFiles != nil {
			g.OnFiles(clientID)
		}
		return g.Proxy(ctx, req)
	}
}

// serveRequests 回应白名单里的请求，其余一律回 false。
func (g *Gate) serveRequests(reqs <-chan *ssh.Request, in *Exit, grant ClientGrant, proto int) {
	for r := range reqs {
		switch {
		case r.Type == "keepalive@webssh":
			if r.WantReply {
				_ = r.Reply(true, nil)
			}
		case r.Type == capsRequest && proto >= 3:
			b, _ := json.Marshal(Caps{Files: proto >= 4 && grant.Has("files"), Sessions: proto >= 6 && grant.Has("sessions")})
			_ = r.Reply(true, b)
		case (r.Type == sessionsRequest || r.Type == endSessionRequest) && proto >= 6:
			_ = r.Reply(true, in.sessionsRequest(r.Type, g.forceFromPayload(r.Type, r.Payload, proto, grant.ID), proto))
		case r.Type == configRequest:
			if !grant.Has("config") || g.Config == nil {
				b, _ := json.Marshal(map[string]string{"error": scopeDenied})
				_ = r.Reply(true, b)
				continue
			}
			_ = r.Reply(true, g.Config(grant, r.Payload))
		default:
			if r.WantReply {
				_ = r.Reply(false, nil)
			}
		}
	}
}

// forceFromPayload 把会话请求里自报的 from 换成客户端 ID。内容解不开时原样交给 sessionsRequest，由它应答格式错误。
func (g *Gate) forceFromPayload(typ string, payload []byte, proto int, id string) []byte {
	if typ == endSessionRequest && proto >= 7 {
		var q endQuery
		if ssh.Unmarshal(payload, &q) != nil {
			return payload
		}
		q.From = id
		return ssh.Marshal(&q)
	}
	var q sessionsQuery
	if ssh.Unmarshal(payload, &q) != nil {
		return payload
	}
	q.From = id
	return ssh.Marshal(&q)
}

// fromChannel 换掉通道开通请求的内容。
type fromChannel struct {
	ssh.NewChannel
	extra []byte
}

func (c fromChannel) ExtraData() []byte { return c.extra }

// attach 接入会话：自报的 from 换成客户端 ID。
func (g *Gate) attach(in *Exit, nc ssh.NewChannel, grant ClientGrant) {
	var open attachOpen
	if ssh.Unmarshal(nc.ExtraData(), &open) != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "请求格式错误")
		return
	}
	open.From = grant.ID
	in.attach(fromChannel{nc, ssh.Marshal(&open)})
}

// serveJoin 服务口令认证出来的连接：只处理一次 join@webssh 和保活。
func (g *Gate) serveJoin(conn *ssh.ServerConn, reqs <-chan *ssh.Request, chans <-chan ssh.NewChannel, log *slog.Logger, clientID, secret string) {
	go func() {
		for nc := range chans {
			_ = nc.Reject(ssh.Prohibited, "不支持的通道类型")
		}
	}()
	joined := false
	for r := range reqs {
		switch {
		case r.Type == "keepalive@webssh":
			if r.WantReply {
				_ = r.Reply(true, nil)
			}
		case r.Type == joinRequest && !joined:
			joined = true
			reply, err := g.handleJoin(clientID, secret, r.Payload)
			if err != nil {
				log.Warn("客户端入口：加入失败", "err", err)
				b, _ := json.Marshal(map[string]string{"error": "JOIN_REJECTED"})
				_ = r.Reply(true, b)
				continue
			}
			log.Info("客户端入口：客户端已加入")
			_ = r.Reply(true, reply)
		default:
			if r.WantReply {
				_ = r.Reply(false, nil)
			}
		}
	}
}

func (g *Gate) handleJoin(clientID, secret string, payload []byte) ([]byte, error) {
	var q joinQuery
	if err := json.Unmarshal(payload, &q); err != nil {
		return nil, errors.New("加入请求格式错误")
	}
	key, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(q.Key))
	if err != nil || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("客户端公钥无效")
	}
	return g.Join(clientID, secret, key, clip(q.Host), clip(q.Version))
}
