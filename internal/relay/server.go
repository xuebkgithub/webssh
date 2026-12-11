// Package relay 实现 Relay Server：登记在线的出口节点，把发起端和出口节点的
// 两条 WebSocket 对接起来，原样转发二进制帧。它看不到目标地址和任何明文。
// 协议见 docs/接口与协议.md 第 5 节。
package relay

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"slices"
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
	// HeaderUser 是 Agent 自报的邮箱（base64url，不带填充）。Relay 不靠它认人：用户由令牌
	// 确定，这个头只用来发现"令牌填到了别的账号上"。
	HeaderUser = "X-WebSSH-User"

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
	// Users 是用户表，nil 表示一张只在内存里的空表。
	Users *Users
	// SharedTokenOff 为真时不再接受共享令牌（Token），只认用户表里的令牌。
	SharedTokenOff bool
	// StatsPath 是每用户累计流量的文件，空表示只放在内存里。
	StatsPath string
	// AdminToken 是管理接口（AdminHandler）的令牌，空表示管理接口拒绝一切请求。
	AdminToken string
	// AuditPath 是管理操作审计的文件，空表示只放在日志和内存里。AuditMaxBytes 是它
	// 轮换的大小，0 表示 5 MiB。
	AuditPath     string
	AuditMaxBytes int64
	// AdminOpBurst 是管理操作速率限制的突发上限，0 表示 20。见 admin.go 的 allowOp。
	AdminOpBurst int
	// AdminOnRelayPort 为真时中继端口（Handler）的 /admin/ 下也提供管理接口，与管理端口
	// 共用审计和操作限速，另有认证失败的限流，来源地址按 TrustedProxy 取。
	AdminOnRelayPort bool
	// Subtokens 是子令牌表，nil 表示一张只在内存里的空表。
	Subtokens *Subtokens
}

// Server 的状态除了用户表都在内存里。
type Server struct {
	Version string
	// Latest 返回查到的最新版本（没有或没查过返回空）。
	Latest func() string

	cfg Config
	log *slog.Logger
	// token 是当前生效的令牌，可以在运行中更换（SetToken）。
	token   atomic.Pointer[string]
	started time.Time
	users   *Users
	subs    *Subtokens
	// rotateEvery 是连接期间检查子令牌要不要轮换的间隔，0 表示 1 小时（测试里调小）。
	rotateEvery time.Duration

	mu sync.Mutex
	// nodes 的键是 nodeKey(范围, 节点 ID)：不同用户的同 ID 节点互不相干。
	nodes   map[string]*node
	waiting map[string]*pairing
	active  atomic.Int32
	// perSource 是每个来源地址正在占用的配对连接数，由 mu 保护。
	perSource map[string]int
	// vault 是保险库中转的上游，nil 表示不提供。
	vault       *vaultUpstream
	vaultActive atomic.Int32
	// conns 登记每个范围现有的连接，停用、删除用户或重置令牌时靠它全部断开。
	// epoch 在每次这样断开时加一，见 track。两者由 mu 保护。
	// epoch 里的项不删：用户删除后重建同一个邮箱时，删除之前通过认证的请求要靠它认出来。
	// 它只随管理操作增长。
	conns   map[string]map[uint64]context.CancelFunc
	epoch   map[string]uint64
	connSeq uint64
	// subConns 是 conns 里用子令牌建立的那部分，按子令牌编号分组，删除子令牌时靠它断开。由 mu 保护。
	subConns map[string]map[uint64]context.CancelFunc
	// relays 是正在进行的中转，键是它公开的编号，由 mu 保护。见 stats.go。
	relays map[string]*relayRec
	// stats 是每个范围的累计流量。statsFloor 记着用户被删除时他的 epoch：在那之前
	// 建立的中转结束时不再把流量并进累计值，免得删掉的统计又冒出来。由 mu 保护。
	stats      *statsStore
	statsFloor map[string]uint64
	// 管理接口的状态和审计记录，见 admin.go、audit.go。
	admin adminState
	// adminFails 是中继端口上管理请求的认证失败限流，见 adminlimit.go。
	adminFails failLimiter
	audit      *auditLog
	// flushMu 让统计的落盘一次只有一个在做：取快照和改名之间不被另一次落盘插进来。
	flushMu sync.Mutex
	// sessionCloseWait 是请 Agent 断开会话之后等多久，0 表示 5 秒。测试里改短。
	sessionCloseWait time.Duration
}

// principal 是通过认证的请求属于谁。scope 是用户的邮箱，用共享令牌的是空串。
type principal struct {
	scope string
	epoch uint64
	// sub 是子令牌的编号，不是子令牌的请求为空。subNode 是它绑定的节点 ID，subConnect 是它能连接的节点。
	sub        string
	subNode    string
	subConnect []string
	// subViaPrev：这次是凭轮换后的旧令牌通过的（新令牌还没被用过）。
	subViaPrev bool
}

type principalKey struct{}

func principalOf(r *http.Request) principal {
	p, _ := r.Context().Value(principalKey{}).(principal)
	return p
}

func nodeKey(scope, id string) string { return scope + "\x00" + id }

type node struct {
	scope   string
	id      string
	conn    *websocket.Conn
	cancel  context.CancelFunc
	since   time.Time
	version string
	ip      string
}

type pairing struct {
	scope  string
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
	s := &Server{cfg: cfg, log: log, nodes: map[string]*node{}, waiting: map[string]*pairing{}, started: time.Now(),
		users: cfg.Users, subs: cfg.Subtokens, subConns: map[string]map[uint64]context.CancelFunc{}, conns: map[string]map[uint64]context.CancelFunc{}, epoch: map[string]uint64{},
		relays: map[string]*relayRec{}, stats: loadStats(cfg.StatsPath, log), statsFloor: map[string]uint64{},
		audit: openAudit(cfg.AuditPath, cfg.AuditMaxBytes, log)}
	if s.users == nil {
		s.users, _ = LoadUsers("")
	}
	// 统计文件里用户表没有的邮箱（用户已被删除，或文件被动过）不要：它们不属于任何人，
	// 却会一直算在全体的流量里。共享令牌一组（空串）留着。
	s.stats.keep(func(scope string) bool {
		if scope == "" {
			return true
		}
		_, ok := s.users.Get(scope)
		return ok
	})
	if s.users == nil {
		s.users, _ = LoadUsers("")
	}
	if s.subs == nil {
		s.subs, _ = LoadSubtokens("")
	}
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
	// User 是节点所属用户的邮箱，用共享令牌的是空串。
	User string `json:"user"`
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
	// Users 是用户表里的用户数，SharedToken 是共享令牌还接不接受。
	Users       int  `json:"users"`
	SharedToken bool `json:"sharedToken"`
}

// Stats 返回此刻的运行情况。
func (s *Server) Stats() Stats {
	st := Stats{Version: s.Version, Latest: s.latest(), Started: s.started, Nodes: []NodeStat{},
		MaxConnections: s.cfg.MaxConnections, MaxPerSource: s.cfg.MaxPerSource, Sources: map[string]int{},
		Users: s.users.Len(), SharedToken: !s.cfg.SharedTokenOff}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.nodes {
		st.Nodes = append(st.Nodes, NodeStat{ID: n.id, Since: n.since, Version: n.version, IP: n.ip, User: n.scope})
	}
	sort.Slice(st.Nodes, func(i, j int) bool {
		if st.Nodes[i].ID != st.Nodes[j].ID {
			return st.Nodes[i].ID < st.Nodes[j].ID
		}
		return st.Nodes[i].User < st.Nodes[j].User
	})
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
	mux.HandleFunc("POST /v1/subtokens", s.guard(s.handleSubtokenIssue))
	mux.HandleFunc("DELETE /v1/subtokens/{id}", s.guard(s.handleSubtokenDelete))
	if s.cfg.AdminOnRelayPort {
		// 只占 /admin/ 前缀：中继端口上别的路径完全不受影响。
		mux.Handle("/admin/", s.adminHandler(s.relayAdminSource, &s.adminFails))
	}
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
		// 只认写得出来的地址：这个头会出现在日志、状态和管理接口里，不能让对方随便填。
		if ip := net.ParseIP(strings.TrimSpace(r.Header.Get("CF-Connecting-IP"))); ip != nil {
			return ip.String()
		}
	}
	return r.RemoteAddr
}

// cleanVersion 检查节点自报的版本号：它会出现在状态和管理接口里。不像版本号的一律当作没有报。
func cleanVersion(v string) string {
	if len(v) == 0 || len(v) > 32 {
		return ""
	}
	for _, c := range v {
		allowed := c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '.' || c == '-' || c == '+' || c == '_'
		if !allowed {
			return ""
		}
	}
	return v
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

// authenticate 按令牌确定请求属于谁。通不过时已经回了错误，返回 false。
//
// 先查用户表，再比共享令牌。
//
// where 是写进日志的路径。反向代理那组路径是前缀匹配，剩下的部分由对方决定，
// 调用的人给固定的前缀，不把对方给的路径原样记下来。
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request, token, where string) (principal, bool) {
	if email, _, ok := s.users.lookup(token); ok {
		// 第一次查表只为知道是哪个用户。记下他的 epoch 之后再查一次，以这一次为准：
		// 这样凭旧状态通过的请求，到 track 登记时一定能发现用户在这期间被停用、
		// 删除或换过令牌（那些操作都是先改表、再给 epoch 加一）。
		p := principal{scope: email, epoch: s.epochOf(email)}
		again, disabled, ok := s.users.lookup(token)
		if !ok || again != email {
			s.log.Warn("令牌错误", "ip", s.clientIP(r), "path", where)
			writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "令牌不正确")
			return principal{}, false
		}
		if disabled {
			s.log.Warn("停用的用户被拒绝", "user", email, "ip", s.clientIP(r), "path", where)
			writeErr(w, http.StatusForbidden, "USER_DISABLED", "这个 Relay 用户已被停用，请联系 Relay 的管理员")
			return principal{}, false
		}
		if raw := r.Header.Get(HeaderUser); raw != "" && !userHeaderMatches(raw, email) {
			s.log.Warn("请求自报的邮箱和令牌的不一致", "user", email, "ip", s.clientIP(r), "path", where)
			writeErr(w, http.StatusForbidden, "USER_MISMATCH", "这个 Relay 令牌属于另一个邮箱，请换成发给本账号的令牌")
			return principal{}, false
		}
		return p, true
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(s.Token())) == 1 {
		if s.cfg.SharedTokenOff {
			s.log.Warn("共享令牌已停用，请求被拒绝", "ip", s.clientIP(r), "path", where)
			writeErr(w, http.StatusUnauthorized, "SHARED_TOKEN_DISABLED", "这个 Relay 不再接受共享令牌，请向 Relay 的管理员要一个发给本账号的令牌")
			return principal{}, false
		}
		// 共享令牌这一组也有 epoch：管理员断开这一组（kick）之后，要拿到新的值才登记得上。
		return principal{epoch: s.epochOf("")}, true
	}
	if p, ok, handled := s.authenticateSub(w, r, token, where); handled {
		return p, ok
	}
	s.log.Warn("令牌错误", "ip", s.clientIP(r), "path", where)
	writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "令牌不正确")
	return principal{}, false
}

func (s *Server) epochOf(scope string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch[scope]
}

// userHeaderMatches 报告请求头里自报的邮箱是不是 email。解不出也算不一致。
func userHeaderMatches(raw, email string) bool {
	if len(raw) > 512 {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return false
	}
	got, err := NormalizeEmail(string(b))
	return err == nil && got == email
}

// EncodeUser 是 HeaderUser 的值：邮箱的 base64url，不带填充。
func EncodeUser(email string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(email))
}

func checkProto(w http.ResponseWriter, r *http.Request) bool {
	p, err := strconv.Atoi(r.Header.Get(HeaderProto))
	if err != nil || p < MinProto || p > Proto {
		who := "Agent"
		if err == nil && p > Proto {
			who = "Relay"
		}
		writeErr(w, http.StatusUpgradeRequired, "PROTO_UNSUPPORTED", "协议版本不兼容，请先更新 "+who)
		return false
	}
	return true
}

// guard 校验令牌和协议版本，并把请求属于谁放进它的 context。令牌只从请求头读取，不放 URL。
func (s *Server) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			s.log.Warn("令牌错误", "ip", s.clientIP(r), "path", r.URL.Path)
			writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "令牌不正确")
			return
		}
		// 这里的路径都是整条匹配的固定路径。
		p, ok := s.authenticate(w, r, tok, r.URL.Path)
		if !ok || !checkProto(w, r) {
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	}
}

// track 登记一条属于 p 的连接，返回注销它的函数。p 通过认证之后用户被停用、删除或
// 换过令牌的，不登记，返回 false：这条连接不该建立。
func (s *Server) track(p principal, cancel context.CancelFunc) (untrack func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.epoch[p.scope] != p.epoch {
		return nil, false
	}
	s.connSeq++
	id := s.connSeq
	if s.conns[p.scope] == nil {
		s.conns[p.scope] = map[uint64]context.CancelFunc{}
	}
	s.conns[p.scope][id] = cancel
	if p.sub != "" {
		// 子令牌在通过认证之后被删了的，不登记：kickSub 已经跑过，不会再有人断开它。
		if !s.subs.Has(p.sub) {
			delete(s.conns[p.scope], id)
			return nil, false
		}
		if s.subConns[p.sub] == nil {
			s.subConns[p.sub] = map[uint64]context.CancelFunc{}
		}
		s.subConns[p.sub][id] = cancel
	}
	s.stats.seen(p.scope)
	return func() {
		s.mu.Lock()
		if p.sub != "" {
			delete(s.subConns[p.sub], id)
			if len(s.subConns[p.sub]) == 0 {
				delete(s.subConns, p.sub)
			}
		}
		delete(s.conns[p.scope], id)
		if len(s.conns[p.scope]) == 0 {
			delete(s.conns, p.scope)
		}
		// 记下这个范围最近一次"有连接"是现在。用户已被删除的不记，免得统计又冒出来。
		if p.epoch >= s.statsFloor[p.scope] {
			s.stats.seen(p.scope)
		}
		s.mu.Unlock()
	}, true
}

// kick 断开一个范围现有的全部连接。要在改完用户表之后调用：被断开的连接重连时
// 已经过不了认证。取消函数在放开锁之后调用。
func (s *Server) kick(scope string) int { return s.kickAnd(scope, nil) }

// kickAnd 和 kick 一样，另外在 epoch 前进的同一次加锁里执行 also（持有 mu）。
func (s *Server) kickAnd(scope string, also func()) int {
	s.mu.Lock()
	s.epoch[scope]++
	cancels := make([]context.CancelFunc, 0, len(s.conns[scope]))
	for _, c := range s.conns[scope] {
		cancels = append(cancels, c)
	}
	if also != nil {
		also()
	}
	s.mu.Unlock()
	for _, c := range cancels {
		c()
	}
	return len(cancels)
}

// stale 回给认证之后用户状态变了的请求。
func stale(w http.ResponseWriter) {
	writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "令牌刚刚失效，请重试")
}

// UserStat 是用户表里的一项加上它此刻在线的节点数。
type UserStat struct {
	User
	Nodes int `json:"nodes"`
}

// ListUsers 返回全部用户，按邮箱排序。
func (s *Server) ListUsers() []UserStat {
	users := s.users.List()
	out := make([]UserStat, len(users))
	s.mu.Lock()
	defer s.mu.Unlock()
	count := map[string]int{}
	for _, n := range s.nodes {
		count[n.scope]++
	}
	for i, u := range users {
		out[i] = UserStat{User: u, Nodes: count[u.Email]}
	}
	return out
}

// AddUser 创建用户，返回它的令牌。令牌只在这里给出这一次。
func (s *Server) AddUser(email, note string) (User, string, error) {
	u, token, err := s.users.Add(email, note)
	if err != nil {
		return User{}, "", err
	}
	s.log.Info("用户表变更", "action", "add", "user", u.Email)
	return u, token, nil
}

// DisableUser 停用用户并断开他的全部连接。
func (s *Server) DisableUser(email string) error {
	_, err := s.disableUser(email)
	return err
}

// disableUser 是 DisableUser 的完整形式：另外返回断开了多少条连接。
func (s *Server) disableUser(email string) (closed int, err error) {
	if err := s.users.SetDisabled(email, true); err != nil {
		return 0, err
	}
	email, _ = NormalizeEmail(email)
	closed = s.kick(email)
	s.log.Info("用户表变更", "action", "disable", "user", email, "closed", closed)
	return closed, nil
}

// EnableUser 重新启用用户，令牌不变。
func (s *Server) EnableUser(email string) error {
	if err := s.users.SetDisabled(email, false); err != nil {
		return err
	}
	email, _ = NormalizeEmail(email)
	s.log.Info("用户表变更", "action", "enable", "user", email)
	return nil
}

// ResetUser 给用户换一个令牌并断开他的全部连接。
func (s *Server) ResetUser(email string) (string, error) {
	token, err := s.users.Reset(email)
	if err != nil {
		return "", err
	}
	email, _ = NormalizeEmail(email)
	s.log.Info("用户表变更", "action", "reset", "user", email, "closed", s.kick(email))
	return token, nil
}

// RemoveUser 删除用户并断开他的全部连接。
func (s *Server) RemoveUser(email string) error {
	if err := s.users.Remove(email); err != nil {
		return err
	}
	email, _ = NormalizeEmail(email)
	// 子令牌跟着用户一起删。表先改、连接后断：被断开的连接重连时已经过不了认证。
	for _, id := range s.subs.DeleteScope(email) {
		s.kickSub(id)
	}
	// 统计跟着用户一起删。"epoch 前进、立下界线、删统计"在同一次加锁里做：被踢掉的中转
	// 随后结束时不会把流量加回来，这期间重建的同邮箱用户的统计也不会被误删。
	closed := s.kickAnd(email, func() {
		s.statsFloor[email] = s.epoch[email]
		s.stats.remove(email)
	})
	// 马上写盘：不然 Relay 在下一次定时写之前崩溃的话，重建的同邮箱用户会继承旧流量。
	if err := s.FlushStats(); err != nil {
		s.log.Warn("用户已删除，但他的流量统计暂时没能从文件里去掉，下次定时写时再试", "user", email, "err", err)
	}
	s.log.Info("用户表变更", "action", "remove", "user", email, "closed", closed)
	return nil
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	scope := principalOf(r).scope
	s.mu.Lock()
	online := make([]map[string]any, 0, len(s.nodes))
	for _, n := range s.nodes {
		if n.scope == scope {
			online = append(online, map[string]any{"id": n.id, "since": n.since, "version": n.version})
		}
	}
	s.mu.Unlock()
	sort.Slice(online, func(i, j int) bool { return online[i]["id"].(string) < online[j]["id"].(string) })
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
	who := principalOf(r)
	if who.sub != "" && who.subNode != id {
		subForbidden(w, "这个子令牌只能用于它绑定的节点")
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	untrack, ok := s.track(who, cancel)
	if !ok {
		stale(w)
		return
	}
	defer untrack()
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(4096)

	key := nodeKey(who.scope, id)
	n := &node{scope: who.scope, id: id, conn: c, cancel: cancel, since: time.Now(), ip: s.clientIP(r)}
	s.mu.Lock()
	if old := s.nodes[key]; old != nil {
		old.cancel() // 同一个用户的同一节点重复上线，新连接顶替旧连接
	}
	s.nodes[key] = n
	s.mu.Unlock()
	s.log.Info("节点上线", "node", id, "user", who.scope, "ip", s.clientIP(r))
	defer func() {
		s.mu.Lock()
		if s.nodes[key] == n {
			delete(s.nodes, key)
		}
		s.mu.Unlock()
		s.log.Info("节点下线", "node", id, "user", who.scope)
	}()

	hello, _ := json.Marshal(map[string]any{"t": "hello", "proto": Proto, "version": s.Version, "latest": s.latest()})
	if c.Write(ctx, websocket.MessageText, hello) != nil {
		return
	}
	go keepalive(ctx, cancel, c)
	if who.sub != "" {
		if !s.rotateSub(ctx, c, who, true) {
			return
		}
		go s.rotateLoop(ctx, cancel, c, who)
	}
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
			n.version = cleanVersion(m.Version)
			s.mu.Unlock()
		case "reject":
			s.mu.Lock()
			if p := s.waiting[m.Conn]; p != nil && p.nodeID == id && p.scope == who.scope {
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
	who := principalOf(r)
	if who.sub != "" && !slices.Contains(who.subConnect, nodeID) {
		subForbidden(w, "这个子令牌不能连接这个节点")
		return
	}
	// 只在自己的节点里找：别人的节点和不在线的节点答得一样。
	s.mu.Lock()
	n := s.nodes[nodeKey(who.scope, nodeID)]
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
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	untrack, ok := s.track(who, cancel)
	if !ok {
		stale(w)
		return
	}
	defer untrack()
	rec := s.addRelay(relayTunnel, who, nodeID, s.sourceOf(r), cancel)
	defer s.endRelay(rec)

	a, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer a.CloseNow()

	idb := make([]byte, 16)
	rand.Read(idb)
	connID := hex.EncodeToString(idb)
	p := &pairing{scope: who.scope, nodeID: nodeID, ready: make(chan *websocket.Conn, 1), done: make(chan struct{})}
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
	wctx, wc := context.WithTimeout(ctx, 5*time.Second)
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
	case <-ctx.Done():
		return
	}
	if b == nil {
		a.Close(websocket.StatusCode(4408), "NODE_NO_ANSWER")
		return
	}
	s.log.Info("连接已对接", "node", nodeID, "user", who.scope, "ip", s.clientIP(r))
	start := time.Now()
	rec.state.Store(relayActive)
	up, down := s.pipe(ctx, a, b, rec)
	s.log.Info("连接结束", "node", nodeID, "user", who.scope, "seconds", int(time.Since(start).Seconds()), "bytes_to_node", up, "bytes_from_node", down)
}

// handleAccept 由出口节点调用，带上通知里的连接 ID。
func (s *Server) handleAccept(w http.ResponseWriter, r *http.Request) {
	connID := r.URL.Query().Get("conn")
	who := principalOf(r)
	if who.sub != "" && who.subNode != r.Header.Get(HeaderNode) {
		subForbidden(w, "这个子令牌只能用于它绑定的节点")
		return
	}
	// 配对只交给发起它的那个用户的那个节点。别人问到的，配对留着等真正的节点来拨。
	s.mu.Lock()
	p := s.waiting[connID]
	if p != nil && (p.nodeID != r.Header.Get(HeaderNode) || p.scope != who.scope) {
		p = nil
	}
	if p != nil {
		delete(s.waiting, connID)
	}
	s.mu.Unlock()
	if p == nil {
		writeErr(w, http.StatusNotFound, "CONN_GONE", "连接不存在或已超时")
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	untrack, ok := s.track(who, cancel)
	if !ok {
		close(p.ready)
		stale(w)
		return
	}
	defer untrack()
	b, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		close(p.ready)
		return
	}
	p.ready <- b
	// 这条连接由 handleConnect 那边转发，这里等到转发结束再返回。
	select {
	case <-p.done:
	case <-ctx.Done():
	}
	b.CloseNow()
}

// pipe 在两条连接之间原样转发二进制帧，任一端关闭则另一端也关闭。
// 字节数和最近有数据的时间记在 rec 里（a 是发起端：a 到 b 是上行），返回两个方向的字节数。
func (s *Server) pipe(parent context.Context, a, b *websocket.Conn, rec *relayRec) (aToB, bToA int64) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	a.SetReadLimit(1 << 20)
	b.SetReadLimit(1 << 20)
	lastActive := &rec.lastActive
	lastActive.Store(time.Now().UnixNano())
	// 请发起端断开会话时往它那边写文本帧。只在它报过会话之后才会用到，见 relaySessions.beginClose。
	rec.sess.setSender(func(data []byte) error {
		wctx, wc := context.WithTimeout(ctx, 5*time.Second)
		defer wc()
		return a.Write(wctx, websocket.MessageText, data)
	})
	defer rec.sess.end()

	// onText 处理 src 一端发来的文本帧，nil 表示丢弃。文本帧不转发、不计流量、不算"有数据"。
	copyFrames := func(dst, src *websocket.Conn, n *atomic.Int64, onText func([]byte)) {
		defer cancel()
		for {
			typ, data, err := src.Read(ctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageBinary {
				if typ == websocket.MessageText && onText != nil {
					onText(data)
				}
				continue
			}
			lastActive.Store(time.Now().UnixNano())
			wctx, wc := context.WithTimeout(ctx, 30*time.Second)
			err = dst.Write(wctx, websocket.MessageBinary, data)
			wc()
			if err != nil {
				return
			}
			n.Add(int64(len(data)))
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	// 会话上报只认发起端的：出口节点一端发来的文本帧照旧丢弃。
	go func() { defer wg.Done(); copyFrames(b, a, &rec.up, func(data []byte) { rec.report(data, time.Now()) }) }()
	go func() { defer wg.Done(); copyFrames(a, b, &rec.down, nil) }()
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
	return rec.up.Load(), rec.down.Load()
}
