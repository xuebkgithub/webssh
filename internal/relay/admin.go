package relay

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 管理接口：概览、用户、中转的查询，关闭中转、断开和停用用户，以及这些操作的审计。
// 它挂在单独的管理端口上（cmd/relay 负责监听）；Config.AdminOnRelayPort 打开时也挂在
// 中继端口的 /admin/ 下。每个请求都要带管理令牌。
// 这里不签发、不重置、不返回任何令牌，也不删除用户：那些只能在 Relay 那台机器上
// 用 webssh-relay user 做。约定见 docs/接口与协议.md 第 5 节。

const (
	adminBodyLimit    = 64 << 10
	adminPageDefault  = 50
	adminPageMax      = 200
	adminSharedName   = "shared" // 路径和参数里表示"共享令牌"这一组；邮箱必须含 @，不会和它冲突
	adminFailLogEvery = 10 * time.Second
	adminFailLogMax   = 50 // 每 10 秒全部来源加起来最多记这么多条认证失败
	resourcesTTL      = 2 * time.Second
	// 管理操作（关闭、断开、停用、启用）的速率限制：每秒补充这么多次，突发上限见 Config.AdminOpBurst。
	// 审计只留最近的一段，没有限制的话，拿到管理令牌的人几秒钟就能用大量操作把记录挤掉。
	adminOpsPerSecond   = 2.0
	adminOpBurstDefault = 20
	adminInvalidTarget  = "<invalid>" // 审计里记写法不对的目标：不把对方写在路径里的东西原样记下来
)

// adminState 是管理接口自己的状态。
type adminState struct {
	mu sync.Mutex
	// failLogged 记每个来源地址上一次认证失败被记进日志的时间。failWindow、failCount 是
	// 全部来源合计的限量：来源很多时也不让日志被刷满。
	failLogged map[string]time.Time
	failWindow time.Time
	failCount  int
	// 管理操作的令牌桶。
	opTokens float64
	opAt     time.Time
	// 资源占用的缓存：ReadMemStats 会让所有协程短暂停顿，不能每个请求都做。
	resAt time.Time
	res   map[string]any
}

// adminHeaders 是每个管理应答都带的头：内容是 JSON，不让浏览器猜类型，也不缓存。
func adminHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
}

func adminErr(w http.ResponseWriter, status int, code, msg string) {
	adminHeaders(w)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "message": msg})
}

// adminJSON 写出一个 JSON 应答。先编好再写：编不出来时回 500，不留一个空的 200。
func adminJSON(w http.ResponseWriter, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		adminErr(w, http.StatusInternalServerError, "INTERNAL", "应答编不出来")
		return
	}
	adminHeaders(w)
	_, _ = w.Write(append(body, '\n'))
}

// AdminHandler 返回管理端口上的管理接口处理器。没有配置管理令牌时它拒绝一切请求。
// 来源地址只取连接的对端地址：管理端口不该在反向代理后面。
func (s *Server) AdminHandler() http.Handler {
	return s.adminHandler(remoteHost, nil)
}

// adminSourceKey 是请求上下文里管理请求来源地址的键，由 adminHandler 按挂载的位置放进去。
type adminSourceKey struct{}

// adminHandler 是管理接口的处理器。source 取来源地址（审计、认证失败的日志和限流都用它）；
// fails 不为空时按来源和全体做认证失败的限流（只用于中继端口）。
func (s *Server) adminHandler(source func(*http.Request) string, fails *failLimiter) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/v1/overview", s.adminOverview)
	mux.HandleFunc("GET /admin/v1/users", s.adminUsers)
	mux.HandleFunc("GET /admin/v1/users/{email}", s.adminUser)
	mux.HandleFunc("GET /admin/v1/relays", s.adminRelays)
	mux.HandleFunc("GET /admin/v1/audit", s.adminAudit)
	mux.HandleFunc("GET /admin/v1/sessions", s.adminSessions)
	mux.HandleFunc("POST /admin/v1/sessions/{id}/close", s.limitOps(s.adminCloseSession))
	mux.HandleFunc("POST /admin/v1/relays/{id}/close", s.limitOps(s.adminCloseRelay))
	mux.HandleFunc("POST /admin/v1/users/{email}/kick", s.limitOps(s.adminKick))
	mux.HandleFunc("POST /admin/v1/users/{email}/disable", s.limitOps(s.adminDisable))
	mux.HandleFunc("POST /admin/v1/users/{email}/enable", s.limitOps(s.adminEnable))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		adminErr(w, http.StatusNotFound, "NOT_FOUND", "没有这个管理接口")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		src := source(r)
		r = r.WithContext(context.WithValue(r.Context(), adminSourceKey{}, src))
		// 被限流时不比较令牌、不执行、不记审计：正确的令牌也一样挡住，不让对方一边试一边看。
		var ticket failTicket
		if fails != nil {
			var why string
			if ticket, why = fails.admit(src, adminNow()); why != "" {
				adminErr(w, http.StatusTooManyRequests, "RATE_LIMITED", "认证失败太多，请稍后再试")
				return
			}
		}
		// 认证在路由之前：没有通过的请求一律 401，不透露路径是否存在。
		if !s.adminAuthorized(r) {
			s.adminAuthFailed(r)
			if fails != nil && fails.failed(ticket) {
				s.log.Warn("中继端口上的管理接口认证失败太多，全体限流到这一分钟结束；管理端口和中继不受影响")
			}
			adminErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "管理令牌不正确")
			return
		}
		if fails != nil {
			fails.release(ticket)
		}
		// 管理接口都不需要请求体。太大的直接拒绝，其余的读掉丢弃。
		if r.ContentLength > adminBodyLimit {
			adminErr(w, http.StatusRequestEntityTooLarge, "TOO_LARGE", "请求体太大")
			return
		}
		if r.Body != nil {
			if n, _ := io.Copy(io.Discard, io.LimitReader(r.Body, adminBodyLimit+1)); n > adminBodyLimit {
				adminErr(w, http.StatusRequestEntityTooLarge, "TOO_LARGE", "请求体太大")
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// adminAuthorized 报告请求带的是不是管理令牌。令牌只从请求头读；共享令牌和用户令牌都不算。
func (s *Server) adminAuthorized(r *http.Request) bool {
	want := s.cfg.AdminToken
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if want == "" || !ok || got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// adminSource 是管理请求的来源地址，由 adminHandler 按挂载的位置取好放在上下文里。
func adminSource(r *http.Request) string {
	if src, ok := r.Context().Value(adminSourceKey{}).(string); ok {
		return src
	}
	return remoteHost(r)
}

// remoteHost 是连接的对端地址，不带端口。管理端口上只用它，不看转发头。
func remoteHost(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// relayAdminSource 是中继端口上管理请求的来源地址：和中继端口的其他请求一样，
// trusted_proxy 打开时取 CF-Connecting-IP（写不出合法地址时取对端地址），不带端口。
func (s *Server) relayAdminSource(r *http.Request) string {
	ip := s.clientIP(r)
	if host, _, err := net.SplitHostPort(ip); err == nil {
		return host
	}
	return ip
}

// adminAuthFailed 把失败的认证记进日志，同一个来源每 10 秒最多一条。不记对方给的令牌和路径。
func (s *Server) adminAuthFailed(r *http.Request) {
	src, now := adminSource(r), time.Now()
	a := &s.admin
	a.mu.Lock()
	if a.failLogged == nil {
		a.failLogged = map[string]time.Time{}
	}
	last, seen := a.failLogged[src]
	quiet := seen && now.Sub(last) < adminFailLogEvery
	if !quiet {
		// 来源很多时这张表不能一直长：到了上限整张清掉。清掉之后同一个来源可能提前
		// 再记一条，总量由下面的合计限量管着。
		if len(a.failLogged) >= 1024 {
			a.failLogged = map[string]time.Time{}
		}
		a.failLogged[src] = now
		if now.Sub(a.failWindow) >= adminFailLogEvery {
			a.failWindow, a.failCount = now, 0
		}
		if a.failCount++; a.failCount > adminFailLogMax {
			quiet = true
		}
	}
	a.mu.Unlock()
	if !quiet {
		s.log.Warn("管理接口认证失败", "ip", src)
	}
}

// allowOp 从管理操作的令牌桶里取一个。取不到表示操作太频繁。
func (s *Server) allowOp() bool {
	burst := float64(s.cfg.AdminOpBurst)
	if burst <= 0 {
		burst = adminOpBurstDefault
	}
	a, now := &s.admin, time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.opAt.IsZero() {
		a.opTokens = burst
	} else {
		a.opTokens = min(burst, a.opTokens+now.Sub(a.opAt).Seconds()*adminOpsPerSecond)
	}
	a.opAt = now
	if a.opTokens < 1 {
		return false
	}
	a.opTokens--
	return true
}

// limitOps 给一个管理操作加上速率限制。被限制的不执行，也不记审计。
func (s *Server) limitOps(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.allowOp() {
			w.Header().Set("Retry-After", "1")
			adminErr(w, http.StatusTooManyRequests, "RATE_LIMITED", "管理操作太频繁，请稍后再试")
			return
		}
		next(w, r)
	}
}

// page 读 offset 和 limit。limit 超过上限按上限算；不是整数、为负，或 limit 为 0 的是错。
func page(r *http.Request) (offset, limit int, ok bool) {
	q := r.URL.Query()
	limit = adminPageDefault
	if v := q.Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return 0, 0, false
		}
		offset = n
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		limit = n
	}
	return offset, min(limit, adminPageMax), true
}

func slice[T any](all []T, offset, limit int) []T {
	if offset >= len(all) {
		return []T{}
	}
	return all[offset:min(len(all), offset+limit)]
}

func badParams(w http.ResponseWriter) {
	adminErr(w, http.StatusBadRequest, "BAD_REQUEST", "参数无效")
}

// resources 返回进程的资源占用，缓存 2 秒。
func (s *Server) resources() map[string]any {
	a := &s.admin
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.res != nil && time.Since(a.resAt) < resourcesTTL {
		return a.res
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	res := map[string]any{"goroutines": runtime.NumGoroutine(), "heapBytes": ms.HeapAlloc, "sysBytes": ms.Sys}
	if cpu, ok := cpuSeconds(); ok {
		res["cpuSeconds"] = cpu
	}
	a.res, a.resAt = res, time.Now()
	return res
}

// adminUserView 是用户列表里的一项。Shared 为真的是"共享令牌"这一组。
type adminUserView struct {
	Email    string `json:"email"`
	Shared   bool   `json:"shared,omitempty"`
	Disabled bool   `json:"disabled"`
	// 三个时间没有值时是 null："共享令牌"这一组没有创建时间，从没有过连接的没有出现的时间。
	Created   *time.Time `json:"created"`
	Note      string     `json:"note"`
	Online    bool       `json:"online"`
	Nodes     int        `json:"nodes"`
	Relays    int        `json:"relays"`
	BytesUp   int64      `json:"bytesUp"`
	BytesDown int64      `json:"bytesDown"`
	FirstSeen *time.Time `json:"firstSeen"`
	LastSeen  *time.Time `json:"lastSeen"`
}

// adminNodeView 是用户详情里的一个在线节点。
type adminNodeView struct {
	ID      string    `json:"id"`
	Since   time.Time `json:"since"`
	Version string    `json:"version"`
	IP      string    `json:"ip"`
}

func timeOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// adminSnapshot 是做各个视图要用的一份快照。只在取它的时候持锁。
type adminSnapshot struct {
	nodes   []NodeStat
	relays  []RelayStat
	traffic map[string]Traffic
}

func (s *Server) adminSnapshot() adminSnapshot {
	return adminSnapshot{nodes: s.Stats().Nodes, relays: s.Relays(), traffic: s.trafficAll()}
}

// userViews 返回全部用户的视图（按邮箱排序），以及"共享令牌"这一组的视图。
func (s *Server) userViews(snap adminSnapshot) (users []adminUserView, shared adminUserView) {
	nodes, relays := map[string]int{}, map[string]int{}
	for _, n := range snap.nodes {
		nodes[n.User]++
	}
	for _, r := range snap.relays {
		relays[r.User]++
	}
	fill := func(v *adminUserView, scope string) {
		t := snap.traffic[scope]
		v.Nodes, v.Relays = nodes[scope], relays[scope]
		v.Online = v.Nodes > 0 || v.Relays > 0
		v.BytesUp, v.BytesDown, v.FirstSeen, v.LastSeen = t.BytesUp, t.BytesDown, timeOrNil(t.FirstSeen), timeOrNil(t.LastSeen)
	}
	for _, u := range s.users.List() {
		v := adminUserView{Email: u.Email, Disabled: u.Disabled, Created: timeOrNil(u.Created), Note: u.Note}
		fill(&v, u.Email)
		users = append(users, v)
	}
	shared = adminUserView{Shared: true}
	fill(&shared, "")
	return users, shared
}

func (s *Server) adminOverview(w http.ResponseWriter, r *http.Request) {
	snap := s.adminSnapshot()
	users, _ := s.userViews(snap)
	var online, disabled int
	for _, u := range users {
		if u.Online {
			online++
		}
		if u.Disabled {
			disabled++
		}
	}
	// relays 只数隧道（配对连接）；保险库中转单独在 vault 里，用的是它自己的名额计数，
	// 反向代理方式下在途的请求也算。
	var active, pairing int
	for _, rl := range snap.relays {
		switch {
		case rl.Kind == relayVault:
		case rl.State == "active":
			active++
		default:
			pairing++
		}
	}
	// 会话数是各条中转自报的 total 之和。reporting 和 silent 只数已经对接的隧道：
	// 还在配对的没有机会报，保险库中转里没有会话。
	var sessions, reporting, silent int
	for _, rl := range snap.relays {
		switch {
		case rl.Sessions != nil:
			sessions += *rl.Sessions
			reporting++
		case rl.Kind == relayTunnel && rl.State == "active":
			silent++
		}
	}
	var up, down int64
	for _, t := range snap.traffic {
		up += t.BytesUp
		down += t.BytesDown
	}
	adminJSON(w, map[string]any{
		"version": s.Version, "latest": s.latest(), "started": s.started, "uptimeSeconds": int64(time.Since(s.started).Seconds()),
		"users":       map[string]any{"total": len(users), "online": online, "disabled": disabled},
		"nodesOnline": len(snap.nodes),
		"relays":      map[string]any{"active": active, "pairing": pairing, "max": s.cfg.MaxConnections},
		"sessions":    map[string]any{"active": sessions, "reporting": reporting, "silent": silent},
		"vault":       map[string]any{"mode": s.VaultMode(), "active": int(s.vaultActive.Load()), "max": s.cfg.VaultMaxConnections},
		"traffic":     map[string]any{"bytesUp": up, "bytesDown": down},
		"sharedToken": !s.cfg.SharedTokenOff,
		"resources":   s.resources(),
	})
}

func (s *Server) adminUsers(w http.ResponseWriter, r *http.Request) {
	offset, limit, ok := page(r)
	state := r.URL.Query().Get("state")
	if !ok || (state != "" && state != "online" && state != "offline" && state != "disabled") {
		badParams(w)
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	users, shared := s.userViews(s.adminSnapshot())
	out := make([]adminUserView, 0, len(users)+1)
	for _, u := range users {
		if q != "" && !strings.Contains(u.Email, q) && !strings.Contains(strings.ToLower(u.Note), q) {
			continue
		}
		switch state {
		case "online":
			if !u.Online {
				continue
			}
		case "offline": // 没有连接、也没有被停用
			if u.Online || u.Disabled {
				continue
			}
		case "disabled":
			if !u.Disabled {
				continue
			}
		}
		out = append(out, u)
	}
	// "共享令牌"这一组排最后：共享令牌还接受，或者这一组有过流量时才列出。它不是用户，
	// 只在不按状态筛选或筛选在线时出现。
	if (!s.cfg.SharedTokenOff || shared.BytesUp+shared.BytesDown > 0) &&
		(state == "" || (state == "online" && shared.Online)) &&
		(q == "" || strings.HasPrefix(adminSharedName, q) || strings.HasPrefix("共享令牌", q)) {
		out = append(out, shared)
	}
	adminJSON(w, map[string]any{"items": slice(out, offset, limit), "total": len(out)})
}

// adminScope 把路径或参数里的"邮箱或 shared"换成范围。exists 报告这个用户在不在。
func (s *Server) adminScope(raw string) (scope string, shared, exists bool) {
	if raw == adminSharedName {
		return "", true, true
	}
	email, err := NormalizeEmail(raw)
	if err != nil {
		return "", false, false
	}
	_, ok := s.users.Get(email)
	return email, false, ok
}

func (s *Server) adminUser(w http.ResponseWriter, r *http.Request) {
	scope, isShared, exists := s.adminScope(r.PathValue("email"))
	if !exists {
		adminErr(w, http.StatusNotFound, "NOT_FOUND", "没有这个用户")
		return
	}
	snap := s.adminSnapshot()
	users, shared := s.userViews(snap)
	view := shared
	if !isShared {
		for _, u := range users {
			if u.Email == scope {
				view = u
			}
		}
	}
	nodes, relays := []adminNodeView{}, []RelayStat{}
	for _, n := range snap.nodes {
		if n.User == scope {
			nodes = append(nodes, adminNodeView{ID: n.ID, Since: n.Since, Version: n.Version, IP: n.IP})
		}
	}
	for _, rl := range snap.relays {
		if rl.User == scope {
			relays = append(relays, rl)
		}
	}
	adminJSON(w, struct {
		adminUserView
		NodeList  []adminNodeView `json:"nodeList"`
		RelayList []RelayStat     `json:"relayList"`
	}{view, nodes, relays})
}

func (s *Server) adminRelays(w http.ResponseWriter, r *http.Request) {
	offset, limit, ok := page(r)
	qv := r.URL.Query()
	kind, state := qv.Get("kind"), qv.Get("state")
	if !ok || (kind != "" && kind != relayTunnel && kind != relayVault) || (state != "" && state != "pairing" && state != "active") {
		badParams(w)
		return
	}
	user, byUser := "", qv.Get("user") != ""
	if byUser {
		scope, _, _ := s.adminScope(qv.Get("user"))
		if qv.Get("user") != adminSharedName && scope == "" {
			badParams(w) // 写法不对的邮箱
			return
		}
		user = scope
	}
	node := qv.Get("node")
	q := strings.ToLower(strings.TrimSpace(qv.Get("q")))
	out := []RelayStat{}
	for _, rl := range s.Relays() {
		if (byUser && rl.User != user) || (node != "" && rl.Node != node) || (kind != "" && rl.Kind != kind) || (state != "" && rl.State != state) {
			continue
		}
		if q != "" && !strings.Contains(rl.User, q) && !strings.Contains(strings.ToLower(rl.Node), q) && !strings.Contains(strings.ToLower(rl.Source), q) {
			continue
		}
		out = append(out, rl)
	}
	adminJSON(w, map[string]any{"items": slice(out, offset, limit), "total": len(out)})
}

// adminSessions 列出各条中转报上来的会话。内容是 Agent 自报的。
func (s *Server) adminSessions(w http.ResponseWriter, r *http.Request) {
	offset, limit, ok := page(r)
	qv := r.URL.Query()
	kind := qv.Get("kind")
	if !ok || (kind != "" && kind != sessionKindOther && !sessionKinds[kind]) {
		badParams(w)
		return
	}
	user, byUser := "", qv.Get("user") != ""
	if byUser {
		scope, _, _ := s.adminScope(qv.Get("user"))
		if qv.Get("user") != adminSharedName && scope == "" {
			badParams(w) // 写法不对的邮箱
			return
		}
		user = scope
	}
	node := qv.Get("node")
	q := strings.ToLower(strings.TrimSpace(qv.Get("q")))
	has := func(v string) bool { return strings.Contains(strings.ToLower(v), q) }
	out := []SessionStat{}
	for _, ss := range s.Sessions() {
		if (byUser && ss.User != user) || (node != "" && ss.Node != node) || (kind != "" && ss.Kind != kind) {
			continue
		}
		if q != "" && !has(ss.User) && !has(ss.Node) && !has(ss.Target) && !has(ss.Name) {
			continue
		}
		out = append(out, ss)
	}
	adminJSON(w, map[string]any{"items": slice(out, offset, limit), "total": len(out)})
}

// adminCloseSession 断开一个会话，等到有结果才应答（最长是 sessionCloseWait）。
func (s *Server) adminCloseSession(w http.ResponseWriter, r *http.Request) {
	const gone = "没有这个会话，可能已经结束了"
	id := r.PathValue("id")
	relayID, _, ok := parseSessionID(id)
	if !ok {
		s.finish(w, r, "session.close", adminInvalidTarget, "not_found", http.StatusNotFound, "NOT_FOUND", gone, nil)
		return
	}
	found, relayClosed, mine := s.closeSession(id)
	if !found {
		s.finish(w, r, "session.close", id, "not_found", http.StatusNotFound, "NOT_FOUND", gone, nil)
		return
	}
	if relayClosed && mine {
		// Agent 没有照做，整条中转被关了：这是另一件事，单独记一条。几个请求同时断开同一个
		// 会话时只由真正关掉它的那一个记。
		s.audit.record(auditEntry{Action: "relay.close", Target: relayID, Result: "ok", Source: adminSource(r), ClaimedBy: claimedBy(r)})
	}
	s.finish(w, r, "session.close", id, "ok", http.StatusOK, "", "", map[string]any{"closed": true, "relayClosed": relayClosed})
}

func (s *Server) adminAudit(w http.ResponseWriter, r *http.Request) {
	offset, limit, ok := page(r)
	if !ok {
		badParams(w)
		return
	}
	all := s.audit.list()
	adminJSON(w, map[string]any{"items": slice(all, offset, limit), "total": len(all)})
}

// claimedBy 读请求自报的邮箱，不合规的当作没有。
func claimedBy(r *http.Request) string {
	raw := r.Header.Get(HeaderUser)
	if raw == "" || len(raw) > 512 {
		return ""
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return ""
	}
	email, err := NormalizeEmail(string(b))
	if err != nil {
		return ""
	}
	return email
}

// finish 记审计并回应一次管理操作。status 是 200 时 body 是应答的内容，否则回错误。
func (s *Server) finish(w http.ResponseWriter, r *http.Request, action, target, result string, status int, code, msg string, body map[string]any) {
	saved := s.audit.record(auditEntry{Action: action, Target: target, Result: result, Source: adminSource(r), ClaimedBy: claimedBy(r)})
	if status != http.StatusOK {
		adminErr(w, status, code, msg)
		return
	}
	body["auditSaved"] = saved
	adminJSON(w, body)
}

func (s *Server) adminCloseRelay(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validRelayID(id) {
		s.finish(w, r, "relay.close", adminInvalidTarget, "not_found", http.StatusNotFound, "NOT_FOUND", "没有这条中转，可能已经结束了", nil)
		return
	}
	if !s.CloseRelay(id) {
		s.finish(w, r, "relay.close", id, "not_found", http.StatusNotFound, "NOT_FOUND", "没有这条中转，可能已经结束了", nil)
		return
	}
	s.finish(w, r, "relay.close", id, "ok", http.StatusOK, "", "", map[string]any{"closed": true})
}

// validRelayID 报告 id 是不是中转编号的样子：16 个小写十六进制字符。
func validRelayID(id string) bool {
	if len(id) != 16 {
		return false
	}
	for _, c := range id {
		isHex := c >= '0' && c <= '9' || c >= 'a' && c <= 'f'
		if !isHex {
			return false
		}
	}
	return true
}

// adminTarget 解析操作的对象。写法不对的邮箱在审计里只记一个固定的标记。
func (s *Server) adminTarget(r *http.Request) (scope, target string, shared, exists bool) {
	raw := r.PathValue("email")
	scope, shared, exists = s.adminScope(raw)
	switch {
	case shared:
		target = adminSharedName
	case scope != "":
		target = scope
	default:
		target = adminInvalidTarget
	}
	return scope, target, shared, exists
}

func (s *Server) adminKick(w http.ResponseWriter, r *http.Request) {
	scope, target, _, exists := s.adminTarget(r)
	if !exists {
		s.finish(w, r, "user.kick", target, "not_found", http.StatusNotFound, "NOT_FOUND", "没有这个用户", nil)
		return
	}
	closed := s.kick(scope)
	s.finish(w, r, "user.kick", target, "ok", http.StatusOK, "", "", map[string]any{"closed": closed})
}

func (s *Server) adminDisable(w http.ResponseWriter, r *http.Request) {
	s.adminSetDisabled(w, r, "user.disable", true)
}

func (s *Server) adminEnable(w http.ResponseWriter, r *http.Request) {
	s.adminSetDisabled(w, r, "user.enable", false)
}

func (s *Server) adminSetDisabled(w http.ResponseWriter, r *http.Request, action string, disable bool) {
	scope, target, shared, exists := s.adminTarget(r)
	switch {
	case shared:
		s.finish(w, r, action, target, "bad_request", http.StatusBadRequest, "BAD_REQUEST",
			"“共享令牌”这一组不是用户，不能停用或启用；不想再接受共享令牌的，在 relay.toml 里写 shared_token = false", nil)
		return
	case !exists:
		s.finish(w, r, action, target, "not_found", http.StatusNotFound, "NOT_FOUND", "没有这个用户", nil)
		return
	}
	if !disable {
		if err := s.EnableUser(scope); err != nil {
			s.log.Error("管理接口启用用户失败", "user", scope, "err", err)
			s.finish(w, r, action, target, "failed", http.StatusInternalServerError, "INTERNAL", "Relay 写不了用户表，状态没有改，原因见 Relay 的日志", nil)
			return
		}
		s.finish(w, r, action, target, "ok", http.StatusOK, "", "", map[string]any{"ok": true})
		return
	}
	closed, err := s.disableUser(scope)
	if err != nil {
		s.log.Error("管理接口停用用户失败", "user", scope, "err", err)
		s.finish(w, r, action, target, "failed", http.StatusInternalServerError, "INTERNAL", "Relay 写不了用户表，状态没有改，原因见 Relay 的日志", nil)
		return
	}
	s.finish(w, r, action, target, "ok", http.StatusOK, "", "", map[string]any{"ok": true, "closed": closed, "sharedToken": !s.cfg.SharedTokenOff})
}
