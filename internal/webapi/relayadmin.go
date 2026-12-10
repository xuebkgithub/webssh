package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/tsnode"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// Relay 管理：把浏览器的请求转交给 Relay 的管理端口（internal/relay/admin.go）。
//
// 管理端口只监听 Relay 那台机器的回环地址或内部网络。到它的连接经现有的 Agent 间隧道，
// 由 Relay 旁边的那台出口节点去拨；那台节点就是本机时直接拨。这里不开任何监听端口。
// 只转交下面登记的九个接口，不是通用的转发：浏览器不能让 Agent 向管理端口发别的请求。
// 管理令牌在保险库的配置条目里，不回给浏览器。约定见 docs/接口与协议.md 第 3 节。

const (
	relayAdminTimeout   = 15 * time.Second
	relayAdminBodyLimit = 1 << 20
	relayAdminMinToken  = 16
)

// relayAdminStore 是管理连接的设置放在哪里。正式的实现读写保险库的配置条目。
type relayAdminStore interface {
	// Load 返回设置和本账号登记过的节点。保险库锁着时返回 vault.ErrLocked。
	Load() (node.RelayAdmin, []node.Entry, error)
	Save(ctx context.Context, cfg node.RelayAdmin) error
}

type relayAdmin struct {
	store relayAdminStore
	// dial 让节点 nodeID 去拨 addr；nodeID 是本机时直接拨。
	dial func(ctx context.Context, nodeID, addr string) (net.Conn, error)
	// user 返回本机配置的邮箱，随请求报给 Relay，进它审计记录里"自报"的那一栏。
	user    func() string
	log     *slog.Logger // 连接日志
	timeout time.Duration
}

// dialRelayAdmin 是到管理端口的拨号：设置里的节点就是本机时直接拨，否则经隧道让它去拨。
func dialRelayAdmin(ctx context.Context, self, nodeID, addr string,
	viaTunnel func(ctx context.Context, nodeID, addr string) (net.Conn, error),
	direct func(ctx context.Context, addr string, timeout time.Duration) (net.Conn, error)) (net.Conn, error) {
	if self != "" && nodeID == self {
		return direct(ctx, addr, 5*time.Second)
	}
	// 管理窗口自己的请求也是隧道里的一条通道，照样报给 Relay。
	return viaTunnel(tunnel.WithLabel(ctx, tunnel.Label{Kind: "tcp", Target: addr, Name: "Relay 管理"}), nodeID, addr)
}

// vaultRelayAdminStore 把设置放在保险库的配置条目里。
type vaultRelayAdminStore struct{ s *Server }

func (st vaultRelayAdminStore) Load() (node.RelayAdmin, []node.Entry, error) {
	if _, err := st.s.unlockedVault(); err != nil {
		return node.RelayAdmin{}, nil, err
	}
	acc, err := st.s.account()
	if err != nil {
		return node.RelayAdmin{}, nil, err
	}
	var cfg node.RelayAdmin
	if acc.RelayAdmin != nil {
		cfg = *acc.RelayAdmin
	}
	return cfg, acc.Nodes, nil
}

func (st vaultRelayAdminStore) Save(ctx context.Context, cfg node.RelayAdmin) error {
	v, err := st.s.unlockedVault()
	if err != nil {
		return err
	}
	acc, err := node.LoadAccount(v)
	if err != nil {
		return err
	}
	acc.RelayAdmin = &cfg
	if cfg == (node.RelayAdmin{}) {
		// 从没设置过就"退出登录"：不往配置条目里写一个空的。
		acc.RelayAdmin = nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return acc.Save(ctx, v)
}

func relayAdminErr(status int, code, msg string) *apiError {
	return &apiError{Status: status, Code: code, Message: msg}
}

func relayAdminUnreachable(why string) *apiError {
	return relayAdminErr(http.StatusBadGateway, "RELAY_ADMIN_UNREACHABLE", "连不上 Relay 的管理端口："+clipText(why))
}

// 操作发出去之后没等到应答：最常见的是这次操作断开了管理连接自己用的那条隧道
// （关掉它那条中转，或者断开、停用它用的那个用户）。Relay 多半已经执行了，不能说成"连不上"。
func relayAdminUnknown(why string) *apiError {
	return relayAdminErr(http.StatusBadGateway, "RELAY_ADMIN_RESULT_UNKNOWN",
		"请求发出去之后没有等到应答（"+clipText(why)+"）。操作可能已经执行，请以刷新后的列表为准")
}

// errClientGone 是浏览器中途断开。没有人收这个应答，只为了让日志记对：结果不知道。
var errClientGone = &apiError{Status: 499, Code: "client_gone", Message: "请求被取消，结果未知"}

// relayAdminCodes 是 Relay 管理端口自己会给的错误码。别的一律不带回：设置里的地址上要是别的服务，
// 它给一个 VAULT_LOCKED、UNAUTHORIZED 之类的码，界面会当成 Agent 自己说的。
var relayAdminCodes = map[string]bool{"BAD_REQUEST": true, "NOT_FOUND": true, "RATE_LIMITED": true, "INTERNAL": true}

// passThrough 报告一个拨号错误是不是该原样交给 toAPIError：保险库锁着、节点不在线这些
// 它已经有说法。其余的（那台节点连不上目标、本机直接拨不通、超时）都是"管理端口不通"。
func passThrough(err error) bool {
	for _, known := range []error{vault.ErrLocked, tunnel.ErrNodeOffline, tunnel.ErrTunnelLost, tunnel.ErrTunnelAuth,
		tunnel.ErrProtoMismatch, tunnel.ErrRelayUnavailable, tunnel.ErrNotConfigured, tsnode.ErrNotJoined} {
		if errors.Is(err, known) {
			return true
		}
	}
	return false
}

// call 向管理端口发一个请求。成功时返回它应答的 JSON；失败时返回的错误已经是要给浏览器的说法
// （或者是 toAPIError 认得的隧道错误）。
func (a *relayAdmin) call(ctx context.Context, cfg node.RelayAdmin, method, path, rawPath, rawQuery string) (json.RawMessage, error) {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	conn, err := a.dial(ctx, cfg.Node, cfg.Addr)
	if err != nil {
		if parent.Err() != nil {
			return nil, errClientGone
		}
		if passThrough(err) {
			return nil, err
		}
		var te *tunnel.TargetError
		if errors.As(err, &te) {
			return nil, relayAdminUnreachable("那台节点连不上 " + cfg.Addr + "（" + te.Reason + "）")
		}
		if ctx.Err() != nil {
			return nil, relayAdminUnreachable(a.timeoutText())
		}
		return nil, relayAdminUnreachable(err.Error())
	}
	defer func() { _ = conn.Close() }()
	// lost 是连上之后没拿到完整应答时的说法。
	lost := func(err error) error {
		if parent.Err() != nil {
			return errClientGone
		}
		why := err.Error()
		var ue *url.Error
		if errors.As(err, &ue) {
			why = ue.Err.Error() // 不带请求的地址：那是个内部用的假主机名
		}
		if ctx.Err() != nil {
			why = a.timeoutText()
		}
		if method != http.MethodGet {
			return relayAdminUnknown(why)
		}
		return relayAdminUnreachable(why)
	}

	// 一次性的传输：每个请求一条连接（隧道本身是复用的），用完就关。
	used := false
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			if used {
				return nil, errors.New("管理请求不该再开第二条连接")
			}
			used = true
			return conn, nil
		},
	}
	defer tr.CloseIdleConnections()
	hc := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, method, "http://relay-admin/", nil)
	if err != nil {
		return nil, badRequest("请求的路径无效")
	}
	// 直接给出各个部分，不拼成字符串再解析：路径和查询参数里有什么都不会串到别的部分去。
	req.URL = &url.URL{Scheme: "http", Host: "relay-admin", Path: path, RawPath: rawPath, RawQuery: rawQuery}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Accept", "application/json")
	if email := a.user(); email != "" {
		req.Header.Set(relay.HeaderUser, relay.EncodeUser(email))
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, lost(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, relayAdminBodyLimit+1))
	if err != nil {
		return nil, lost(err)
	}
	if len(body) > relayAdminBodyLimit {
		return nil, relayAdminUnreachable("应答太大，这个地址上可能不是 Relay 的管理端口")
	}
	notAdmin := relayAdminUnreachable("这个地址有应答（HTTP " + strconv.Itoa(resp.StatusCode) + "），但不像是 Relay 的管理端口")
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// 管理端口成功的应答都是 JSON 对象。
		if t := bytes.TrimSpace(body); len(t) == 0 || t[0] != '{' || !json.Valid(body) {
			return nil, notAdmin
		}
		return json.RawMessage(body), nil
	}
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) != nil || e.Code == "" {
		return nil, notAdmin
	}
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusTooManyRequests, http.StatusInternalServerError:
		if !relayAdminCodes[e.Code] {
			return nil, notAdmin
		}
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		// 不能原样带回 401：浏览器把 Agent 的 401 当作自己的登录失效。
		return nil, relayAdminErr(http.StatusBadGateway, "RELAY_ADMIN_UNAUTHORIZED", "管理令牌不对，或者 Relay 上的管理令牌已经换过了")
	case http.StatusBadRequest, http.StatusNotFound, http.StatusTooManyRequests, http.StatusInternalServerError:
		return nil, relayAdminErr(resp.StatusCode, clipText(e.Code), clipText(e.Message))
	}
	return nil, notAdmin
}

func (a *relayAdmin) timeoutText() string {
	return "管理端口在 " + strconv.Itoa(int(a.timeout.Seconds())) + " 秒内没有应答"
}

// settings 读设置，没有设置全的返回 RELAY_ADMIN_NOT_CONFIGURED。
func (a *relayAdmin) settings() (node.RelayAdmin, error) {
	cfg, _, err := a.store.Load()
	if err != nil {
		return cfg, err
	}
	if cfg.Node == "" || cfg.Addr == "" || cfg.Token == "" {
		return cfg, relayAdminErr(http.StatusConflict, "RELAY_ADMIN_NOT_CONFIGURED", "还没有设置到 Relay 管理端口的连接")
	}
	return cfg, nil
}

// errCode 是记进日志的结果：成功是 ok，失败是错误码。
func errCode(err error) string {
	if err == nil {
		return "ok"
	}
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return "failed"
}

// register 登记管理连接设置的三个接口和转交的九个接口。全部要求已登录。
func (a *relayAdmin) register(api func(pattern string, auth bool, h func(http.ResponseWriter, *http.Request) error)) {
	api("GET /relay-admin/config", true, a.handleGetConfig)
	api("PUT /relay-admin/config", true, a.handlePutConfig)
	api("DELETE /relay-admin/config/token", true, a.handleLogout)

	// 查询：原样带上查询参数，不记日志。
	query := func(upstream func(r *http.Request) (path, raw string, err error)) func(http.ResponseWriter, *http.Request) error {
		return func(w http.ResponseWriter, r *http.Request) error {
			cfg, err := a.settings()
			if err != nil {
				return err
			}
			if len(r.URL.RawQuery) > 2048 {
				return badRequest("查询参数太长")
			}
			path, raw, err := upstream(r)
			if err != nil {
				return err
			}
			body, err := a.call(r.Context(), cfg, http.MethodGet, path, raw, r.URL.RawQuery)
			if err != nil {
				return err
			}
			writeJSON(w, http.StatusOK, body)
			return nil
		}
	}
	// 操作：不带查询参数。成功的、失败的、没到 Relay 就被这里拒绝的，都记进连接日志。
	op := func(action string, upstream func(r *http.Request) (target, path, raw string, err error)) func(http.ResponseWriter, *http.Request) error {
		return func(w http.ResponseWriter, r *http.Request) error {
			var cfg node.RelayAdmin
			var body json.RawMessage
			target, path, raw, err := upstream(r)
			if err == nil {
				cfg, err = a.settings()
			}
			if err == nil {
				body, err = a.call(r.Context(), cfg, http.MethodPost, path, raw, "")
			}
			lvl := slog.LevelInfo
			if err != nil {
				lvl = slog.LevelWarn
			}
			attrs := []any{"action", action, "target", target, "result", errCode(err), "via", cfg.Node, "from", r.RemoteAddr}
			if action == "session.close" && err == nil {
				// 对方的 Agent 没有照做时 Relay 会关掉整条中转：这比"断开了一个会话"重得多，写明。
				var res struct {
					RelayClosed bool `json:"relayClosed"`
				}
				_ = json.Unmarshal(body, &res)
				attrs = append(attrs, "relayClosed", res.RelayClosed)
			}
			a.log.Log(r.Context(), lvl, "Relay 管理操作", attrs...)
			if err != nil {
				return err
			}
			writeJSON(w, http.StatusOK, body)
			return nil
		}
	}
	fixed := func(path string) func(*http.Request) (string, string, error) {
		return func(*http.Request) (string, string, error) { return path, "", nil }
	}
	// 路径里的邮箱和编号是浏览器给的：重新编码后再拼进上游的路径，带斜杠、问号的也只是一段。
	seg := func(r *http.Request, name string, max int) (string, error) {
		v := r.PathValue(name)
		// 整段是 . 或 .. 的不转交：重新编码不会动它们，发出去就成了上一级路径。
		if v == "" || v == "." || v == ".." || len(v) > max {
			return "", badRequest("路径里的参数无效")
		}
		return v, nil
	}
	userPath := func(suffix string) func(*http.Request) (string, string, string, error) {
		return func(r *http.Request) (string, string, string, error) {
			email, err := seg(r, "email", 254)
			if err != nil {
				return "", "", "", err
			}
			return clipText(email), "/admin/v1/users/" + email + suffix, "/admin/v1/users/" + url.PathEscape(email) + suffix, nil
		}
	}

	api("GET /relay-admin/overview", true, query(fixed("/admin/v1/overview")))
	api("GET /relay-admin/users", true, query(fixed("/admin/v1/users")))
	api("GET /relay-admin/users/{email}", true, query(func(r *http.Request) (string, string, error) {
		_, path, raw, err := userPath("")(r)
		return path, raw, err
	}))
	api("GET /relay-admin/relays", true, query(fixed("/admin/v1/relays")))
	api("GET /relay-admin/audit", true, query(fixed("/admin/v1/audit")))
	api("GET /relay-admin/sessions", true, query(fixed("/admin/v1/sessions")))
	// 断开会话：Relay 要等那台 Agent 照做或者等满 5 秒才应答，在这边的超时之内。
	api("POST /relay-admin/sessions/{id}/close", true, op("session.close", func(r *http.Request) (string, string, string, error) {
		id, err := seg(r, "id", 64)
		if err != nil {
			return "", "", "", err
		}
		return clipText(id), "/admin/v1/sessions/" + id + "/close", "/admin/v1/sessions/" + url.PathEscape(id) + "/close", nil
	}))
	api("POST /relay-admin/relays/{id}/close", true, op("relay.close", func(r *http.Request) (string, string, string, error) {
		id, err := seg(r, "id", 64)
		if err != nil {
			return "", "", "", err
		}
		return clipText(id), "/admin/v1/relays/" + id + "/close", "/admin/v1/relays/" + url.PathEscape(id) + "/close", nil
	}))
	api("POST /relay-admin/users/{email}/kick", true, op("user.kick", userPath("/kick")))
	api("POST /relay-admin/users/{email}/disable", true, op("user.disable", userPath("/disable")))
	api("POST /relay-admin/users/{email}/enable", true, op("user.enable", userPath("/enable")))
}

func (a *relayAdmin) handleGetConfig(w http.ResponseWriter, r *http.Request) error {
	cfg, _, err := a.store.Load()
	if err != nil {
		return err
	}
	// 令牌不回给浏览器，只说明有没有。
	writeJSON(w, http.StatusOK, map[string]any{"node": cfg.Node, "addr": cfg.Addr, "tokenSet": cfg.Token != ""})
	return nil
}

// handlePutConfig 保存设置。保存之前先用这组设置实际请求一次概览，对面得是一台 Relay 的管理端口。
//
// token 为 null 表示不改，只在节点和地址都没变时允许：令牌只发给保存它时验证过的那个地方。
// 不这样的话，拿到登录会话的人把地址改成自己的监听，Agent 就会把保险库里的令牌发过去。
func (a *relayAdmin) handlePutConfig(w http.ResponseWriter, r *http.Request) error {
	cfg, err := a.putConfig(r)
	if err != nil {
		// 没保存成的也记：有人在试地址或令牌时，这里看得到。
		a.log.Warn("没有保存 Relay 管理连接的设置", "via", clipText(cfg.Node), "addr", clipText(cfg.Addr), "result", errCode(err), "from", r.RemoteAddr)
		return err
	}
	a.log.Info("已保存 Relay 管理连接的设置", "via", cfg.Node, "addr", cfg.Addr, "from", r.RemoteAddr)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": cfg.Node, "addr": cfg.Addr, "tokenSet": true})
	return nil
}

// validAdminAddr 报告 addr 是不是"主机:端口"。
func validAdminAddr(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || len(host) > 253 || strings.ContainsAny(host, " \t/\\?#@") || len(port) > 5 {
		return false
	}
	for _, c := range port {
		if c < '0' || c > '9' {
			return false
		}
	}
	p, err := strconv.Atoi(port)
	return err == nil && p >= 1 && p <= 65535
}

func (a *relayAdmin) putConfig(r *http.Request) (node.RelayAdmin, error) {
	var cfg node.RelayAdmin
	var in struct {
		Node  string  `json:"node"`
		Addr  string  `json:"addr"`
		Token *string `json:"token"`
	}
	if err := readJSON(r, &in); err != nil {
		return cfg, err
	}
	cfg = node.RelayAdmin{Node: strings.TrimSpace(in.Node), Addr: strings.TrimSpace(in.Addr)}
	old, nodes, err := a.store.Load()
	if err != nil {
		return cfg, err
	}
	if in.Token != nil {
		cfg.Token = strings.TrimSpace(*in.Token)
	} else if old.Token != "" && cfg.Node == old.Node && cfg.Addr == old.Addr {
		cfg.Token = old.Token
	} else if old.Token != "" {
		return cfg, badRequest("换了节点或地址，要重新填写管理令牌")
	}
	known := false
	for _, n := range nodes {
		known = known || n.ID == cfg.Node
	}
	if !known {
		return cfg, badRequest("请选一台本账号登记过的节点")
	}
	if !validAdminAddr(cfg.Addr) {
		return cfg, badRequest("管理端口的地址应形如 127.0.0.1:8081")
	}
	if len(cfg.Token) < relayAdminMinToken {
		return cfg, badRequest("请填写管理令牌（至少 16 个字符）")
	}
	body, err := a.call(r.Context(), cfg, http.MethodGet, "/admin/v1/overview", "", "")
	if err != nil {
		return cfg, err
	}
	// 答 JSON 的服务很多：看一眼它是不是 Relay 的概览。
	var ov struct {
		Version *string         `json:"version"`
		Users   json.RawMessage `json:"users"`
		Relays  json.RawMessage `json:"relays"`
	}
	if json.Unmarshal(body, &ov) != nil || ov.Version == nil || !bytes.HasPrefix(ov.Users, []byte("{")) || !bytes.HasPrefix(ov.Relays, []byte("{")) {
		return cfg, relayAdminUnreachable("这个地址有应答，但不像是 Relay 的管理端口")
	}
	if in.Token == nil {
		// 验证要经隧道，可能用了好几秒。这期间令牌要是被"退出登录"删了或者换了，
		// 不能把开头读到的那个写回去。
		if cur, _, err := a.store.Load(); err != nil {
			return cfg, err
		} else if cur.Token != cfg.Token {
			return cfg, relayAdminErr(http.StatusConflict, "RELAY_ADMIN_NOT_CONFIGURED", "保存期间管理令牌被删掉或者换过了，请重新填写")
		}
	}
	if err := a.store.Save(r.Context(), cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// handleLogout 是"退出登录"：从保险库里删掉管理令牌，节点和地址留着。
func (a *relayAdmin) handleLogout(w http.ResponseWriter, r *http.Request) error {
	cfg, _, err := a.store.Load()
	if err != nil {
		return err
	}
	cfg.Token = ""
	if err := a.store.Save(r.Context(), cfg); err != nil {
		return err
	}
	a.log.Info("已删除保险库里的 Relay 管理令牌", "from", r.RemoteAddr)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	return nil
}
