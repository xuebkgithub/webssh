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
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/tsnode"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// Relay 管理：把浏览器的请求转交给 Relay 的管理接口（internal/relay/admin.go）。
//
// 管理连接有两种方式：
//   - 经出口节点：管理端口只监听 Relay 那台机器的回环地址或内部网络。到它的连接经现有的
//     Agent 间隧道，由 Relay 旁边的那台出口节点去拨；那台节点就是本机时直接拨。
//   - 经 Relay 地址：Relay 打开了 admin_on_relay_port，直接请求 Relay 设置里的地址上的
//     /admin/v1/*，只接受 wss://。管理令牌只发给保存它时的 Relay 地址和证书指纹。
//
// 这里不开任何监听端口。只转交下面登记的九个接口，不是通用的转发：浏览器不能让 Agent
// 向管理接口发别的请求。管理令牌在保险库的配置条目里，不回给浏览器。约定见
// docs/接口与协议.md 第 3 节。

const (
	relayAdminTimeout   = 15 * time.Second
	relayAdminBodyLimit = 1 << 20
	relayAdminMinToken  = 16
	// 经 Relay 地址时管理令牌至少这么长：和 Relay 打开 admin_on_relay_port 时的要求一样。
	relayAdminMinDirectToken = 32
)

// relayAdminStore 是管理连接（经出口节点）的设置放在哪里。正式的实现读写保险库的配置条目。
type relayAdminStore interface {
	// Load 返回设置和本账号登记过的节点。保险库锁着时返回 vault.ErrLocked。
	Load() (node.RelayAdmin, []node.Entry, error)
	Save(ctx context.Context, cfg node.RelayAdmin) error
}

// relayAdminDirectStore 是"经 Relay 地址"的设置。为 nil 时只有经出口节点一种方式。
type relayAdminDirectStore interface {
	// LoadDirect 返回经 Relay 地址的设置（nil 表示管理连接经出口节点）和此刻的 Relay 设置。
	LoadDirect() (*node.RelayAdminDirect, tunnel.RelayConfig, error)
	// SaveVia 一次写入两种方式的设置。direct 为 nil 时删掉经 Relay 地址的设置。
	SaveVia(ctx context.Context, cfg node.RelayAdmin, direct *node.RelayAdminDirect) error
}

type relayAdmin struct {
	store  relayAdminStore
	direct relayAdminDirectStore
	// dial 让节点 nodeID 去拨 addr；nodeID 是本机时直接拨。
	dial func(ctx context.Context, nodeID, addr string) (net.Conn, error)
	// user 返回本机配置的邮箱，随请求报给 Relay，进它审计记录里"自报"的那一栏。
	user    func() string
	log     *slog.Logger // 连接日志
	timeout time.Duration
}

// adminTarget 是管理请求发往哪里。
type adminTarget struct {
	node node.RelayAdmin
	// direct 不为 nil 表示经 Relay 地址；relay 是此刻的 Relay 设置（附加请求头和证书校验从这里来）。
	direct *node.RelayAdminDirect
	relay  tunnel.RelayConfig
}

func (t adminTarget) via() string {
	if t.direct != nil {
		return "relay"
	}
	return "node"
}

// logAttrs 是连接日志里写明目标的几项。不含令牌。
func (t adminTarget) logAttrs() []any {
	if t.direct != nil {
		return []any{"via", "relay", "relay", clipText(logURL(t.direct.URL))}
	}
	return []any{"via", clipText(t.node.Node), "addr", clipText(t.node.Addr)}
}

// logURL 是写进日志的 Relay 地址：去掉用户信息（user:password@），发出去的管理请求同样不带它。
func logURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "（地址无法解析）"
	}
	u.User = nil
	return u.String()
}

// isWSS 报告 Relay 地址是不是 wss://。
func isWSS(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "wss" && u.Host != ""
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
	return st.save(ctx, func(acc *node.Account) { setRelayAdmin(acc, cfg) })
}

func (st vaultRelayAdminStore) LoadDirect() (*node.RelayAdminDirect, tunnel.RelayConfig, error) {
	if _, err := st.s.unlockedVault(); err != nil {
		return nil, tunnel.RelayConfig{}, err
	}
	acc, err := st.s.account()
	if err != nil {
		return nil, tunnel.RelayConfig{}, err
	}
	var d *node.RelayAdminDirect
	if acc.RelayAdminDirect != nil {
		c := *acc.RelayAdminDirect
		d = &c
	}
	return d, acc.Relay, nil
}

func (st vaultRelayAdminStore) SaveVia(ctx context.Context, cfg node.RelayAdmin, direct *node.RelayAdminDirect) error {
	return st.save(ctx, func(acc *node.Account) {
		setRelayAdmin(acc, cfg)
		acc.RelayAdminDirect = nil
		if direct != nil {
			c := *direct
			acc.RelayAdminDirect = &c
		}
	})
}

func (st vaultRelayAdminStore) save(ctx context.Context, change func(*node.Account)) error {
	v, err := st.s.unlockedVault()
	if err != nil {
		return err
	}
	acc, err := node.LoadAccount(v)
	if err != nil {
		return err
	}
	change(acc)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return acc.Save(ctx, v)
}

func setRelayAdmin(acc *node.Account, cfg node.RelayAdmin) {
	acc.RelayAdmin = &cfg
	if cfg == (node.RelayAdmin{}) {
		// 从没设置过就"退出登录"：不往配置条目里写一个空的。
		acc.RelayAdmin = nil
	}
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

func relayAdminNotConfigured(msg string) *apiError {
	return relayAdminErr(http.StatusConflict, "RELAY_ADMIN_NOT_CONFIGURED", msg)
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

// call 向管理接口发一个请求。成功时返回它应答的 JSON；失败时返回的错误已经是要给浏览器的说法
// （或者是 toAPIError 认得的隧道错误、证书错误）。
func (a *relayAdmin) call(ctx context.Context, t adminTarget, method, path, rawPath, rawQuery string) (json.RawMessage, error) {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	// lost 是没拿到完整应答时的说法。sent 报告请求是否已经整个发出去了。
	lost := func(err error, sent bool) error {
		if parent.Err() != nil {
			return errClientGone
		}
		why := err.Error()
		var ue *url.Error
		if errors.As(err, &ue) {
			why = ue.Err.Error() // 不带请求的地址：经出口节点时那是个内部用的假主机名
		}
		if ctx.Err() != nil {
			why = a.timeoutText()
		}
		if sent && method != http.MethodGet {
			return relayAdminUnknown(why)
		}
		return relayAdminUnreachable(why)
	}
	if t.direct != nil {
		return a.callDirect(ctx, t, method, path, rawPath, rawQuery, lost)
	}

	cfg := t.node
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
		// 连接在拨号时就建好了：请求多半已经发出去。
		return nil, lost(err, true)
	}
	return a.answer(resp, false, func(err error) error { return lost(err, true) })
}

// callDirect 经 Relay 地址发请求：地址和证书校验来自 Relay 设置，请求头逐个组装。
// 不用 RelayConfig 给中继请求组装的请求头：那里面有中继令牌和中继协议的版本。
func (a *relayAdmin) callDirect(ctx context.Context, t adminTarget, method, path, rawPath, rawQuery string,
	lost func(error, bool) error) (json.RawMessage, error) {
	u, err := t.relay.AdminURL(path, rawPath, rawQuery)
	if err != nil || u.Scheme != "https" {
		// 设置时就只接受 wss://，这里再挡一次。
		return nil, relayAdminNotConfigured("Relay 地址不是 wss://，不能经 Relay 地址管理")
	}
	// HTTP/2 在另一个协程里写请求并调用 WroteRequest，Do 因超时返回时它可能还没调用完。
	// 写失败（Err 不为空）也算发出过：对方可能已经收到了一部分，按结果未知处理更稳妥。
	var sent atomic.Bool
	trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { sent.Store(true) }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), method, u.String(), nil)
	if err != nil {
		return nil, badRequest("请求的路径无效")
	}
	req.URL = u
	for k, v := range t.relay.Headers {
		if strings.EqualFold(strings.TrimSpace(k), "Authorization") {
			continue
		}
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+t.direct.Token)
	req.Header.Set("Accept", "application/json")
	req.Header.Del(relay.HeaderUser)
	if email := a.user(); email != "" {
		req.Header.Set(relay.HeaderUser, relay.EncodeUser(email))
	}
	hc := &http.Client{Transport: t.relay.Transport(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Do(req)
	if err != nil {
		if ce := tunnel.AsCertError(err); ce != nil && ctx.Err() == nil {
			// 握手没过：请求没有发出去，令牌也就没有发出去。
			return nil, ce
		}
		return nil, lost(err, sent.Load())
	}
	return a.answer(resp, true, func(err error) error { return lost(err, true) })
}

// answer 读管理接口的应答并分类。direct 为真表示经 Relay 地址。
func (a *relayAdmin) answer(resp *http.Response, direct bool, lost func(error) error) (json.RawMessage, error) {
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, relayAdminBodyLimit+1))
	if err != nil {
		return nil, lost(err)
	}
	if len(body) > relayAdminBodyLimit {
		return nil, relayAdminUnreachable("应答太大，这个地址上可能不是 Relay 的管理端口")
	}
	notAdmin := relayAdminUnreachable("这个地址有应答（HTTP " + strconv.Itoa(resp.StatusCode) + "），但不像是 Relay 的管理端口")
	if direct {
		notAdmin = relayAdminUnreachable("Relay 地址有应答（HTTP " + strconv.Itoa(resp.StatusCode) + "），但不是管理接口的应答：" +
			"前面的反向代理或 Cloudflare Access 可能拦下了请求")
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// 管理接口成功的应答都是 JSON 对象。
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
		if direct && resp.StatusCode == http.StatusNotFound {
			// 中继端口上没有挂管理接口时，/admin/ 落到普通的 404。
			return nil, relayAdminErr(http.StatusBadGateway, "RELAY_ADMIN_NOT_ENABLED",
				"Relay 没有在中继端口上打开管理接口（admin_on_relay_port），或者它的版本较旧")
		}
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

// relayChangedErr 是经 Relay 地址保存令牌之后，Relay 设置的地址或指纹变了。
func relayChangedErr() *apiError {
	e := relayAdminNotConfigured("Relay 地址或证书指纹在保存管理令牌之后变了。管理令牌只发给保存时验证过的地址，请重新填写管理令牌")
	e.Extra = map[string]any{"reason": "relay_changed"}
	return e
}

// settings 读设置，没有设置全的返回 RELAY_ADMIN_NOT_CONFIGURED。经 Relay 地址时还核对
// Relay 设置的地址和指纹与保存令牌时的是否相同：不同就不发请求。
func (a *relayAdmin) settings() (adminTarget, error) {
	cfg, _, err := a.store.Load()
	t := adminTarget{node: cfg}
	if err != nil {
		return t, err
	}
	if a.direct != nil {
		d, rc, err := a.direct.LoadDirect()
		if err != nil {
			return t, err
		}
		if d != nil {
			t.direct, t.relay = d, rc
			switch {
			case d.Token == "":
				return t, relayAdminNotConfigured("还没有设置到 Relay 管理接口的连接")
			case rc.URL != d.URL || rc.Pin != d.Pin:
				return t, relayChangedErr()
			case !isWSS(rc.URL):
				return t, relayAdminNotConfigured("Relay 地址不是 wss://，不能经 Relay 地址管理")
			}
			return t, nil
		}
	}
	if cfg.Node == "" || cfg.Addr == "" || cfg.Token == "" {
		return t, relayAdminNotConfigured("还没有设置到 Relay 管理端口的连接")
	}
	return t, nil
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
	var ce *tunnel.CertError
	if errors.As(err, &ce) {
		if errors.Is(err, tunnel.ErrCertMismatch) {
			return "RELAY_CERT_MISMATCH"
		}
		return "RELAY_CERT_UNTRUSTED"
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
			t, err := a.settings()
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
			body, err := a.call(r.Context(), t, http.MethodGet, path, raw, r.URL.RawQuery)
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
			var t adminTarget
			var body json.RawMessage
			target, path, raw, err := upstream(r)
			if err == nil {
				t, err = a.settings()
			}
			if err == nil {
				body, err = a.call(r.Context(), t, http.MethodPost, path, raw, "")
			}
			lvl := slog.LevelInfo
			if err != nil {
				lvl = slog.LevelWarn
			}
			attrs := []any{"action", action, "target", target, "result", errCode(err)}
			if t.direct != nil {
				attrs = append(attrs, t.logAttrs()...)
			} else {
				attrs = append(attrs, "via", t.node.Node)
			}
			attrs = append(attrs, "from", r.RemoteAddr)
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
	// 令牌不回给浏览器，只说明有没有。没有 relayAdminDirect 的（包括旧版 Agent 保存的）是经出口节点。
	out := map[string]any{"via": "node", "node": cfg.Node, "addr": cfg.Addr, "tokenSet": cfg.Token != ""}
	if a.direct != nil {
		d, rc, err := a.direct.LoadDirect()
		if err != nil {
			return err
		}
		if d != nil {
			out["via"], out["tokenSet"] = "relay", d.Token != ""
			out["relayChanged"] = d.URL != rc.URL || d.Pin != rc.Pin
		}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// handlePutConfig 保存设置。保存之前先用这组设置实际请求一次概览，对面得是一台 Relay 的管理接口。
//
// token 为 null 表示不改，只在连接方式和目标都没变时允许：令牌只发给保存它时验证过的那个地方。
// 不这样的话，拿到登录会话的人把地址改成自己的监听，Agent 就会把保险库里的令牌发过去。
func (a *relayAdmin) handlePutConfig(w http.ResponseWriter, r *http.Request) error {
	t, err := a.putConfig(r)
	if err != nil {
		// 没保存成的也记：有人在试地址或令牌时，这里看得到。
		attrs := append(t.logAttrs(), "result", errCode(err), "from", r.RemoteAddr)
		a.log.Warn("没有保存 Relay 管理连接的设置", attrs...)
		return err
	}
	a.log.Info("已保存 Relay 管理连接的设置", append(t.logAttrs(), "from", r.RemoteAddr)...)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "via": t.via(), "node": t.node.Node, "addr": t.node.Addr, "tokenSet": true})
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

// looksLikeOverview 报告应答是不是 Relay 的概览：答 JSON 的服务很多。
func looksLikeOverview(body json.RawMessage) bool {
	var ov struct {
		Version *string         `json:"version"`
		Users   json.RawMessage `json:"users"`
		Relays  json.RawMessage `json:"relays"`
	}
	return json.Unmarshal(body, &ov) == nil && ov.Version != nil && bytes.HasPrefix(ov.Users, []byte("{")) && bytes.HasPrefix(ov.Relays, []byte("{"))
}

type relayAdminInput struct {
	Via   string  `json:"via"`
	Node  string  `json:"node"`
	Addr  string  `json:"addr"`
	Token *string `json:"token"`
}

func (a *relayAdmin) putConfig(r *http.Request) (adminTarget, error) {
	var in relayAdminInput
	if err := readJSON(r, &in); err != nil {
		return adminTarget{}, err
	}
	old, nodes, err := a.store.Load()
	if err != nil {
		return adminTarget{}, err
	}
	var oldDirect *node.RelayAdminDirect
	var rc tunnel.RelayConfig
	if a.direct != nil {
		if oldDirect, rc, err = a.direct.LoadDirect(); err != nil {
			return adminTarget{}, err
		}
	}
	switch in.Via {
	case "", "node":
		return a.putNode(r, in, old, nodes, oldDirect)
	case "relay":
		if a.direct == nil {
			return adminTarget{}, badRequest("这个 Agent 不支持经 Relay 地址管理")
		}
		return a.putDirect(r, in, old, oldDirect, rc)
	}
	return adminTarget{}, badRequest("连接方式只能是 node（经出口节点）或 relay（经 Relay 地址）")
}

// putNode 保存经出口节点的设置，删掉经 Relay 地址的设置。
func (a *relayAdmin) putNode(r *http.Request, in relayAdminInput, old node.RelayAdmin, nodes []node.Entry, oldDirect *node.RelayAdminDirect) (adminTarget, error) {
	cfg := node.RelayAdmin{Node: strings.TrimSpace(in.Node), Addr: strings.TrimSpace(in.Addr)}
	t := adminTarget{node: cfg}
	wasNode := oldDirect == nil
	if in.Token != nil {
		cfg.Token = strings.TrimSpace(*in.Token)
	} else if old.Token != "" && wasNode && cfg.Node == old.Node && cfg.Addr == old.Addr {
		cfg.Token = old.Token
	} else if old.Token != "" || (oldDirect != nil && oldDirect.Token != "") {
		return t, badRequest("换了连接方式、节点或地址，要重新填写管理令牌")
	}
	known := false
	for _, n := range nodes {
		known = known || n.ID == cfg.Node
	}
	if !known {
		return t, badRequest("请选一台本账号登记过的节点")
	}
	if !validAdminAddr(cfg.Addr) {
		return t, badRequest("管理端口的地址应形如 127.0.0.1:8081")
	}
	if len(cfg.Token) < relayAdminMinToken {
		return t, badRequest("请填写管理令牌（至少 16 个字符）")
	}
	t.node = cfg
	body, err := a.call(r.Context(), t, http.MethodGet, "/admin/v1/overview", "", "")
	if err != nil {
		return t, err
	}
	if !looksLikeOverview(body) {
		return t, relayAdminUnreachable("这个地址有应答，但不像是 Relay 的管理端口")
	}
	if in.Token == nil {
		// 验证要经隧道，可能用了好几秒。这期间令牌要是被"退出登录"删了或者换了，
		// 不能把开头读到的那个写回去。
		if cur, _, err := a.store.Load(); err != nil {
			return t, err
		} else if cur.Token != cfg.Token {
			return t, relayAdminNotConfigured("保存期间管理令牌被删掉或者换过了，请重新填写")
		}
	}
	if a.direct != nil {
		return t, a.direct.SaveVia(r.Context(), cfg, nil)
	}
	return t, a.store.Save(r.Context(), cfg)
}

// putDirect 保存经 Relay 地址的设置：令牌绑定此刻 Relay 设置里的地址和证书指纹。
// 经出口节点的节点和地址留着（令牌删掉），方便切回去。
func (a *relayAdmin) putDirect(r *http.Request, in relayAdminInput, old node.RelayAdmin, oldDirect *node.RelayAdminDirect, rc tunnel.RelayConfig) (adminTarget, error) {
	d := &node.RelayAdminDirect{URL: rc.URL, Pin: rc.Pin}
	t := adminTarget{node: old, direct: d, relay: rc}
	switch {
	case rc.URL == "":
		return t, badRequest("还没有设置 Relay 地址")
	case !isWSS(rc.URL):
		return t, badRequest("Relay 地址要是 wss:// 才能经 Relay 地址管理：先给 Relay 的中继端口开 TLS，或者经 Cloudflare 访问")
	}
	if in.Token != nil {
		d.Token = strings.TrimSpace(*in.Token)
	} else if oldDirect != nil && oldDirect.Token != "" && oldDirect.URL == rc.URL && oldDirect.Pin == rc.Pin {
		d.Token = oldDirect.Token
	} else {
		return t, badRequest("请填写管理令牌：换了连接方式，或者 Relay 地址、证书指纹变了")
	}
	if len(d.Token) < relayAdminMinDirectToken {
		return t, badRequest("请填写管理令牌（经 Relay 地址时至少 32 个字符）")
	}
	body, err := a.call(r.Context(), t, http.MethodGet, "/admin/v1/overview", "", "")
	if err != nil {
		return t, err
	}
	if !looksLikeOverview(body) {
		return t, relayAdminUnreachable("Relay 地址有应答，但不像是 Relay 的管理接口")
	}
	if in.Token == nil {
		if cur, _, err := a.direct.LoadDirect(); err != nil {
			return t, err
		} else if cur == nil || cur.Token != d.Token {
			return t, relayAdminNotConfigured("保存期间管理令牌被删掉或者换过了，请重新填写")
		}
	}
	nodeCfg := old
	nodeCfg.Token = ""
	return t, a.direct.SaveVia(r.Context(), nodeCfg, d)
}

// handleLogout 是"退出登录"：按当前的连接方式从保险库里删掉管理令牌，别的设置留着。
func (a *relayAdmin) handleLogout(w http.ResponseWriter, r *http.Request) error {
	cfg, _, err := a.store.Load()
	if err != nil {
		return err
	}
	if a.direct != nil {
		d, _, err := a.direct.LoadDirect()
		if err != nil {
			return err
		}
		if d != nil {
			d.Token = ""
			if err := a.direct.SaveVia(r.Context(), cfg, d); err != nil {
				return err
			}
			a.log.Info("已删除保险库里的 Relay 管理令牌", "via", "relay", "from", r.RemoteAddr)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return nil
		}
	}
	cfg.Token = ""
	if err := a.store.Save(r.Context(), cfg); err != nil {
		return err
	}
	a.log.Info("已删除保险库里的 Relay 管理令牌", "from", r.RemoteAddr)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	return nil
}
