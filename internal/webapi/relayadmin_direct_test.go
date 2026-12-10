package webapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/relaypin"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// 经 Relay 地址的管理连接（add-relay-admin-public-path）。

// dmStore 在 memStore 之外还有经 Relay 地址的设置和此刻的 Relay 设置。
type dmStore struct {
	*memStore
	direct   *node.RelayAdminDirect
	relayCfg tunnel.RelayConfig
}

func (d *dmStore) LoadDirect() (*node.RelayAdminDirect, tunnel.RelayConfig, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.locked {
		return nil, tunnel.RelayConfig{}, vault.ErrLocked
	}
	var cp *node.RelayAdminDirect
	if d.direct != nil {
		c := *d.direct
		cp = &c
	}
	return cp, d.relayCfg, nil
}

func (d *dmStore) SaveVia(_ context.Context, cfg node.RelayAdmin, direct *node.RelayAdminDirect) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.locked {
		return vault.ErrLocked
	}
	d.cfg = cfg
	d.direct = nil
	if direct != nil {
		c := *direct
		d.direct = &c
	}
	d.saves++
	return nil
}

func (d *dmStore) getDirect() *node.RelayAdminDirect {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.direct == nil {
		return nil
	}
	c := *d.direct
	return &c
}

func (d *dmStore) setRelay(rc tunnel.RelayConfig) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.relayCfg = rc
}

// tlsUp 是一个开了 TLS 的"Relay 地址"，记下收到的每个请求（路径是剥掉前缀之前的）。
type tlsUp struct {
	ts       *httptest.Server
	pin, url string
	mu       sync.Mutex
	seen     []*http.Request
}

func newTLSUp(t *testing.T, h http.Handler) *tlsUp { t.Helper(); return startTLSUp(t, h, false) }

// newTLSUpH2 和 newTLSUp 一样，但协商 HTTP/2（真实的 TLS Relay 和 Cloudflare 一般走 h2）。
func newTLSUpH2(t *testing.T, h http.Handler) *tlsUp { t.Helper(); return startTLSUp(t, h, true) }

func startTLSUp(t *testing.T, h http.Handler, h2 bool) *tlsUp {
	t.Helper()
	u := &tlsUp{}
	u.ts = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.seen = append(u.seen, r.Clone(context.Background()))
		u.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	// 每个都用一张新生成的证书：httptest 自带的那张是共用的，指纹都一样。
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	u.ts.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	u.ts.EnableHTTP2 = h2
	u.ts.StartTLS()
	t.Cleanup(u.ts.Close)
	u.pin = relaypin.OfCert(u.ts.Certificate())
	u.url = "wss://" + strings.TrimPrefix(u.ts.URL, "https://")
	return u
}

func (u *tlsUp) requests() []*http.Request {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]*http.Request(nil), u.seen...)
}

// insecureGet 不经 Agent 直接请求 Relay 地址（模拟用 curl 的人）。
func (u *tlsUp) insecureGet(t *testing.T, path, token string) int {
	t.Helper()
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr}
	req, _ := http.NewRequest(http.MethodGet, u.ts.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// newDMEnv 是经 Relay 地址的测试环境：Relay 在中继端口上开了管理接口（AdminOnRelayPort 由 cfg 决定），
// 中继端口开了 TLS，本账号没有任何出口节点在线。管理连接还没有经 Relay 地址保存过。
func newDMEnv(t *testing.T, cfg relay.Config) (*raEnv, *dmStore, *tlsUp) {
	t.Helper()
	e := newRAEnv(t)
	cfg.Token, cfg.AdminToken, cfg.AdminOpBurst = raRelayToken, raAdminToken, 1000
	e.relay = relay.New(cfg, raQuiet)
	up := newTLSUp(t, e.relay.Handler())
	ds := &dmStore{memStore: e.store, relayCfg: tunnel.RelayConfig{URL: up.url, Token: raRelayToken, Pin: up.pin}}
	e.ra.store, e.ra.direct = ds, ds
	e.ra.dial = func(context.Context, string, string) (net.Conn, error) { return nil, tunnel.ErrNodeOffline }
	return e, ds, up
}

// saveDirect 直接写入经 Relay 地址保存过的设置。
func saveDirect(ds *dmStore, url, pin string) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	ds.direct = &node.RelayAdminDirect{URL: url, Pin: pin, Token: raAdminToken}
	ds.cfg.Token = ""
}

const directBody = `{"via":"relay","token":"` + raAdminToken + `"}`

// 『经 Relay 地址的管理连接设置』的"经 Relay 地址保存"，以及修改后的『Agent 保存的管理连接设置』
// 在两种方式之间的切换。
func TestRelayAdminDirectSave(t *testing.T) {
	e, ds, up := newDMEnv(t, relay.Config{AdminOnRelayPort: true})

	// 旧设置没有 via：按经出口节点。
	if m := e.expect(t, "GET", "/relay-admin/config", 200, ""); m["via"] != "node" || m["node"] != "n-relayhost01" || m["tokenSet"] != true {
		t.Fatalf("旧设置: %v", m)
	}
	if code, _, raw := e.do(t, "PUT", "/relay-admin/config", directBody); code != 200 || strings.Contains(raw, raAdminToken) {
		t.Fatalf("经 Relay 地址保存: %d %s", code, raw)
	}
	m := e.expect(t, "GET", "/relay-admin/config", 200, "")
	if m["via"] != "relay" || m["tokenSet"] != true || m["node"] != "n-relayhost01" || m["relayChanged"] != false {
		t.Fatalf("读回: %v", m)
	}
	// 连同此刻 Relay 设置里的地址和指纹一起保存；节点方式的令牌删掉，节点和地址留着。
	if d := ds.getDirect(); d == nil || d.URL != up.url || d.Pin != up.pin || d.Token != raAdminToken {
		t.Fatalf("保存的内容: %+v", d)
	}
	if c := ds.get(); c.Token != "" || c.Node != "n-relayhost01" || c.Addr == "" {
		t.Fatalf("节点方式的设置: %+v", c)
	}
	// 中继端口上收到的保存前的验证请求带管理令牌。
	if r := up.requests(); len(r) != 1 || r[0].URL.Path != "/admin/v1/overview" || r[0].Header.Get("Authorization") != "Bearer "+raAdminToken {
		t.Fatalf("保存前的验证请求: %v", r)
	}
	e.expect(t, "GET", "/relay-admin/overview", 200, "")
	// 同样的方式、令牌为 null：沿用。
	if code, _, raw := e.do(t, "PUT", "/relay-admin/config", `{"via":"relay","token":null}`); code != 200 {
		t.Fatalf("不改令牌: %d %s", code, raw)
	}
	// 退出登录：删掉令牌，地址和指纹留着，via 仍是 relay。
	e.expect(t, "DELETE", "/relay-admin/config/token", 200, "")
	if d := ds.getDirect(); d == nil || d.Token != "" || d.URL != up.url {
		t.Fatalf("退出登录之后: %+v", d)
	}
	if m := e.expect(t, "GET", "/relay-admin/config", 200, ""); m["via"] != "relay" || m["tokenSet"] != false {
		t.Fatalf("退出登录之后读回: %v", m)
	}
	e.expect(t, "GET", "/relay-admin/overview", 409, "RELAY_ADMIN_NOT_CONFIGURED")

	// 切回经出口节点：删掉 relayAdminDirect。
	e.ra.dial = func(ctx context.Context, _, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
	body := `{"via":"node","node":"n-relayhost01","addr":"` + e.up.addr() + `","token":"` + raAdminToken + `"}`
	if code, _, raw := e.do(t, "PUT", "/relay-admin/config", body); code != 200 {
		t.Fatalf("切回经出口节点: %d %s", code, raw)
	}
	if ds.getDirect() != nil || ds.get().Token != raAdminToken {
		t.Fatalf("切回之后: %+v %+v", ds.getDirect(), ds.get())
	}
	if m := e.expect(t, "GET", "/relay-admin/config", 200, ""); m["via"] != "node" || m["tokenSet"] != true {
		t.Fatalf("切回之后读回: %v", m)
	}
	// 保险库锁着。
	ds.locked = true
	e.expect(t, "GET", "/relay-admin/config", 423, "VAULT_LOCKED")
	if code, m, _ := e.do(t, "PUT", "/relay-admin/config", directBody); code != 423 || m["code"] != "VAULT_LOCKED" {
		t.Fatalf("锁着时保存: %d %v", code, m)
	}
}

// 『经 Relay 地址的管理连接设置』的"经 Relay 地址的设置无效"：都是 400，Relay 没有收到请求。
func TestRelayAdminDirectInvalid(t *testing.T) {
	e, ds, up := newDMEnv(t, relay.Config{AdminOnRelayPort: true})
	for name, c := range map[string]struct {
		relayURL, body string
	}{
		"ws 地址":       {"ws://192.0.2.10:8080", directBody},
		"没有 Relay 地址": {"", directBody},
		"令牌 20 个字符":   {up.url, `{"via":"relay","token":"` + strings.Repeat("x", 20) + `"}`},
		"令牌 31 个字符":   {up.url, `{"via":"relay","token":"` + strings.Repeat("x", 31) + `"}`},
		"第一次就不给令牌":    {up.url, `{"via":"relay","token":null}`},
		"不认识的方式":      {up.url, `{"via":"tailscale","token":"` + raAdminToken + `"}`},
	} {
		ds.setRelay(tunnel.RelayConfig{URL: c.relayURL, Token: raRelayToken, Pin: up.pin})
		if code, m, _ := e.do(t, "PUT", "/relay-admin/config", c.body); code != 400 || m["code"] != "BAD_REQUEST" {
			t.Errorf("%s: %d %v", name, code, m)
		}
	}
	if n := len(up.requests()); n != 0 || ds.saves != 0 {
		t.Fatalf("无效的设置不该发请求或保存: %d %d", n, ds.saves)
	}
}

// 修改后的『管理令牌只发给验证过的地址』的"换了节点或地址要重新填写令牌"：via 换了而令牌为 null。
func TestRelayAdminDirectSwitchNeedsToken(t *testing.T) {
	e, ds, up := newDMEnv(t, relay.Config{AdminOnRelayPort: true})
	// 经出口节点保存着令牌，换成经 Relay 地址而不给令牌。
	if code, m, _ := e.do(t, "PUT", "/relay-admin/config", `{"via":"relay","token":null}`); code != 400 || m["code"] != "BAD_REQUEST" {
		t.Fatalf("节点 → Relay 地址: %d %v", code, m)
	}
	if len(up.requests()) != 0 || ds.getDirect() != nil || ds.get().Token != raAdminToken {
		t.Fatal("新的目标不该收到请求，保存着的设置不该变")
	}
	// 经 Relay 地址保存着令牌，节点方式里也还残留着一个令牌（旧版 Agent 写的），换回节点而不给令牌。
	saveDirect(ds, up.url, up.pin)
	ds.mu.Lock()
	ds.cfg.Token = raAdminToken
	ds.mu.Unlock()
	before := len(e.up.requests())
	body := `{"via":"node","node":"n-relayhost01","addr":"` + e.up.addr() + `","token":null}`
	if code, m, _ := e.do(t, "PUT", "/relay-admin/config", body); code != 400 || m["code"] != "BAD_REQUEST" {
		t.Fatalf("Relay 地址 → 节点: %d %v", code, m)
	}
	if len(e.up.requests()) != before || ds.getDirect() == nil {
		t.Fatal("新的目标不该收到请求，保存着的设置不该变")
	}
	// 没有 via 的旧写法按经出口节点：同样要令牌。
	if code, _, _ := e.do(t, "PUT", "/relay-admin/config", `{"node":"n-relayhost01","addr":"`+e.up.addr()+`","token":null}`); code != 400 {
		t.Fatalf("旧写法: %d", code)
	}
}

// 『经 Relay 地址访问管理接口』的"不需要 Relay 旁边的节点""请求里没有中继令牌"。
func TestRelayAdminDirectRequests(t *testing.T) {
	e, ds, up := newDMEnv(t, relay.Config{AdminOnRelayPort: true})
	ds.setRelay(tunnel.RelayConfig{URL: up.url, Token: raRelayToken, Pin: up.pin,
		Headers: map[string]string{"CF-Access-Client-Id": "id.access", "authorization": "Bearer " + raRelayToken}, User: "x@example.com"})
	saveDirect(ds, up.url, up.pin)
	if _, _, err := e.relay.AddUser("alice@example.com", ""); err != nil {
		t.Fatal(err)
	}
	// 没有任何出口节点在线（dial 一律 NODE_OFFLINE）。
	ov := e.expect(t, "GET", "/relay-admin/overview", 200, "")
	if ov["users"] == nil || ov["relays"] == nil {
		t.Fatalf("概览: %v", ov)
	}
	users := e.expect(t, "GET", "/relay-admin/users?q=alice", 200, "")
	if users["total"] != 1.0 {
		t.Fatalf("用户列表: %v", users)
	}
	reqs := up.requests()
	if len(reqs) != 2 {
		t.Fatalf("收到 %d 个请求", len(reqs))
	}
	last := reqs[1]
	if last.URL.Path != "/admin/v1/users" || last.URL.RawQuery != "q=alice" {
		t.Fatalf("路径: %s?%s", last.URL.Path, last.URL.RawQuery)
	}
	if last.Header.Get("CF-Access-Client-Id") != "id.access" || last.Header.Get("Authorization") != "Bearer "+raAdminToken ||
		last.Header.Get(relay.HeaderUser) != relay.EncodeUser("admin@example.com") {
		t.Fatalf("请求头: %v", last.Header)
	}
	for _, r := range reqs {
		if strings.Contains(r.URL.String(), raRelayToken) || strings.Contains(r.RequestURI, raRelayToken) {
			t.Fatalf("URL 里有中继令牌: %s", r.RequestURI)
		}
		for k, vs := range r.Header {
			for _, v := range vs {
				if strings.Contains(v, raRelayToken) {
					t.Fatalf("请求头 %s 里有中继令牌", k)
				}
			}
		}
		if r.Header.Get(relay.HeaderProto) != "" || r.Header.Get(relay.HeaderNode) != "" {
			t.Fatalf("不该带中继协议的请求头: %v", r.Header)
		}
	}
	// 操作同样经 Relay 地址。
	if m := e.expect(t, "POST", "/relay-admin/users/alice@example.com/disable", 200, ""); m["closed"] == nil {
		t.Fatalf("停用: %v", m)
	}
	if !e.relay.ListUsers()[0].Disabled {
		t.Fatal("应已停用")
	}
}

// 『经 Relay 地址访问管理接口』的"地址带路径前缀"。
func TestRelayAdminDirectPathPrefix(t *testing.T) {
	e, ds, _ := newDMEnv(t, relay.Config{AdminOnRelayPort: true})
	up := newTLSUp(t, http.StripPrefix("/relay", e.relay.Handler()))
	ds.setRelay(tunnel.RelayConfig{URL: up.url + "/relay", Token: raRelayToken, Pin: up.pin})
	saveDirect(ds, up.url+"/relay", up.pin)
	e.expect(t, "GET", "/relay-admin/overview", 200, "")
	e.expect(t, "GET", "/relay-admin/users/alice@example.com", 404, "NOT_FOUND")
	r := up.requests()
	if len(r) != 2 || r[0].URL.Path != "/relay/admin/v1/overview" || r[1].URL.Path != "/relay/admin/v1/users/alice@example.com" {
		t.Fatalf("收到的路径: %v", r)
	}
}

// 『经 Relay 地址访问管理接口』的"证书指纹不对时不发令牌"和『经 Relay 地址时的错误』的证书不受信任。
func TestRelayAdminDirectCert(t *testing.T) {
	e, ds, up := newDMEnv(t, relay.Config{AdminOnRelayPort: true})
	other := newTLSUp(t, http.NotFoundHandler())
	// 设置里的指纹是另一张证书的（保存时就是这样，令牌绑定不变）。
	ds.setRelay(tunnel.RelayConfig{URL: up.url, Token: raRelayToken, Pin: other.pin})
	saveDirect(ds, up.url, other.pin)
	m := e.expect(t, "GET", "/relay-admin/overview", 502, "RELAY_CERT_MISMATCH")
	if m["pin"] != up.pin {
		t.Fatalf("应带上 Relay 此刻证书的指纹: %v", m)
	}
	if n := len(up.requests()); n != 0 {
		t.Fatalf("Relay 不该收到请求: %d", n)
	}
	// 没有固定指纹、证书又不受系统信任。
	ds.setRelay(tunnel.RelayConfig{URL: up.url, Token: raRelayToken})
	saveDirect(ds, up.url, "")
	e.expect(t, "GET", "/relay-admin/overview", 502, "RELAY_CERT_UNTRUSTED")
	if n := len(up.requests()); n != 0 {
		t.Fatalf("Relay 不该收到请求: %d", n)
	}
	// 保存时也一样：证书不对时不保存。
	ds.setRelay(tunnel.RelayConfig{URL: up.url, Token: raRelayToken, Pin: other.pin})
	ds.mu.Lock()
	ds.direct = nil
	ds.mu.Unlock()
	if code, m, _ := e.do(t, "PUT", "/relay-admin/config", directBody); code != 502 || m["code"] != "RELAY_CERT_MISMATCH" || ds.getDirect() != nil {
		t.Fatalf("证书不对时保存: %d %v", code, m)
	}
}

// 『管理令牌只发给验证过的地址』的"Relay 地址变了之后不再发令牌""证书指纹变了之后不再发令牌"。
func TestRelayAdminDirectBinding(t *testing.T) {
	e, ds, up := newDMEnv(t, relay.Config{AdminOnRelayPort: true})
	saveDirect(ds, up.url, up.pin)
	e.expect(t, "GET", "/relay-admin/overview", 200, "")
	before := len(up.requests())

	other := newTLSUp(t, e.relay.Handler())
	ds.setRelay(tunnel.RelayConfig{URL: other.url, Token: raRelayToken, Pin: other.pin})
	m := e.expect(t, "GET", "/relay-admin/overview", 409, "RELAY_ADMIN_NOT_CONFIGURED")
	if m["reason"] != "relay_changed" || !strings.Contains(m["message"].(string), "重新填写") {
		t.Fatalf("地址变了: %v", m)
	}
	e.expect(t, "POST", "/relay-admin/users/shared/kick", 409, "RELAY_ADMIN_NOT_CONFIGURED")
	if n := len(other.requests()); n != 0 {
		t.Fatalf("新地址不该收到请求: %d", n)
	}
	if m := e.expect(t, "GET", "/relay-admin/config", 200, ""); m["via"] != "relay" || m["relayChanged"] != true {
		t.Fatalf("设置里应写明 Relay 变了: %v", m)
	}
	// 地址没变、指纹换了。
	ds.setRelay(tunnel.RelayConfig{URL: up.url, Token: raRelayToken, Pin: other.pin})
	e.expect(t, "GET", "/relay-admin/overview", 409, "RELAY_ADMIN_NOT_CONFIGURED")
	if n := len(up.requests()); n != before {
		t.Fatalf("Relay 不该收到请求: %d", n-before)
	}
	// Relay 地址后来变成了 ws://（即使地址恰好和保存时相同也不发）。
	ds.setRelay(tunnel.RelayConfig{URL: "ws://" + strings.TrimPrefix(up.url, "wss://"), Token: raRelayToken})
	saveDirect(ds, "ws://"+strings.TrimPrefix(up.url, "wss://"), "")
	e.expect(t, "GET", "/relay-admin/overview", 409, "RELAY_ADMIN_NOT_CONFIGURED")
	// 换了之后重新填写令牌就能用。
	ds.setRelay(tunnel.RelayConfig{URL: other.url, Token: raRelayToken, Pin: other.pin})
	if code, _, raw := e.do(t, "PUT", "/relay-admin/config", directBody); code != 200 {
		t.Fatalf("重新填写: %d %s", code, raw)
	}
	e.expect(t, "GET", "/relay-admin/overview", 200, "")
}

// 『经 Relay 地址时的错误』的 3 个 Scenario，以及经 Relay 地址时的『转交失败时的错误』『操作结果未知』。
func TestRelayAdminDirectErrors(t *testing.T) {
	// Relay 没有在中继端口上开管理接口：普通的 404。
	e, ds, up := newDMEnv(t, relay.Config{})
	saveDirect(ds, up.url, up.pin)
	e.expect(t, "GET", "/relay-admin/overview", 502, "RELAY_ADMIN_NOT_ENABLED")
	ds.mu.Lock()
	ds.direct = nil
	ds.mu.Unlock()
	if code, m, _ := e.do(t, "PUT", "/relay-admin/config", directBody); code != 502 || m["code"] != "RELAY_ADMIN_NOT_ENABLED" || ds.getDirect() != nil {
		t.Fatalf("没开时保存: %d %v", code, m)
	}

	// 各种不像管理接口的应答。
	hang := make(chan struct{})
	// 在各个测试服务器关闭（t.Cleanup）之前放开挂着的处理器，Close 不必等它们。
	defer close(hang)
	cases := map[string]struct {
		h      http.HandlerFunc
		status int
		code   string
	}{
		"Cloudflare Access 的 403 页面": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(403)
			_, _ = io.WriteString(w, "<html>Forbidden</html>")
		}, 502, "RELAY_ADMIN_UNREACHABLE"},
		"200 的 HTML": {func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "<html></html>") }, 502, "RELAY_ADMIN_UNREACHABLE"},
		"401": {func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"code":"UNAUTHORIZED","message":"x"}`)
		}, 502, "RELAY_ADMIN_UNAUTHORIZED"},
		"429": {func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"code":"RATE_LIMITED","message":"x"}`)
		}, 429, "RATE_LIMITED"},
		"带码的 404": {func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"code":"NOT_FOUND","message":"x"}`)
		}, 404, "NOT_FOUND"},
		"重定向": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://login.example.com/", http.StatusFound)
		}, 502, "RELAY_ADMIN_UNREACHABLE"},
		"应答太大": {func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"x":"`+strings.Repeat("a", relayAdminBodyLimit)+`"}`)
		}, 502, "RELAY_ADMIN_UNREACHABLE"},
		"从不应答": {func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-hang:
			}
		}, 502, "RELAY_ADMIN_UNREACHABLE"},
	}
	e.ra.timeout = 500 * time.Millisecond
	for name, c := range cases {
		u := newTLSUp(t, c.h)
		ds.setRelay(tunnel.RelayConfig{URL: u.url, Token: raRelayToken, Pin: u.pin})
		saveDirect(ds, u.url, u.pin)
		if got, m, raw := e.do(t, "GET", "/relay-admin/overview", ""); got != c.status || m["code"] != c.code {
			t.Errorf("%s: %d %s，期望 %d %s", name, got, raw, c.status, c.code)
		}
	}
	// 地址上没有任何服务。
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := "wss://" + ln.Addr().String()
	_ = ln.Close()
	ds.setRelay(tunnel.RelayConfig{URL: dead, Token: raRelayToken, Pin: up.pin})
	saveDirect(ds, dead, up.pin)
	e.expect(t, "GET", "/relay-admin/overview", 502, "RELAY_ADMIN_UNREACHABLE")

	// 操作发出去之后连接断开：结果未知。
	cut := newTLSUp(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = c.Close()
		}
	}))
	ds.setRelay(tunnel.RelayConfig{URL: cut.url, Token: raRelayToken, Pin: cut.pin})
	saveDirect(ds, cut.url, cut.pin)
	e.expect(t, "POST", "/relay-admin/users/shared/kick", 502, "RELAY_ADMIN_RESULT_UNKNOWN")
	e.expect(t, "GET", "/relay-admin/overview", 502, "RELAY_ADMIN_UNREACHABLE")
}

// HTTP/2 下操作发出去之后超时：结果未知。h2 的写请求在另一个协程里，
// "请求已经写出"的标记要能被安全地读到（审查发现：用普通的 bool 时 -race 报竞争）。
func TestRelayAdminDirectH2Timeout(t *testing.T) {
	e, ds, _ := newDMEnv(t, relay.Config{AdminOnRelayPort: true})
	hang := make(chan struct{})
	defer close(hang)
	up := newTLSUpH2(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-hang:
		}
	}))
	ds.setRelay(tunnel.RelayConfig{URL: up.url, Token: raRelayToken, Pin: up.pin})
	saveDirect(ds, up.url, up.pin)
	e.ra.timeout = 300 * time.Millisecond
	for range 5 {
		e.expect(t, "POST", "/relay-admin/users/shared/kick", 502, "RELAY_ADMIN_RESULT_UNKNOWN")
	}
	if rs := up.requests(); len(rs) == 0 || rs[0].ProtoMajor != 2 {
		t.Fatalf("没有走 HTTP/2: %d 个请求", len(rs))
	}
}

// 『经 Relay 地址时的错误』的"中继端口的限流带回"：Relay 对这个来源限流了。
func TestRelayAdminDirectRateLimited(t *testing.T) {
	e, ds, up := newDMEnv(t, relay.Config{AdminOnRelayPort: true})
	saveDirect(ds, up.url, up.pin)
	for i := 0; i < 10; i++ {
		if code := up.insecureGet(t, "/admin/v1/overview", "wrong-token"); code != 401 {
			t.Fatalf("第 %d 次: %d", i+1, code)
		}
	}
	e.expect(t, "GET", "/relay-admin/overview", 429, "RATE_LIMITED")
}

// 经 Relay 地址时的『Agent 转交会话请求』：两个会话接口走同一条路。
func TestRelayAdminDirectSessions(t *testing.T) {
	e, ds, up := newDMEnv(t, relay.Config{AdminOnRelayPort: true})
	saveDirect(ds, up.url, up.pin)
	if m := e.expect(t, "GET", "/relay-admin/sessions", 200, ""); m["total"] != 0.0 {
		t.Fatalf("会话列表: %v", m)
	}
	e.expect(t, "POST", "/relay-admin/sessions/0123456789abcdef.1/close", 404, "NOT_FOUND")
	r := up.requests()
	if len(r) != 2 || r[0].URL.Path != "/admin/v1/sessions" || r[1].URL.Path != "/admin/v1/sessions/0123456789abcdef.1/close" || r[1].Method != http.MethodPost {
		t.Fatalf("收到的请求: %v", r)
	}
}

// 经 Relay 地址时的『管理操作的本机记录』：操作照样记，保存的记录写明方式和 Relay 地址，都不含令牌。
func TestRelayAdminDirectLocalLog(t *testing.T) {
	e, ds, up := newDMEnv(t, relay.Config{AdminOnRelayPort: true})
	if _, _, err := e.relay.AddUser("alice@example.com", ""); err != nil {
		t.Fatal(err)
	}
	if code, _, raw := e.do(t, "PUT", "/relay-admin/config", directBody); code != 200 {
		t.Fatalf("保存: %d %s", code, raw)
	}
	e.expect(t, "GET", "/relay-admin/overview", 200, "")
	e.expect(t, "POST", "/relay-admin/users/alice@example.com/disable", 200, "")
	e.expect(t, "POST", "/relay-admin/relays/ffffffffffffffff/close", 404, "NOT_FOUND")
	ds.setRelay(tunnel.RelayConfig{URL: "wss://other.example.com", Token: raRelayToken})
	e.expect(t, "POST", "/relay-admin/users/alice@example.com/enable", 409, "RELAY_ADMIN_NOT_CONFIGURED")
	e.expect(t, "DELETE", "/relay-admin/config/token", 200, "")
	out := e.logs.String()
	for _, want := range []string{"已保存 Relay 管理连接的设置", "via=relay", "relay=" + up.url,
		"action=user.disable", "target=alice@example.com", "result=ok", "action=relay.close", "result=NOT_FOUND",
		"action=user.enable", "result=RELAY_ADMIN_NOT_CONFIGURED", "已删除保险库里的 Relay 管理令牌"} {
		if !strings.Contains(out, want) {
			t.Errorf("连接日志里没有 %s:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "Relay 管理操作"); n != 3 {
		t.Errorf("3 次操作记了 %d 条:\n%s", n, out)
	}
	if strings.Contains(out, raAdminToken) || strings.Contains(out, raAdminToken[6:20]) || strings.Contains(out, raRelayToken) {
		t.Fatalf("日志里有令牌:\n%s", out)
	}
}

// Relay 地址里的用户信息（user:password@）不进连接日志：发出去的请求已经去掉了它，日志也一样（安全审查 SEC-06）。
func TestRelayAdminDirectLogRedactsURL(t *testing.T) {
	e, ds, up := newDMEnv(t, relay.Config{AdminOnRelayPort: true})
	withCreds := strings.Replace(up.url, "wss://", "wss://proxyuser:proxy-secret-pw@", 1)
	ds.setRelay(tunnel.RelayConfig{URL: withCreds, Token: raRelayToken, Pin: up.pin})
	if code, _, raw := e.do(t, "PUT", "/relay-admin/config", directBody); code != 200 {
		t.Fatalf("保存: %d %s", code, raw)
	}
	e.expect(t, "POST", "/relay-admin/users/shared/kick", 200, "")
	ds.setRelay(tunnel.RelayConfig{URL: withCreds + "/x", Token: raRelayToken, Pin: up.pin})
	e.do(t, "PUT", "/relay-admin/config", `{"via":"relay","token":"short"}`)
	out := e.logs.String()
	if strings.Contains(out, "proxy-secret-pw") {
		t.Fatalf("连接日志里有 Relay 地址中的密码:\n%s", out)
	}
	if !strings.Contains(out, "relay=") || !strings.Contains(out, strings.TrimPrefix(up.url, "wss://")) {
		t.Fatalf("连接日志里应有 Relay 的主机:\n%s", out)
	}
}
