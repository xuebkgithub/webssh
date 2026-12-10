package webapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"crypto/ed25519"
	"crypto/rand"

	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/vault"
)

const (
	raAdminToken = "admin-0123456789abcdef-0123456789"
	raRelayToken = "tok-0123456789abcdef"
)

var raQuiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// memStore 是不要保险库的管理连接设置。
type memStore struct {
	mu     sync.Mutex
	cfg    node.RelayAdmin
	nodes  []node.Entry
	locked bool
	saves  int
}

func (m *memStore) Load() (node.RelayAdmin, []node.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.locked {
		return node.RelayAdmin{}, nil, vault.ErrLocked
	}
	return m.cfg, m.nodes, nil
}

func (m *memStore) Save(_ context.Context, cfg node.RelayAdmin) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.locked {
		return vault.ErrLocked
	}
	m.cfg = cfg
	m.saves++
	return nil
}

func (m *memStore) get() node.RelayAdmin {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

// upstream 是一个假的或真的管理端口，记下收到的请求。
type upstream struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []*http.Request
}

func newUpstream(t *testing.T, h http.Handler) *upstream {
	t.Helper()
	u := &upstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.seen = append(u.seen, r.Clone(context.Background()))
		u.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *upstream) addr() string { return strings.TrimPrefix(u.srv.URL, "http://") }

func (u *upstream) requests() []*http.Request {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]*http.Request(nil), u.seen...)
}

// raEnv 是一套测试环境：一个真的 Relay 管理处理器、一份设置、挂好路由的 Agent 一侧。
type raEnv struct {
	relay *relay.Server
	up    *upstream
	store *memStore
	ra    *relayAdmin
	mux   *http.ServeMux
	logs  *bytes.Buffer
	auth  map[string]bool // 每条路由登记时要不要登录
	// loggedIn 为假时，要登录的路由一律 401，和 Server.routes 里的做法一样。
	loggedIn bool
}

func newRAEnv(t *testing.T) *raEnv {
	t.Helper()
	e := &raEnv{logs: &bytes.Buffer{}, auth: map[string]bool{}, loggedIn: true}
	e.relay = relay.New(relay.Config{Token: raRelayToken, AdminToken: raAdminToken, AdminOpBurst: 1000}, raQuiet)
	e.up = newUpstream(t, e.relay.AdminHandler())
	e.store = &memStore{nodes: []node.Entry{{ID: "n-relayhost01", Name: "Relay 旁边的"}, {ID: "n-laptop00001", Name: "笔记本"}},
		cfg: node.RelayAdmin{Node: "n-relayhost01", Addr: e.up.addr(), Token: raAdminToken}}
	var logMu sync.Mutex
	e.ra = &relayAdmin{
		store: e.store,
		// 测试里不经隧道：不管是哪个节点，都直接拨设置里的地址。
		dial: func(ctx context.Context, nodeID, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		},
		user:    func() string { return "admin@example.com" },
		log:     slog.New(slog.NewTextHandler(raLocked{&logMu, e.logs}, nil)),
		timeout: 15 * time.Second,
	}
	e.mux = http.NewServeMux()
	fallback := &Server{log: raQuiet}
	e.ra.register(func(pattern string, auth bool, h func(http.ResponseWriter, *http.Request) error) {
		method, path, _ := strings.Cut(pattern, " ")
		e.auth[pattern] = auth
		e.mux.HandleFunc(method+" /api/v1"+path, func(w http.ResponseWriter, r *http.Request) {
			if auth && !e.loggedIn {
				writeError(w, r, &apiError{Status: http.StatusUnauthorized, Code: "UNAUTHORIZED", Message: "请先登录"})
				return
			}
			if err := h(w, r); err != nil {
				writeError(w, r, fallback.toAPIError(err))
			}
		})
	})
	return e
}

type raLocked struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l raLocked) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (e *raEnv) do(t *testing.T, method, path, body string) (int, map[string]any, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "/api/v1"+path, rd)
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	raw := rec.Body.String()
	var m map[string]any
	_ = json.Unmarshal([]byte(raw), &m)
	return rec.Code, m, raw
}

func (e *raEnv) expect(t *testing.T, method, path string, status int, code string) map[string]any {
	t.Helper()
	got, m, raw := e.do(t, method, path, "")
	if got != status || (code != "" && m["code"] != code) {
		t.Fatalf("%s %s = %d %s，期望 %d %s", method, path, got, raw, status, code)
	}
	return m
}

// 『Agent 保存的管理连接设置』
func TestRelayAdminConfig(t *testing.T) {
	e := newRAEnv(t)
	e.store.cfg = node.RelayAdmin{} // 还没有保存过

	if m := e.expect(t, "GET", "/relay-admin/config", 200, ""); m["node"] != "" || m["addr"] != "" || m["tokenSet"] != false {
		t.Fatalf("没有设置时: %v", m)
	}
	// 令牌不对：不保存。
	body := `{"node":"n-relayhost01","addr":"` + e.up.addr() + `","token":"wrong-0123456789abcdef-wrong-01234"}`
	if code, m, _ := e.do(t, "PUT", "/relay-admin/config", body); code != 502 || m["code"] != "RELAY_ADMIN_UNAUTHORIZED" {
		t.Fatalf("令牌不对: %d %v", code, m)
	}
	if e.store.saves != 0 || e.store.get().Token != "" {
		t.Fatal("令牌不对时不该保存")
	}
	// 设置无效。
	for name, bad := range map[string]string{
		"不存在的节点":   `{"node":"n-nobody00001","addr":"` + e.up.addr() + `","token":"` + raAdminToken + `"}`,
		"地址不是主机端口": `{"node":"n-relayhost01","addr":"8081","token":"` + raAdminToken + `"}`,
		"地址没有主机":   `{"node":"n-relayhost01","addr":":8081","token":"` + raAdminToken + `"}`,
		"端口不对":     `{"node":"n-relayhost01","addr":"127.0.0.1:99999","token":"` + raAdminToken + `"}`,
		"令牌太短":     `{"node":"n-relayhost01","addr":"` + e.up.addr() + `","token":"12345678"}`,
		"第一次就不给令牌": `{"node":"n-relayhost01","addr":"` + e.up.addr() + `","token":null}`,
		"不是 JSON":  `{`,
	} {
		if code, m, _ := e.do(t, "PUT", "/relay-admin/config", bad); code != 400 || m["code"] != "BAD_REQUEST" {
			t.Errorf("%s: %d %v", name, code, m)
		}
	}
	if e.store.saves != 0 {
		t.Fatal("无效的设置被保存了")
	}
	// 正确的：保存，读回来没有令牌。
	body = `{"node":"n-relayhost01","addr":"` + e.up.addr() + `","token":"` + raAdminToken + `"}`
	if code, _, raw := e.do(t, "PUT", "/relay-admin/config", body); code != 200 || strings.Contains(raw, raAdminToken) {
		t.Fatalf("保存: %d %s", code, raw)
	}
	code, m, raw := e.do(t, "GET", "/relay-admin/config", "")
	if code != 200 || m["node"] != "n-relayhost01" || m["addr"] != e.up.addr() || m["tokenSet"] != true || strings.Contains(raw, raAdminToken) || len(m) != 4 || m["via"] != "node" {
		t.Fatalf("读回: %d %s", code, raw)
	}
	// 节点和地址都没变时可以不给令牌，沿用保存着的。
	if code, _, raw := e.do(t, "PUT", "/relay-admin/config", `{"node":"n-relayhost01","addr":"`+e.up.addr()+`","token":null}`); code != 200 {
		t.Fatalf("不改令牌: %d %s", code, raw)
	}
	if got := e.store.get(); got.Token != raAdminToken {
		t.Fatalf("不改令牌之后: %+v", got)
	}
	// 换地址要重新填写令牌（见 TestRelayAdminTokenStaysWithAddress）。
	up2 := newUpstream(t, e.relay.AdminHandler())
	if code, _, raw := e.do(t, "PUT", "/relay-admin/config", `{"node":"n-relayhost01","addr":"`+up2.addr()+`","token":"`+raAdminToken+`"}`); code != 200 {
		t.Fatalf("换地址: %d %s", code, raw)
	}
	if got := e.store.get(); got.Addr != up2.addr() || got.Token != raAdminToken {
		t.Fatalf("换地址之后: %+v", got)
	}
	e.expect(t, "GET", "/relay-admin/overview", 200, "")
	if reqs := up2.requests(); len(reqs) < 2 || reqs[len(reqs)-1].Header.Get("Authorization") != "Bearer "+raAdminToken {
		t.Fatal("换地址之后的请求应带令牌、发到新的地址")
	}
	// 退出登录：只删令牌。
	e.expect(t, "DELETE", "/relay-admin/config/token", 200, "")
	if got := e.store.get(); got.Token != "" || got.Node != "n-relayhost01" || got.Addr != up2.addr() {
		t.Fatalf("退出登录之后: %+v", got)
	}
	if m := e.expect(t, "GET", "/relay-admin/config", 200, ""); m["tokenSet"] != false || m["node"] != "n-relayhost01" {
		t.Fatalf("退出登录之后读回: %v", m)
	}
	e.expect(t, "GET", "/relay-admin/overview", 409, "RELAY_ADMIN_NOT_CONFIGURED")
	// 保险库锁着。
	e.store.locked = true
	e.expect(t, "GET", "/relay-admin/config", 423, "VAULT_LOCKED")
	e.expect(t, "GET", "/relay-admin/overview", 423, "VAULT_LOCKED")
	if code, m, _ := e.do(t, "PUT", "/relay-admin/config", body); code != 423 || m["code"] != "VAULT_LOCKED" {
		t.Fatalf("锁着时保存: %d %v", code, m)
	}
}

// 『Agent 转交管理请求』
func TestRelayAdminProxy(t *testing.T) {
	e := newRAEnv(t)
	_, aliceToken, err := e.relay.AddUser("alice@example.com", "备注")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.relay.AddUser("bob@example.com", ""); err != nil {
		t.Fatal(err)
	}

	// 查询：参数原样转交，内容和管理端口的相同。
	m := e.expect(t, "GET", "/relay-admin/users?q=ali&limit=10", 200, "")
	items := m["items"].([]any)
	if m["total"] != 1.0 || len(items) != 1 || items[0].(map[string]any)["email"] != "alice@example.com" {
		t.Fatalf("转交的用户列表: %v", m)
	}
	last := e.up.requests()[len(e.up.requests())-1]
	if last.URL.Path != "/admin/v1/users" || last.URL.RawQuery != "q=ali&limit=10" || last.Method != "GET" {
		t.Fatalf("发给管理端口的请求: %s %s?%s", last.Method, last.URL.Path, last.URL.RawQuery)
	}
	if last.Header.Get("Authorization") != "Bearer "+raAdminToken {
		t.Fatal("没有带管理令牌")
	}
	if who, _ := base64.RawURLEncoding.DecodeString(last.Header.Get(relay.HeaderUser)); string(who) != "admin@example.com" {
		t.Fatalf("X-WebSSH-User = %q", who)
	}
	if last.Header.Get("Cookie") != "" {
		t.Fatal("浏览器的 Cookie 不该带给管理端口")
	}
	// 其余几个查询。
	e.expect(t, "GET", "/relay-admin/overview", 200, "")
	if d := e.expect(t, "GET", "/relay-admin/users/alice@example.com", 200, ""); d["email"] != "alice@example.com" || d["nodeList"] == nil {
		t.Fatalf("用户详情: %v", d)
	}
	e.expect(t, "GET", "/relay-admin/users/shared", 200, "")
	e.expect(t, "GET", "/relay-admin/relays?kind=tunnel", 200, "")
	e.expect(t, "GET", "/relay-admin/audit", 200, "")

	// 操作：停用，自报的邮箱进了 Relay 的审计。
	e.expect(t, "POST", "/relay-admin/users/alice@example.com/disable", 200, "")
	if l := e.relay.ListUsers(); !l[0].Disabled {
		t.Fatal("Alice 没有被停用")
	}
	audit := e.expect(t, "GET", "/relay-admin/audit", 200, "")["items"].([]any)[0].(map[string]any)
	if audit["action"] != "user.disable" || audit["target"] != "alice@example.com" || audit["claimedBy"] != "admin@example.com" {
		t.Fatalf("Relay 的审计记录: %v", audit)
	}
	e.expect(t, "POST", "/relay-admin/users/alice@example.com/enable", 200, "")
	if m := e.expect(t, "POST", "/relay-admin/users/alice@example.com/kick", 200, ""); m["closed"] != 0.0 {
		t.Fatalf("kick: %v", m)
	}
	e.expect(t, "POST", "/relay-admin/relays/ffffffffffffffff/close", 404, "NOT_FOUND")

	// 路径里的邮箱重新编码后拼进上游路径：带斜杠、问号的不会变成别的路径。
	e.expect(t, "GET", "/relay-admin/users/a%2Fb%3Fx=1@example.com", 404, "NOT_FOUND")
	last = e.up.requests()[len(e.up.requests())-1]
	if last.URL.Path != "/admin/v1/users/a/b?x=1@example.com" || last.URL.RawQuery != "" || !strings.HasPrefix(last.URL.EscapedPath(), "/admin/v1/users/a%2Fb%3Fx=1@") {
		t.Fatalf("特殊字符的邮箱发成了: %q (escaped %q) ?%q", last.URL.Path, last.URL.EscapedPath(), last.URL.RawQuery)
	}

	// 应答里没有任何令牌。
	for _, p := range []string{"/relay-admin/overview", "/relay-admin/users", "/relay-admin/users/alice@example.com", "/relay-admin/relays", "/relay-admin/audit", "/relay-admin/config"} {
		_, _, raw := e.do(t, "GET", p, "")
		for _, secret := range []string{raAdminToken, raRelayToken, aliceToken} {
			if strings.Contains(raw, secret) {
				t.Errorf("%s 的应答里有令牌", p)
			}
		}
	}

	// 别的路径和方法不转交。
	before := len(e.up.requests())
	for _, c := range [][2]string{{"POST", "/relay-admin/users"}, {"DELETE", "/relay-admin/users/alice@example.com"},
		{"POST", "/relay-admin/users/alice@example.com/reset"}, {"GET", "/relay-admin/../v1/nodes"}, {"GET", "/relay-admin/healthz"},
		{"PUT", "/relay-admin/users/alice@example.com"}, {"GET", "/relay-admin/relays/ffffffffffffffff/close"}, {"POST", "/relay-admin/overview"}} {
		if code, _, _ := e.do(t, c[0], c[1], ""); code >= 200 && code < 300 {
			t.Errorf("%s %s 不该成功: %d", c[0], c[1], code)
		}
	}
	if after := len(e.up.requests()); after != before {
		t.Fatalf("不在清单里的请求被转交了 %d 个", after-before)
	}
	if len(e.relay.ListUsers()) != 2 {
		t.Fatal("用户表变了")
	}

	// 每条路由都要登录；没有登录时管理端口收不到请求。
	if len(e.auth) != 14 {
		t.Fatalf("登记了 %d 条路由，应是 3 条设置加 11 条转交（v0.9.12 起多了会话的两条）: %v", len(e.auth), e.auth)
	}
	for pattern, auth := range e.auth {
		if !auth {
			t.Errorf("%s 没有要求登录", pattern)
		}
	}
	e.loggedIn = false
	before = len(e.up.requests())
	e.expect(t, "GET", "/relay-admin/overview", 401, "UNAUTHORIZED")
	e.expect(t, "POST", "/relay-admin/users/alice@example.com/disable", 401, "UNAUTHORIZED")
	e.expect(t, "GET", "/relay-admin/config", 401, "UNAUTHORIZED")
	if len(e.up.requests()) != before {
		t.Fatal("没有登录时请求到了管理端口")
	}
}

// 『转交失败时的错误』和『经出口节点访问管理端口』里的超时、本机。
func TestRelayAdminErrors(t *testing.T) {
	e := newRAEnv(t)

	// 节点不在线：隧道的错误原样交出去，由 toAPIError 说成 NODE_OFFLINE。
	e.ra.dial = func(ctx context.Context, nodeID, addr string) (net.Conn, error) { return nil, tunnel.ErrNodeOffline }
	e.expect(t, "GET", "/relay-admin/overview", 502, "NODE_OFFLINE")
	// 那台节点连不上目标（包括被它的禁止网段拒绝）：带上对方给的原因。
	e.ra.dial = func(ctx context.Context, nodeID, addr string) (net.Conn, error) {
		return nil, &tunnel.TargetError{Reason: "connection refused"}
	}
	if m := e.expect(t, "GET", "/relay-admin/overview", 502, "RELAY_ADMIN_UNREACHABLE"); !strings.Contains(m["message"].(string), "connection refused") {
		t.Fatalf("没有带上对方给的原因: %v", m)
	}
	direct := func(ctx context.Context, nodeID, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
	e.ra.dial = direct
	// 地址上没有任何服务。
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	closed := ln.Addr().String()
	_ = ln.Close()
	e.store.cfg.Addr = closed
	e.expect(t, "GET", "/relay-admin/overview", 502, "RELAY_ADMIN_UNREACHABLE")

	// 各种不像管理接口的上游。
	cases := map[string]struct {
		h      http.HandlerFunc
		status int
		code   string
	}{
		"答 401": {func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"code":"UNAUTHORIZED","message":"管理令牌不正确"}`))
		}, 502, "RELAY_ADMIN_UNAUTHORIZED"},
		"答 HTML": {func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("<html>nginx</html>")) }, 502, "RELAY_ADMIN_UNREACHABLE"},
		"答空的":    {func(w http.ResponseWriter, r *http.Request) {}, 502, "RELAY_ADMIN_UNREACHABLE"},
		"答超大的": {func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"x":"` + strings.Repeat("a", 2<<20) + `"}`))
		}, 502, "RELAY_ADMIN_UNREACHABLE"},
		"答 302": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://example.com/", http.StatusFound)
		}, 502, "RELAY_ADMIN_UNREACHABLE"},
		"答 503": {func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"code":"X","message":"y"}`))
		}, 502, "RELAY_ADMIN_UNREACHABLE"},
		"答 404 但不是管理接口的格式": {func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }, 502, "RELAY_ADMIN_UNREACHABLE"},
		"答 429": {func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"code":"RATE_LIMITED","message":"管理操作太频繁，请稍后再试"}`))
		}, 429, "RATE_LIMITED"},
		"答 400": {func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"code":"BAD_REQUEST","message":"参数无效"}`))
		}, 400, "BAD_REQUEST"},
		"答 500": {func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"code":"INTERNAL","message":"` + strings.Repeat("长", 2000) + `"}`))
		}, 500, "INTERNAL"},
	}
	for name, c := range cases {
		up := newUpstream(t, c.h)
		e.store.cfg.Addr = up.addr()
		code, m, raw := e.do(t, "GET", "/relay-admin/overview", "")
		if code != c.status || m["code"] != c.code {
			t.Errorf("%s: %d %.200s，期望 %d %s", name, code, raw, c.status, c.code)
		}
		if msg, _ := m["message"].(string); len([]rune(msg)) > 320 {
			t.Errorf("%s: 上游的说明没有截短（%d 个字符）", name, len([]rune(msg)))
		}
		if name == "答 429" && m["message"] != "管理操作太频繁，请稍后再试" {
			t.Errorf("上游的说明应原样带回: %v", m)
		}
		if name == "答 302" && len(up.requests()) != 1 {
			t.Errorf("不该跟着重定向走")
		}
	}

	// 接受连接但从不应答：到时间就放弃。
	hang, _ := net.Listen("tcp", "127.0.0.1:0")
	defer func() { _ = hang.Close() }()
	go func() {
		for {
			c, err := hang.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
		}
	}()
	e.store.cfg.Addr = hang.Addr().String()
	e.ra.timeout = 300 * time.Millisecond
	start := time.Now()
	e.expect(t, "GET", "/relay-admin/overview", 502, "RELAY_ADMIN_UNREACHABLE")
	if d := time.Since(start); d < 250*time.Millisecond || d > 3*time.Second {
		t.Fatalf("不应答的管理端口等了 %v", d)
	}
	// 拨号本身卡住也受同一个期限管。
	e.ra.dial = func(ctx context.Context, nodeID, addr string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	start = time.Now()
	e.expect(t, "GET", "/relay-admin/overview", 502, "RELAY_ADMIN_UNREACHABLE")
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("拨号卡住时等了 %v", d)
	}
}

// 默认的期限是 15 秒。
func TestRelayAdminDefaultTimeout(t *testing.T) {
	if relayAdminTimeout != 15*time.Second {
		t.Fatalf("管理请求的期限是 %v，应为 15 秒", relayAdminTimeout)
	}
	if relayAdminBodyLimit != 1<<20 {
		t.Fatalf("管理应答的上限是 %d，应为 1 MiB", relayAdminBodyLimit)
	}
}

// 『管理操作的本机记录』
func TestRelayAdminLocalLog(t *testing.T) {
	e := newRAEnv(t)
	if _, _, err := e.relay.AddUser("alice@example.com", ""); err != nil {
		t.Fatal(err)
	}
	logged := func() string { return e.logs.String() }

	// 查询不记。
	e.expect(t, "GET", "/relay-admin/overview", 200, "")
	e.expect(t, "GET", "/relay-admin/users", 200, "")
	e.expect(t, "GET", "/relay-admin/config", 200, "")
	if logged() != "" {
		t.Fatalf("查询被记了日志:\n%s", logged())
	}
	// 操作：成功的和失败的都记，写明操作、目标和结果。
	e.expect(t, "POST", "/relay-admin/users/alice@example.com/disable", 200, "")
	e.expect(t, "POST", "/relay-admin/relays/ffffffffffffffff/close", 404, "NOT_FOUND")
	e.expect(t, "POST", "/relay-admin/users/alice@example.com/enable", 200, "")
	e.expect(t, "POST", "/relay-admin/users/shared/kick", 200, "")
	out := logged()
	for _, want := range []string{"action=user.disable", "target=alice@example.com", "result=ok", "action=relay.close", "target=ffffffffffffffff", "result=NOT_FOUND", "action=user.enable", "action=user.kick", "target=shared"} {
		if !strings.Contains(out, want) {
			t.Errorf("连接日志里没有 %s:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "Relay 管理操作"); n != 4 {
		t.Errorf("4 次操作记了 %d 条", n)
	}
	// 保存和退出登录各记一条。
	body := `{"node":"n-laptop00001","addr":"` + e.up.addr() + `","token":"` + raAdminToken + `"}`
	if code, _, raw := e.do(t, "PUT", "/relay-admin/config", body); code != 200 {
		t.Fatalf("保存: %d %s", code, raw)
	}
	e.expect(t, "DELETE", "/relay-admin/config/token", 200, "")
	out = logged()
	if !strings.Contains(out, "已保存 Relay 管理连接的设置") || !strings.Contains(out, "已删除保险库里的 Relay 管理令牌") {
		t.Errorf("保存和退出登录没有记:\n%s", out)
	}
	if strings.Contains(out, raAdminToken) || strings.Contains(out, raAdminToken[6:20]) {
		t.Fatalf("日志里有管理令牌:\n%s", out)
	}
}

// 『经出口节点访问管理端口』：管理端口只在"Relay 那台机器"的回环地址上，
// 管理员的 Agent 经真实的隧道让那台机器上的出口节点去拨。
func TestRelayAdminThroughTunnel(t *testing.T) {
	// 中继用的 Relay 和被管理的 Relay 是同一个进程。
	rs := relay.New(relay.Config{Token: raRelayToken, AdminToken: raAdminToken}, raQuiet)
	relaySrv := httptest.NewServer(rs.Handler())
	t.Cleanup(relaySrv.Close)
	adminSrv := httptest.NewServer(rs.AdminHandler()) // 监听 127.0.0.1
	t.Cleanup(adminSrv.Close)

	signer := func() ssh.Signer {
		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		s, _ := ssh.NewSignerFromKey(priv)
		return s
	}
	host, key := signer(), signer()
	cfg := tunnel.RelayConfig{URL: "ws" + strings.TrimPrefix(relaySrv.URL, "http"), Token: raRelayToken}
	exit := &tunnel.Exit{NodeID: "n-relayhost01", Relay: cfg, HostKey: host, TunnelPub: key.PublicKey(), Version: "t", Log: raQuiet}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go exit.Run(ctx)
	dialer := &tunnel.Dialer{
		Transport: tunnel.RelayTransport(func() tunnel.RelayConfig { return cfg }),
		TunnelKey: func() (ssh.Signer, error) { return key, nil },
		NodeKey:   func(string) (ssh.PublicKey, bool) { return host.PublicKey(), true },
	}
	t.Cleanup(dialer.Close)
	for i := 0; !exit.Status().Connected; i++ {
		if i > 200 {
			t.Fatal("出口节点没有上线")
		}
		time.Sleep(25 * time.Millisecond)
	}

	e := newRAEnv(t)
	e.store.cfg = node.RelayAdmin{Node: "n-relayhost01", Addr: strings.TrimPrefix(adminSrv.URL, "http://"), Token: raAdminToken}
	var viaTunnel, direct int
	e.ra.dial = func(ctx context.Context, nodeID, addr string) (net.Conn, error) {
		return dialRelayAdmin(ctx, "n-laptop00001", nodeID, addr,
			func(ctx context.Context, nodeID, addr string) (net.Conn, error) {
				viaTunnel++
				return dialer.Dial(ctx, nodeID, addr)
			},
			func(ctx context.Context, addr string, _ time.Duration) (net.Conn, error) {
				direct++
				var d net.Dialer
				return d.DialContext(ctx, "tcp", addr)
			})
	}
	m := e.expect(t, "GET", "/relay-admin/overview", 200, "")
	// 概览里看得到那台出口节点自己，以及这次请求用的那条隧道。
	if m["nodesOnline"] != 1.0 || m["relays"].(map[string]any)["active"] != 1.0 {
		t.Fatalf("经隧道取到的概览: %v", m)
	}
	if viaTunnel != 1 || direct != 0 {
		t.Fatalf("节点不是本机时应经隧道: 隧道 %d 次，直连 %d 次", viaTunnel, direct)
	}
	// 连着请求几次：隧道复用，Relay 上仍然只有一条中转。
	for i := 0; i < 3; i++ {
		e.expect(t, "GET", "/relay-admin/users", 200, "")
	}
	if got := e.expect(t, "GET", "/relay-admin/relays", 200, ""); got["total"] != 1.0 {
		t.Fatalf("几次管理请求应复用同一条隧道: %v", got["total"])
	}

	// 节点就是本机：直接拨，不经隧道。
	viaTunnel, direct = 0, 0
	e.ra.dial = func(ctx context.Context, nodeID, addr string) (net.Conn, error) {
		return dialRelayAdmin(ctx, "n-relayhost01", nodeID, addr,
			func(ctx context.Context, nodeID, addr string) (net.Conn, error) {
				viaTunnel++
				return dialer.Dial(ctx, nodeID, addr)
			},
			func(ctx context.Context, addr string, _ time.Duration) (net.Conn, error) {
				direct++
				var d net.Dialer
				return d.DialContext(ctx, "tcp", addr)
			})
	}
	e.expect(t, "GET", "/relay-admin/overview", 200, "")
	if viaTunnel != 0 || direct != 1 {
		t.Fatalf("节点是本机时应直接拨: 隧道 %d 次，直连 %d 次", viaTunnel, direct)
	}

	// 那台节点连不上目标：经隧道带回来的是 RELAY_ADMIN_UNREACHABLE。
	e.ra.dial = func(ctx context.Context, nodeID, addr string) (net.Conn, error) {
		return dialer.Dial(ctx, nodeID, addr)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	e.store.cfg.Addr = ln.Addr().String()
	_ = ln.Close()
	e.expect(t, "GET", "/relay-admin/overview", 502, "RELAY_ADMIN_UNREACHABLE")
	// 设置里的节点不在线。
	e.store.cfg.Node = "n-gone0000001"
	if _, _, raw := e.do(t, "GET", "/relay-admin/overview", ""); !strings.Contains(raw, "NODE_OFFLINE") {
		t.Fatalf("节点不在线: %s", raw)
	}
}
