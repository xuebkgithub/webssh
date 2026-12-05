// Package relay 实现 Relay Server：登记在线的出口节点，把发起端和出口节点的
// 两条 WebSocket 对接起来，原样转发二进制帧。它看不到目标地址和任何明文。
// 协议见 docs/接口与协议.md 第 5 节。
package relay

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// 协议版本。Relay 兼容当前和上一个版本。
const (
	Proto    = 1
	MinProto = 1

	HeaderProto = "X-WebSSH-Proto"
	HeaderNode  = "X-WebSSH-Node"
	// HeaderError 出现在 Relay 自己答的错误上，值是错误码。经它中转保险库时，Agent 靠这个头
	// 分清"Relay 答的 401"和"Vaultwarden 答的 401"。
	HeaderError = "X-WebSSH-Relay-Error"

	pingInterval = 25 * time.Second
	pingTimeout  = 50 * time.Second // 加上间隔共 75 秒无响应视为断开
	pairTimeout  = 10 * time.Second
)

// Config 是 Relay 的运行参数。
type Config struct {
	Token          string
	MaxConnections int           // 同时存在的配对连接上限
	MaxPerSource   int           // 同一个来源地址同时存在的配对连接上限；0 表示用默认值，负数表示不限
	IdleTimeout    time.Duration // 单条配对连接无数据多久后关闭
	TrustedProxy   bool          // 是否信任 CF-Connecting-IP 请求头
	// VaultUpstream 不为空时替 Agent 中转到 Vaultwarden 的流量，写法见 vault.go。
	VaultUpstream string
	// VaultMaxConnections 是中转的并发上限，和隧道的上限分开算。
	VaultMaxConnections int
}

// Server 的状态全部在内存里。
type Server struct {
	Version string
	// Latest 返回查到的最新版本（没有或没查过返回空）。
	Latest func() string

	cfg Config
	log *slog.Logger
	// token 是当前生效的令牌，可以在运行中更换（SetToken）。
	token   atomic.Pointer[string]
	started time.Time

	mu      sync.Mutex
	nodes   map[string]*node
	waiting map[string]*pairing
	active  atomic.Int32
	// perSource 是每个来源地址正在占用的配对连接数，由 mu 保护。
	perSource map[string]int
	// vault 是保险库中转的上游，nil 表示不提供。
	vault       *vaultUpstream
	vaultActive atomic.Int32
}

type node struct {
	id      string
	conn    *websocket.Conn
	cancel  context.CancelFunc
	since   time.Time
	version string
	ip      string
}

type pairing struct {
	nodeID string
	ready  chan *websocket.Conn // 出口节点拨入的数据连接
	done   chan struct{}        // 转发结束
}

// New 创建 Relay。
func New(cfg Config, log *slog.Logger) *Server {
	if cfg.MaxPerSource == 0 {
		cfg.MaxPerSource = 16
	}
	if cfg.MaxConnections <= 0 {
		cfg.MaxConnections = 64
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 10 * time.Minute
	}
	if cfg.VaultMaxConnections <= 0 {
		cfg.VaultMaxConnections = 16
	}
	s := &Server{cfg: cfg, log: log, nodes: map[string]*node{}, waiting: map[string]*pairing{}, started: time.Now()}
	s.token.Store(&cfg.Token)
	// 写法不对的上游在启动前就该被入口程序拦下；到了这里还不对，就当没有配置。
	if up, err := parseVaultUpstream(cfg.VaultUpstream); err != nil {
		log.Error("保险库中转没有启用：" + err.Error())
	} else {
		s.vault = up
	}
	return s
}

// SetToken 更换令牌，立即生效：已经建立的连接保留，之后的请求要用新令牌。
func (s *Server) SetToken(token string) {
	s.token.Store(&token)
	s.log.Info("令牌已更换，已有的连接保留，新的请求要用新令牌")
}

// Token 返回当前生效的令牌。
func (s *Server) Token() string { return *s.token.Load() }

// NodeStat 是一个在线节点。
type NodeStat struct {
	ID      string    `json:"id"`
	Since   time.Time `json:"since"`
	Version string    `json:"version,omitempty"`
	IP      string    `json:"ip"`
}

// Stats 是 Relay 此刻的运行情况，供管理命令查看。
type Stats struct {
	Version        string         `json:"version"`
	Latest         string         `json:"latest,omitempty"`
	Started        time.Time      `json:"started"`
	Nodes          []NodeStat     `json:"nodes"`
	Connections    int            `json:"connections"` // 隧道连接数，含正在配对的
	MaxConnections int            `json:"maxConnections"`
	MaxPerSource   int            `json:"maxPerSource"` // 负数表示不限
	Sources        map[string]int `json:"sources"`      // 各来源地址占用的连接数
	// Vault 是保险库中转的方式（空表示没有开），后两项是它此刻的连接数和上限。
	Vault               string `json:"vault"`
	VaultConnections    int    `json:"vaultConnections"`
	VaultMaxConnections int    `json:"vaultMaxConnections"`
}

// Stats 返回此刻的运行情况。
func (s *Server) Stats() Stats {
	st := Stats{Version: s.Version, Latest: s.latest(), Started: s.started, Nodes: []NodeStat{},
		MaxConnections: s.cfg.MaxConnections, MaxPerSource: s.cfg.MaxPerSource, Sources: map[string]int{}}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.nodes {
		st.Nodes = append(st.Nodes, NodeStat{ID: n.id, Since: n.since, Version: n.version, IP: n.ip})
	}
	sort.Slice(st.Nodes, func(i, j int) bool { return st.Nodes[i].ID < st.Nodes[j].ID })
	for src, c := range s.perSource {
		st.Sources[src] = c
	}
	st.Connections = int(s.active.Load())
	st.Vault, st.VaultConnections, st.VaultMaxConnections = s.VaultMode(), int(s.vaultActive.Load()), s.cfg.VaultMaxConnections
	return st
}

// Handler 返回 HTTP 处理器。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /v1/nodes", s.guard(s.handleNodes))
	mux.HandleFunc("GET /v1/control", s.guard(s.handleControl))
	mux.HandleFunc("GET /v1/connect", s.guard(s.handleConnect))
	mux.HandleFunc("GET /v1/accept", s.guard(s.handleAccept))
	switch s.VaultMode() {
	case VaultPipe:
		mux.HandleFunc("GET "+pathVaultPipe, s.guard(s.handleVaultPipe))
	case VaultHTTP:
		mux.Handle(pathVaultHTTP+"/", s.vaultGuard(s.vaultHTTPHandler()))
	}
	return mux
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustedProxy {
		if ip := r.Header.Get("CF-Connecting-IP"); ip != "" {
			return ip
		}
	}
	return r.RemoteAddr
}

func (s *Server) latest() string {
	if s.Latest == nil {
		return ""
	}
	return s.Latest()
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set(HeaderError, code)
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"code": code, "message": msg, "proto": Proto, "minProto": MinProto})
}

// guard 校验令牌和协议版本。令牌只从请求头读取，不放 URL。
func (s *Server) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(tok), []byte(s.Token())) != 1 {
			s.log.Warn("令牌错误", "ip", s.clientIP(r), "path", r.URL.Path)
			writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "令牌不正确")
			return
		}
		p, err := strconv.Atoi(r.Header.Get(HeaderProto))
		if err != nil || p < MinProto || p > Proto {
			who := "Agent"
			if err == nil && p > Proto {
				who = "Relay"
			}
			writeErr(w, http.StatusUpgradeRequired, "PROTO_UNSUPPORTED", "协议版本不兼容，请先更新 "+who)
			return
		}
		next(w, r)
	}
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	online := make([]map[string]any, 0, len(s.nodes))
	for _, n := range s.nodes {
		online = append(online, map[string]any{"id": n.id, "since": n.since, "version": n.version})
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(map[string]any{"version": s.Version, "latest": s.latest(), "proto": Proto, "nodes": online, "vault": s.VaultMode()})
}

func validID(id string) bool {
	if len(id) < 4 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// keepalive 定时发 ping，超时无响应就取消连接。需要另有协程在读这条连接。
func keepalive(ctx context.Context, cancel context.CancelFunc, c *websocket.Conn) {
	t := time.NewTicker(pingInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, pc := context.WithTimeout(ctx, pingTimeout)
			err := c.Ping(pctx)
			pc()
			if err != nil {
				cancel()
				return
			}
		}
	}
}

// handleControl 是出口节点的长连接：上报在线、接收"有人要连你"的通知。
func (s *Server) handleControl(w http.ResponseWriter, r *http.Request) {
	id := r.Header.Get(HeaderNode)
	if !validID(id) {
		writeErr(w, http.StatusBadRequest, "BAD_REQUEST", "节点 ID 无效")
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(4096)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	n := &node{id: id, conn: c, cancel: cancel, since: time.Now(), ip: s.clientIP(r)}
	s.mu.Lock()
	if old := s.nodes[id]; old != nil {
		old.cancel() // 同一节点重复上线，新连接顶替旧连接
	}
	s.nodes[id] = n
	s.mu.Unlock()
	s.log.Info("节点上线", "node", id, "ip", s.clientIP(r))
	defer func() {
		s.mu.Lock()
		if s.nodes[id] == n {
			delete(s.nodes, id)
		}
		s.mu.Unlock()
		s.log.Info("节点下线", "node", id)
	}()

	hello, _ := json.Marshal(map[string]any{"t": "hello", "proto": Proto, "version": s.Version, "latest": s.latest()})
	if c.Write(ctx, websocket.MessageText, hello) != nil {
		return
	}
	go keepalive(ctx, cancel, c)
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		var m struct {
			T       string `json:"t"`
			Conn    string `json:"conn"`
			Version string `json:"version"`
		}
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.T {
		case "hello":
			s.mu.Lock()
			n.version = m.Version
			s.mu.Unlock()
		case "reject":
			s.mu.Lock()
			if p := s.waiting[m.Conn]; p != nil && p.nodeID == id {
				delete(s.waiting, m.Conn)
				close(p.ready)
			}
			s.mu.Unlock()
		}
	}
}

// acquireSource 给请求的来源地址占一个名额：一个来源不能把全部名额占满。到了上限时
// 已经回了 429，返回 false。
func (s *Server) acquireSource(w http.ResponseWriter, r *http.Request) (release func(), ok bool) {
	if s.cfg.MaxPerSource <= 0 {
		return func() {}, true
	}
	src := s.sourceOf(r) // 不经代理时取到的是"地址:端口"，按地址算
	s.mu.Lock()
	if s.perSource == nil {
		s.perSource = map[string]int{}
	}
	over := s.perSource[src] >= s.cfg.MaxPerSource
	if !over {
		s.perSource[src]++
	}
	s.mu.Unlock()
	if over {
		s.log.Warn("来源的连接数已达上限", "ip", src, "limit", s.cfg.MaxPerSource)
		writeErr(w, http.StatusTooManyRequests, "RELAY_BUSY", "这个来源的中继连接数已达上限")
		return nil, false
	}
	return func() {
		s.mu.Lock()
		if s.perSource[src]--; s.perSource[src] <= 0 {
			delete(s.perSource, src)
		}
		s.mu.Unlock()
	}, true
}

// handleConnect 由发起端调用：通知目标节点拨入，然后把两条连接对接。
func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	nodeID := r.URL.Query().Get("node")
	s.mu.Lock()
	n := s.nodes[nodeID]
	s.mu.Unlock()
	if n == nil {
		writeErr(w, http.StatusNotFound, "NODE_OFFLINE", "出口节点不在线")
		return
	}
	if int(s.active.Add(1)) > s.cfg.MaxConnections {
		s.active.Add(-1)
		writeErr(w, http.StatusTooManyRequests, "RELAY_BUSY", "中继连接数已达上限")
		return
	}
	defer s.active.Add(-1)
	release, ok := s.acquireSource(w, r)
	if !ok {
		return
	}
	defer release()

	a, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer a.CloseNow()

	idb := make([]byte, 16)
	rand.Read(idb)
	connID := hex.EncodeToString(idb)
	p := &pairing{nodeID: nodeID, ready: make(chan *websocket.Conn, 1), done: make(chan struct{})}
	s.mu.Lock()
	s.waiting[connID] = p
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waiting, connID)
		s.mu.Unlock()
		close(p.done)
	}()

	msg, _ := json.Marshal(map[string]any{"t": "incoming", "conn": connID})
	wctx, wc := context.WithTimeout(r.Context(), 5*time.Second)
	err = n.conn.Write(wctx, websocket.MessageText, msg)
	wc()
	if err != nil {
		a.Close(websocket.StatusCode(4404), "NODE_OFFLINE")
		return
	}
	var b *websocket.Conn
	select {
	case b = <-p.ready:
	case <-time.After(pairTimeout):
	case <-r.Context().Done():
		return
	}
	if b == nil {
		a.Close(websocket.StatusCode(4408), "NODE_NO_ANSWER")
		return
	}
	s.log.Info("连接已对接", "node", nodeID, "ip", s.clientIP(r))
	start := time.Now()
	up, down := s.pipe(r.Context(), a, b)
	s.log.Info("连接结束", "node", nodeID, "seconds", int(time.Since(start).Seconds()), "bytes_to_node", up, "bytes_from_node", down)
}

// handleAccept 由出口节点调用，带上通知里的连接 ID。
func (s *Server) handleAccept(w http.ResponseWriter, r *http.Request) {
	connID := r.URL.Query().Get("conn")
	s.mu.Lock()
	p := s.waiting[connID]
	if p != nil && p.nodeID != r.Header.Get(HeaderNode) {
		p = nil
	}
	delete(s.waiting, connID)
	s.mu.Unlock()
	if p == nil {
		writeErr(w, http.StatusNotFound, "CONN_GONE", "连接不存在或已超时")
		return
	}
	b, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		close(p.ready)
		return
	}
	p.ready <- b
	// 这条连接由 handleConnect 那边转发，这里等到转发结束再返回。
	select {
	case <-p.done:
	case <-r.Context().Done():
	}
	b.CloseNow()
}

// pipe 在两条连接之间原样转发二进制帧，任一端关闭则另一端也关闭。
// 返回两个方向转发的字节数。
func (s *Server) pipe(parent context.Context, a, b *websocket.Conn) (aToB, bToA int64) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	a.SetReadLimit(1 << 20)
	b.SetReadLimit(1 << 20)
	var lastActive atomic.Int64
	lastActive.Store(time.Now().UnixNano())

	copyFrames := func(dst, src *websocket.Conn, n *int64) {
		defer cancel()
		for {
			typ, data, err := src.Read(ctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageBinary {
				continue
			}
			lastActive.Store(time.Now().UnixNano())
			wctx, wc := context.WithTimeout(ctx, 30*time.Second)
			err = dst.Write(wctx, websocket.MessageBinary, data)
			wc()
			if err != nil {
				return
			}
			atomic.AddInt64(n, int64(len(data)))
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); copyFrames(b, a, &aToB) }()
	go func() { defer wg.Done(); copyFrames(a, b, &bToA) }()
	go keepalive(ctx, cancel, a)
	go keepalive(ctx, cancel, b)
	go func() {
		t := time.NewTicker(min(30*time.Second, s.cfg.IdleTimeout/2))
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if time.Since(time.Unix(0, lastActive.Load())) > s.cfg.IdleTimeout {
					cancel()
					return
				}
			}
		}
	}()
	<-ctx.Done()
	a.CloseNow()
	b.CloseNow()
	wg.Wait()
	return atomic.LoadInt64(&aToB), atomic.LoadInt64(&bToA)
}
