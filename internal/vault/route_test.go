package vault

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/relay"
)

const relayTok = "tok-0123456789abcdef"

// relayFor 起一个中转到 upstream 的 Relay。
func relayFor(t *testing.T, upstream string) RelayRoute {
	t.Helper()
	s := relay.New(relay.Config{Token: relayTok, VaultUpstream: upstream}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	hs := httptest.NewServer(s.Handler())
	t.Cleanup(hs.Close)
	return RelayRoute{URL: hs.URL, Token: relayTok, Headers: map[string]string{"CF-Access-Client-Id": "x"}}
}

// closedAddr 返回一个此刻没人监听的本机地址。
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

type switches struct {
	mu  sync.Mutex
	via []string
}

func (s *switches) note(via string, cause error) {
	s.mu.Lock()
	s.via = append(s.via, via)
	s.mu.Unlock()
}

func (s *switches) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.via...)
}

func routed(t *testing.T, base, mode string, rr RelayRoute) (*Client, *switches) {
	t.Helper()
	shorten(t)
	c := direct(NewClient(base, "dev", "test"))
	c.Tuning = func() Tuning { return Tuning{Connect: 2 * time.Second, Request: 5 * time.Second} }
	sw := &switches{}
	c.SetRoute(func() string { return mode }, func() (RelayRoute, bool) { return rr, rr.Configured() }, sw.note)
	return c, sw
}

func fetch(c *Client, method, path string, body []byte) (int, string, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, c.BaseURL+path, rd)
	if err != nil {
		return 0, "", err
	}
	status, raw, err := c.do(req, 1<<20)
	return status, string(raw), err
}

// 直连不通时自动换到 Relay（反向代理），直连恢复后换回来。
func TestRouteFallbackAndBack(t *testing.T) {
	old := relaySticky
	relaySticky = 50 * time.Millisecond
	t.Cleanup(func() { relaySticky = old })

	var hits atomic.Int32
	var gotPath, gotAuth, gotToken atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotPath.Store(r.URL.Path + "?" + r.URL.RawQuery)
		gotAuth.Store(r.Header.Get("Authorization"))
		gotToken.Store(r.Header.Get(relay.HeaderToken))
		b, _ := io.ReadAll(r.Body)
		w.Write(append([]byte("relay:"), b...))
	}))
	defer up.Close()
	rr := relayFor(t, up.URL+"/vw")
	addr := closedAddr(t)
	c, sw := routed(t, "https://"+addr+"/vw", RouteAuto, rr)

	req, _ := http.NewRequest(http.MethodGet, c.BaseURL+"/api/sync?excludeDomains=true", nil)
	req.Header.Set("Authorization", "Bearer vw")
	status, raw, err := c.do(req, 1<<20)
	if err != nil || status != 200 || string(raw) != "relay:" {
		t.Fatalf("status=%d body=%q err=%v", status, raw, err)
	}
	// 保险库地址里的路径前缀由 Relay 的上游地址给，不重复。
	if p := gotPath.Load(); p != "/vw/api/sync?excludeDomains=true" {
		t.Errorf("上游收到的路径 %q", p)
	}
	if gotAuth.Load() != "Bearer vw" || gotToken.Load() != "" {
		t.Errorf("auth=%q token=%q", gotAuth.Load(), gotToken.Load())
	}
	if c.Via() != ViaRelay {
		t.Fatalf("via=%q", c.Via())
	}
	// 还没发出去的写请求可以换线路，请求体要完整。
	if _, body, err := fetch(c, http.MethodPost, "/api/ciphers", []byte(`{"a":1}`)); err != nil || body != `relay:{"a":1}` {
		t.Fatalf("body=%q err=%v", body, err)
	}

	// 直连恢复：粘滞期过了之后，下一个请求触发探测，通了就换回去。
	var directHits atomic.Int32
	srv := tlsOn(t, addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.Write([]byte("direct"))
	}))
	trust(c, srv)
	c.dialer.tls.ServerName = ""
	c.dialer.tls.InsecureSkipVerify = true
	time.Sleep(2 * relaySticky)
	deadline := time.Now().Add(5 * time.Second)
	for c.Via() != ViaDirect {
		if time.Now().After(deadline) {
			_, aerr := c.Alive(context.Background(), ViaDirect)
			t.Fatalf("直连恢复后没有换回去: %v", aerr)
		}
		if _, _, err := fetch(c, http.MethodGet, "/alive", nil); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	before := hits.Load()
	if _, body, err := fetch(c, http.MethodGet, "/alive", nil); err != nil || body != "direct" {
		t.Fatalf("body=%q err=%v", body, err)
	}
	if hits.Load() != before {
		t.Error("换回直连之后不该再经 Relay")
	}
	if got := sw.list(); len(got) != 2 || got[0] != ViaRelay || got[1] != ViaDirect {
		t.Errorf("线路切换的通知 %v", got)
	}
}

// 已经发出去的写请求不换线路重发；读请求可以。
func TestRouteDoesNotReplaySentWrites(t *testing.T) {
	var relayHits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relayHits.Add(1)
		w.Write([]byte("relay"))
	}))
	defer up.Close()
	rr := relayFor(t, up.URL)
	// 直连的服务收下请求就断开。
	srv := tlsOn(t, "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	}))
	c, _ := routed(t, srv.URL, RouteAuto, rr)
	trust(c, srv)

	_, _, err := fetch(c, http.MethodPut, "/api/ciphers/abc", []byte(`{"a":1}`))
	if err == nil || relayHits.Load() != 0 {
		t.Fatalf("写请求不该重发: err=%v relayHits=%d", err, relayHits.Load())
	}
	if !isUnavailable(err) {
		t.Errorf("应当算作连不上: %v", err)
	}
	if _, body, err := fetch(c, http.MethodGet, "/api/sync", nil); err != nil || body != "relay" {
		t.Fatalf("读请求应当换到 Relay: body=%q err=%v", body, err)
	}
	if _, body, err := fetch(c, http.MethodPost, "/identity/connect/token", []byte("x")); err != nil || body != "relay" {
		t.Fatalf("登录应当换到 Relay: body=%q err=%v", body, err)
	}
}

// 盲管道：TLS 在 Agent 和 Vaultwarden 之间，证书按保险库的主机名验。
func TestRoutePipe(t *testing.T) {
	srv := tlsOn(t, "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Write([]byte("tls:" + r.Host + r.URL.Path + ":" + string(b)))
	}))
	u, _ := url.Parse(srv.URL)
	rr := relayFor(t, "tcp://"+u.Host)
	// 保险库的地址从这台机器直连不通，只有 Relay 够得着上游。
	c, sw := routed(t, "https://example.com:"+closedPort(t), RouteAuto, rr)
	trust(c, srv)
	c.dialer.lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return nil, errors.New("解析不了")
	}
	c.route.hop.DialContext = (&net.Dialer{}).DialContext // Relay 是本机的测试服务，不走上面那个解析

	big := bytes.Repeat([]byte("x"), 200<<10)
	status, body, err := fetch(c, http.MethodPost, "/api/ciphers", big)
	if err != nil || status != 200 {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if want := "tls:example.com:" + closedPort2(c) + "/api/ciphers:" + string(big); body != want {
		t.Fatalf("应答不对，长度 %d", len(body))
	}
	if c.Via() != ViaRelay || len(sw.list()) != 1 {
		t.Fatalf("via=%q switches=%v", c.Via(), sw.list())
	}
	if kind, err := c.RelayKind(context.Background()); err != nil || kind != "pipe" {
		t.Fatalf("kind=%q err=%v", kind, err)
	}
	// 连接复用：第二个请求不用再握手。
	if _, _, err := fetch(c, http.MethodGet, "/alive", nil); err != nil {
		t.Fatal(err)
	}

	// 证书对不上主机名的不认：Relay 不能把流量引到别处。
	c2, _ := routed(t, "https://other.example:"+closedPort(t), RouteRelay, rr)
	trust(c2, srv)
	c2.dialer.tls.ServerName = ""
	c2.route.hop.DialContext = (&net.Dialer{}).DialContext
	var de *DialError
	if _, _, err := fetch(c2, http.MethodGet, "/alive", nil); !errors.As(err, &de) || de.Stage != StageTLS {
		t.Fatalf("证书不匹配应当握手失败: %v", err)
	}

	// 保险库地址是 http 的不能走盲管道。
	c3, _ := routed(t, "http://example.com:"+closedPort(t), RouteRelay, rr)
	c3.route.hop.DialContext = (&net.Dialer{}).DialContext
	var re *RelayError
	if _, _, err := fetch(c3, http.MethodGet, "/alive", nil); !errors.As(err, &re) || re.Code != "VAULT_NEEDS_TLS" {
		t.Fatalf("err=%v", err)
	}
}

func closedPort(t *testing.T) string {
	_, port, _ := net.SplitHostPort(closedAddr(t))
	return port
}

func closedPort2(c *Client) string {
	u, _ := url.Parse(c.BaseURL)
	return u.Port()
}

// 两条都不通、令牌不对、Relay 没开中转、只走某一条。
func TestRouteFailures(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/sync" {
			w.WriteHeader(http.StatusUnauthorized) // Vaultwarden 自己答的 401
			return
		}
		w.Write([]byte("ok"))
	}))
	rr := relayFor(t, up.URL)
	base := "https://" + closedAddr(t)

	// 上游答的 401 是应答，不是线路的错。
	c, _ := routed(t, base, RouteAuto, rr)
	if status, _, err := fetch(c, http.MethodGet, "/api/sync", nil); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("status=%d err=%v", status, err)
	}
	// 只直连：不换。
	c, _ = routed(t, base, RouteDirect, rr)
	if _, _, err := fetch(c, http.MethodGet, "/alive", nil); err == nil || c.Via() != ViaDirect {
		t.Fatalf("只直连时不该成功: err=%v via=%q", err, c.Via())
	}
	// 只经 Relay，单独探一条线路。
	c, _ = routed(t, base, RouteRelay, rr)
	if _, body, err := fetch(c, http.MethodGet, "/alive", nil); err != nil || body != "ok" {
		t.Fatalf("body=%q err=%v", body, err)
	}
	if _, err := c.Alive(context.Background(), ViaDirect); err == nil {
		t.Fatal("直连应当不通")
	}
	if _, err := c.Alive(context.Background(), ViaRelay); err != nil || c.Via() != ViaRelay {
		t.Fatalf("err=%v via=%q", err, c.Via())
	}
	// 没有 Relay 的信息。
	c, _ = routed(t, base, RouteRelay, RelayRoute{})
	var re *RelayError
	if _, _, err := fetch(c, http.MethodGet, "/alive", nil); !errors.As(err, &re) || re.Code != "RELAY_NOT_CONFIGURED" {
		t.Fatalf("err=%v", err)
	}
	// 令牌不对。
	bad := rr
	bad.Token = "wrong"
	c, _ = routed(t, base, RouteAuto, bad)
	_, _, err := fetch(c, http.MethodGet, "/alive", nil)
	var both *RouteError
	if !errors.As(err, &both) || !errors.As(both.Relay, &re) || re.Code != "UNAUTHORIZED" || !isUnavailable(err) {
		t.Fatalf("err=%v", err)
	}
	var de *DialError
	if !errors.As(err, &de) || de.Stage != StageConnect {
		t.Fatalf("离线原因应当按直连的错误来: %v", err)
	}
	// Relay 没开中转。
	off := relayFor(t, "")
	c, _ = routed(t, base, RouteRelay, off)
	if _, _, err := fetch(c, http.MethodGet, "/alive", nil); !errors.As(err, &re) || re.Code != "VAULT_RELAY_OFF" {
		t.Fatalf("err=%v", err)
	}
	// 上游挂了：两条都不通。
	up.Close()
	c, _ = routed(t, base, RouteAuto, rr)
	if _, _, err := fetch(c, http.MethodGet, "/alive", nil); !errors.As(err, &both) || !errors.As(both.Relay, &re) || re.Code != "VAULT_UPSTREAM_DOWN" {
		t.Fatalf("err=%v", err)
	}
	if got := describeOffline(err); got == "" {
		t.Fatal("离线原因为空")
	}
}

// 经 Relay 的两种走法都带上本机配置的邮箱（X-WebSSH-User）；没有邮箱时不带。
func TestRouteSendsUser(t *testing.T) {
	var mu sync.Mutex
	seen := map[string][]string{}
	record := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen[r.URL.Path] = r.Header.Values(relay.HeaderUser)
			mu.Unlock()
			next.ServeHTTP(w, r)
		})
	}
	got := func(path string) []string {
		mu.Lock()
		defer mu.Unlock()
		v, ok := seen[path]
		if !ok {
			t.Fatalf("没有见到 %s 的请求，见到的是 %v", path, seen)
		}
		return v
	}
	startRelay := func(upstream string) (RelayRoute, *relay.Server) {
		s := relay.New(relay.Config{Token: relayTok, VaultUpstream: upstream}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		_, token, err := s.AddUser("alice@example.com", "")
		if err != nil {
			t.Fatal(err)
		}
		hs := httptest.NewServer(record(s.Handler()))
		t.Cleanup(hs.Close)
		return RelayRoute{URL: hs.URL, Token: token, User: "alice@example.com"}, s
	}
	want := relay.EncodeUser("alice@example.com")

	// 反向代理。
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(relay.HeaderUser) != "" {
			t.Error("X-WebSSH-User 被带给了上游")
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer up.Close()
	rr, _ := startRelay(up.URL)
	c, _ := routed(t, "http://127.0.0.1:"+closedPort(t), RouteRelay, rr)
	c.route.hop.DialContext = (&net.Dialer{}).DialContext
	if status, body, err := fetch(c, http.MethodGet, "/alive", nil); err != nil || status != 200 || body != "ok" {
		t.Fatalf("反向代理: %d %q %v", status, body, err)
	}
	for _, p := range []string{"/v1/nodes", "/v1/vault/http/alive"} {
		if v := got(p); len(v) != 1 || v[0] != want {
			t.Errorf("%s 的 %s = %v", p, relay.HeaderUser, v)
		}
	}
	// 令牌属于别的邮箱：Relay 的拒绝原样带回来。
	wrong := rr
	wrong.User = "bob@example.com"
	c2, _ := routed(t, "http://127.0.0.1:"+closedPort(t), RouteRelay, wrong)
	c2.route.hop.DialContext = (&net.Dialer{}).DialContext
	var re *RelayError
	if _, _, err := fetch(c2, http.MethodGet, "/alive", nil); !errors.As(err, &re) || re.Code != "USER_MISMATCH" || !strings.Contains(re.Message, "另一个邮箱") {
		t.Fatalf("邮箱不一致: %v", err)
	}
	// 没有邮箱时不带。
	bare := rr
	bare.User = ""
	c3, _ := routed(t, "http://127.0.0.1:"+closedPort(t), RouteRelay, bare)
	c3.route.hop.DialContext = (&net.Dialer{}).DialContext
	if _, _, err := fetch(c3, http.MethodGet, "/alive", nil); err != nil {
		t.Fatal(err)
	}
	if v := got("/v1/vault/http/alive"); len(v) != 0 {
		t.Errorf("没有邮箱时不该带 %s: %v", relay.HeaderUser, v)
	}

	// 盲管道。
	srv := tlsOn(t, "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("tls")) }))
	u, _ := url.Parse(srv.URL)
	prr, _ := startRelay("tcp://" + u.Host)
	pc, _ := routed(t, "https://example.com:"+closedPort(t), RouteRelay, prr)
	trust(pc, srv)
	pc.route.hop.DialContext = (&net.Dialer{}).DialContext
	if status, body, err := fetch(pc, http.MethodGet, "/alive", nil); err != nil || status != 200 || body != "tls" {
		t.Fatalf("盲管道: %d %q %v", status, body, err)
	}
	if v := got("/v1/vault/pipe"); len(v) != 1 || v[0] != want {
		t.Errorf("/v1/vault/pipe 的 %s = %v", relay.HeaderUser, v)
	}

	// 邮箱不随 Relay 设置落盘。
	raw, _ := json.Marshal(rr)
	if strings.Contains(string(raw), "alice") {
		t.Errorf("RelayRoute 序列化后带上了邮箱: %s", raw)
	}
}
