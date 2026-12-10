package vault

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/relaypin"
)

// 到 Vaultwarden 有两条线路：直连，和经 Relay 中转（见 docs/端口转发与保险库中转方案.md 第 5 节）。
// 路由器夹在 Client 和网络之间，每个请求决定走哪条。

// 线路的设置。
const (
	RouteAuto   = "auto"   // 先直连，连不上换 Relay
	RouteDirect = "direct" // 只直连
	RouteRelay  = "relay"  // 只经 Relay
)

// 实际走的线路。
const (
	ViaDirect = "direct"
	ViaRelay  = "relay"
)

// ValidRoute 报告 s 是不是线路设置的合法取值。
func ValidRoute(s string) bool { return s == RouteAuto || s == RouteDirect || s == RouteRelay }

// RelayRoute 是经 Relay 中转需要的信息。
type RelayRoute struct {
	URL     string            `json:"url"`
	Token   string            `json:"token"`
	Headers map[string]string `json:"headers,omitempty"`
	// Pin 是固定的 Relay 证书公钥指纹（见 internal/relaypin），空表示按系统信任的 CA 校验。
	Pin string `json:"pin,omitempty"`
	// User 是本机配置的登录邮箱，随请求报给 Relay（X-WebSSH-User）。不落盘。
	User string `json:"-"`
}

// Configured 报告这份信息够不够用。
func (r RelayRoute) Configured() bool { return r.URL != "" && r.Token != "" }

// key 区分不同的 Relay 设置：变了就不再沿用问到的中转方式和已有的连接。
func (r RelayRoute) key() string { return r.URL + "\x00" + r.Token + "\x00" + r.Pin }

// RelayError 是 Relay 自己答的错误，不是 Vaultwarden 答的。
type RelayError struct {
	Status  int
	Code    string
	Message string
}

func (e *RelayError) Error() string {
	return fmt.Sprintf("vault: 经 Relay 中转失败（%s）: %s", e.Code, e.Message)
}

// RouteError 表示两条线路都试过，都不通。Unwrap 给出直连的错误，离线原因按它来写。
type RouteError struct {
	Direct error
	Relay  error
}

func (e *RouteError) Error() string {
	return fmt.Sprintf("%v；经 Relay 的备用线路也不通: %v", e.Direct, e.Relay)
}

func (e *RouteError) Unwrap() error { return e.Direct }

// Timeout 让 url.Error 能认出这是超时。
func (e *RouteError) Timeout() bool {
	var t interface{ Timeout() bool }
	return errors.As(e.Direct, &t) && t.Timeout()
}

var (
	// 换到 Relay 之后，这么久之内不再试直连；到点了在后台探一次直连，通了才换回去。
	relaySticky = 10 * time.Minute
	// Relay 提供哪种中转，问到之后记这么久。
	relayKindKeep = 10 * time.Minute
	// 经 Relay 的空闲连接保留多久。要比 Relay 那边的空闲上限短。
	relayIdleKeep = 4 * time.Minute
)

type viaKey struct{}

// withVia 让这个请求只走指定的线路，不换线路，也不改路由器记的状态。探测用。
func withVia(ctx context.Context, via string) context.Context {
	return context.WithValue(ctx, viaKey{}, via)
}

// router 按设置和两条线路的状况给每个请求选线路。
type router struct {
	c      *Client
	direct *http.Transport
	// hop 是到 Relay 本身的传输：反向代理的请求和盲管道的 WebSocket 握手都走它。
	hop *http.Transport
	// pipe 是盲管道里的传输：每条连接是一条经 Relay 的 WebSocket，里面和 Vaultwarden 做 TLS。
	pipe *http.Transport

	mu       sync.Mutex
	mode     func() string
	relay    func() (RelayRoute, bool)
	onSwitch func(via string, cause error)
	via      string
	until    time.Time // 粘在 Relay 上到什么时候
	probing  bool
	kindKey  string // 下面两项是哪份 Relay 设置的
	// connKey 是 hop、pipe 里的空闲连接按哪份 Relay 设置（包括指纹）建立的。forgetKind 不清它：
	// 设置变了就要关掉这些连接，不能让按旧指纹握手的连接被新设置复用。
	connKey string
	kind    string
	kindAt  time.Time
}

func newRouter(c *Client, direct *http.Transport) *router {
	r := &router{c: c, direct: direct, via: ViaDirect}
	var hopDialer *dialer
	r.hop, hopDialer = newTransport(func() time.Duration { return c.tuning().Connect })
	r.hop.IdleConnTimeout = relayIdleKeep
	// 到 Relay 本身的 TLS 按 Relay 设置里的指纹校验，和 Agent 连 Relay 的其他地方一致。
	hopDialer.tlsFor = func() *tls.Config {
		_, rr, _ := r.settings()
		return relaypin.ClientConfig(rr.Pin)
	}
	// 经代理时标准库自己握手，不走上面的 dialer，只用 TLSClientConfig：同样按当前的指纹校验。
	r.hop.TLSClientConfig = relaypin.DynamicConfig(func() string {
		_, rr, _ := r.settings()
		return rr.Pin
	}, nil)
	r.pipe = &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return nil, &RelayError{Code: "VAULT_NEEDS_TLS", Message: "盲管道只能用于 https 的保险库地址"}
		},
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return r.dialPipe(ctx, addr)
		},
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       relayIdleKeep,
		ExpectContinueTimeout: time.Second,
	}
	return r
}

func (r *router) settings() (mode string, rr RelayRoute, has bool) {
	r.mu.Lock()
	m, f := r.mode, r.relay
	r.mu.Unlock()
	mode = RouteDirect
	if m != nil {
		if mode = m(); !ValidRoute(mode) {
			mode = RouteAuto
		}
	}
	if f != nil {
		rr, has = f()
		has = has && rr.Configured()
	}
	return mode, rr, has
}

// Via 返回最近一次走通的线路。
func (r *router) Via() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.via
}

// RoundTrip 实现 http.RoundTripper。
func (r *router) RoundTrip(req *http.Request) (*http.Response, error) {
	mode, rr, has := r.settings()
	if forced, ok := req.Context().Value(viaKey{}).(string); ok {
		if forced == ViaRelay && !has {
			return nil, &RelayError{Code: "RELAY_NOT_CONFIGURED", Message: "这台机器还不知道 Relay 的地址和令牌"}
		}
		return r.send(forced, req, rr)
	}
	switch {
	case mode == RouteRelay && !has:
		return nil, &RelayError{Code: "RELAY_NOT_CONFIGURED", Message: "线路设成了只经 Relay，但这台机器还不知道 Relay 的地址和令牌"}
	case mode == RouteRelay:
		resp, err := r.send(ViaRelay, req, rr)
		if err == nil {
			r.settle(ViaRelay, nil)
		}
		return resp, err
	case mode == RouteDirect || !has:
		resp, err := r.send(ViaDirect, req, rr)
		if err == nil {
			r.settle(ViaDirect, nil)
		}
		return resp, err
	}

	first := r.pick()
	resp, err := r.send(first, req, rr)
	if err == nil {
		// first 就是当前的线路，不用再记：这期间后台的探测可能刚把线路换回直连，不能盖掉它。
		return resp, nil
	}
	if req.Context().Err() != nil || !canReplay(req, err) {
		return nil, err
	}
	again, ok := rewind(req)
	if !ok {
		return nil, err
	}
	second := ViaRelay
	if first == ViaRelay {
		second = ViaDirect
	}
	resp, err2 := r.send(second, again, rr)
	if err2 != nil {
		if first == ViaRelay {
			err, err2 = err2, err
		}
		return nil, &RouteError{Direct: err, Relay: err2}
	}
	r.settle(second, err)
	return resp, nil
}

// pick 返回自动模式下先试哪条线路。粘在 Relay 上的时间到了，就在后台探一次直连。
func (r *router) pick() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.via != ViaRelay {
		return ViaDirect
	}
	if time.Now().After(r.until) && !r.probing {
		r.probing = true
		go r.probeDirect()
	}
	return ViaRelay
}

func (r *router) probeDirect() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*r.c.tuning().Connect+5*time.Second)
	defer cancel()
	err := r.c.alive(ctx, ViaDirect)
	r.mu.Lock()
	r.probing = false
	still := r.via == ViaRelay
	if err != nil {
		r.until = time.Now().Add(relaySticky)
	}
	r.mu.Unlock()
	if err == nil && still {
		r.settle(ViaDirect, nil)
	}
}

// settle 记下这次走通的线路；和上次不一样就通知一声。cause 是放弃另一条线路的原因。
func (r *router) settle(via string, cause error) {
	r.mu.Lock()
	changed := r.via != via
	r.via = via
	if changed && via == ViaRelay {
		r.until = time.Now().Add(relaySticky)
	}
	f := r.onSwitch
	r.mu.Unlock()
	if changed && f != nil {
		f(via, cause)
	}
}

// canReplay 报告请求在一条线路上失败之后，能不能换一条线路再发。只有网络层面的失败才换；
// 改数据的请求还要求失败发生在请求发出之前，免得同一条改动落两次。
func canReplay(req *http.Request, err error) bool {
	var de *DialError
	var re *RelayError
	sent := true
	switch {
	case errors.As(err, &de):
		sent = false
	case errors.As(err, &re):
		// 上游断了的那种，请求可能已经到了 Vaultwarden。
		sent = re.Code == "VAULT_UPSTREAM_DOWN"
	}
	if !sent {
		return true
	}
	// 读，以及登录那两个接口：重发没有副作用。
	return req.Method == http.MethodGet || strings.Contains(req.URL.Path, "/identity/")
}

// rewind 准备重发：有请求体的要能重新取一份。
func rewind(req *http.Request) (*http.Request, bool) {
	if req.Body == nil || req.Body == http.NoBody {
		return req, true
	}
	if req.GetBody == nil {
		return nil, false
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, false
	}
	out := req.Clone(req.Context())
	out.Body = body
	return out, true
}

func (r *router) send(via string, req *http.Request, rr RelayRoute) (*http.Response, error) {
	if via != ViaRelay {
		return r.direct.RoundTrip(req)
	}
	kind, err := r.relayKind(req.Context(), rr)
	if err != nil {
		return nil, err
	}
	var resp *http.Response
	if kind == relay.VaultPipe {
		resp, err = r.pipe.RoundTrip(req)
	} else {
		resp, err = r.sendHTTP(req, rr)
	}
	if err != nil {
		var re *RelayError
		if errors.As(err, &re) {
			r.forgetKind() // Relay 的设置可能改过，下次重新问
		}
		return nil, err
	}
	return resp, nil
}

func relayHeaders(rr RelayRoute, h http.Header) {
	for k, v := range rr.Headers {
		h.Set(k, v)
	}
	h.Set(relay.HeaderProto, strconv.Itoa(relay.Proto))
	if rr.User != "" {
		h.Set(relay.HeaderUser, relay.EncodeUser(rr.User))
	}
}

func relayEndpoint(rr RelayRoute, path string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(rr.URL, "/"))
	if err != nil || u.Host == "" {
		return nil, &RelayError{Code: "RELAY_BAD_URL", Message: "Relay 的地址无效"}
	}
	// Relay 的地址可以写成 ws:// 或 wss://，这里都按 HTTP 的写法来。
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	case "http", "https":
	default:
		return nil, &RelayError{Code: "RELAY_BAD_URL", Message: "Relay 的地址无效"}
	}
	u.Path += path
	u.RawQuery = ""
	return u, nil
}

// relayFailure 把 Relay 自己答的错误读出来。不是它答的返回 nil。
func relayFailure(resp *http.Response) *RelayError {
	if resp == nil {
		return nil
	}
	code := resp.Header.Get(relay.HeaderError)
	if code == "" {
		return nil
	}
	var body struct {
		Message string `json:"message"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	json.Unmarshal(raw, &body)
	if body.Message == "" {
		body.Message = http.StatusText(resp.StatusCode)
	}
	return &RelayError{Status: resp.StatusCode, Code: code, Message: body.Message}
}

func (r *router) forgetKind() {
	r.mu.Lock()
	r.kindKey = ""
	r.mu.Unlock()
}

// relayKind 问 Relay 提供哪种中转，问到的结果记一阵。
func (r *router) relayKind(ctx context.Context, rr RelayRoute) (string, error) {
	r.mu.Lock()
	if r.kindKey == rr.key() && time.Since(r.kindAt) < relayKindKeep {
		k := r.kind
		r.mu.Unlock()
		return k, nil
	}
	changed := r.connKey != "" && r.connKey != rr.key()
	r.connKey = rr.key()
	r.mu.Unlock()
	if changed {
		r.pipe.CloseIdleConnections()
		r.hop.CloseIdleConnections()
	}
	u, err := relayEndpoint(rr, "/v1/nodes")
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*r.c.tuning().Connect+5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	relayHeaders(rr, req.Header)
	req.Header.Set("Authorization", "Bearer "+rr.Token)
	resp, err := r.hop.RoundTrip(req)
	if err != nil {
		var de *DialError
		if errors.As(err, &de) {
			return "", err
		}
		// 还没碰到 Vaultwarden，算作没连上。
		return "", &DialError{Host: u.Hostname(), Stage: StageConnect, Err: err}
	}
	defer resp.Body.Close()
	if re := relayFailure(resp); re != nil {
		return "", re
	}
	var out struct {
		Vault string `json:"vault"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil {
		return "", &RelayError{Status: resp.StatusCode, Code: "RELAY_BAD_REPLY", Message: "Relay 的应答看不懂，地址可能不对"}
	}
	if out.Vault != relay.VaultPipe && out.Vault != relay.VaultHTTP {
		return "", &RelayError{Code: "VAULT_RELAY_OFF", Message: "这个 Relay 没有开保险库中转"}
	}
	r.mu.Lock()
	r.kindKey, r.kind, r.kindAt = rr.key(), out.Vault, time.Now()
	r.mu.Unlock()
	return out.Vault, nil
}

// sendHTTP 是反向代理的走法：把请求改发给 Relay，由它转给上游。
func (r *router) sendHTTP(req *http.Request, rr RelayRoute) (*http.Response, error) {
	base, err := url.Parse(r.c.BaseURL)
	if err != nil {
		return nil, err
	}
	rest := strings.TrimPrefix(req.URL.Path, strings.TrimRight(base.Path, "/"))
	u, err := relayEndpoint(rr, "/v1/vault/http"+rest)
	if err != nil {
		return nil, err
	}
	u.RawQuery = req.URL.RawQuery
	out := req.Clone(req.Context())
	out.URL, out.Host = u, ""
	relayHeaders(rr, out.Header)
	out.Header.Set(relay.HeaderToken, rr.Token)
	resp, err := r.hop.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	if re := relayFailure(resp); re != nil {
		resp.Body.Close()
		return nil, re
	}
	return resp, nil
}

// dialPipe 是盲管道的走法：经 Relay 开一条到上游的管道，在里面和 Vaultwarden 做 TLS。
// 证书按保险库地址里的主机名验，Relay 只见密文。
func (r *router) dialPipe(ctx context.Context, addr string) (net.Conn, error) {
	_, rr, has := r.settings()
	if !has {
		return nil, &RelayError{Code: "RELAY_NOT_CONFIGURED", Message: "这台机器还不知道 Relay 的地址和令牌"}
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	u, err := relayEndpoint(rr, "/v1/vault/pipe")
	if err != nil {
		return nil, err
	}
	connect := r.c.tuning().Connect
	h := http.Header{}
	relayHeaders(rr, h)
	h.Set("Authorization", "Bearer "+rr.Token)
	dctx, cancel := context.WithTimeout(ctx, 2*connect)
	ws, resp, err := websocket.Dial(dctx, u.String(), &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: r.hop}, HTTPHeader: h, CompressionMode: websocket.CompressionDisabled,
	})
	cancel()
	if err != nil {
		if re := relayFailure(resp); re != nil {
			return nil, re
		}
		var de *DialError
		if errors.As(err, &de) {
			return nil, de
		}
		return nil, &DialError{Host: u.Hostname(), Stage: StageConnect, Err: err}
	}
	ws.SetReadLimit(1 << 20)
	conn := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	cfg := &tls.Config{}
	if r.c.dialer.tls != nil {
		cfg = r.c.dialer.tls.Clone()
	}
	if cfg.ServerName == "" {
		cfg.ServerName = host
	}
	cfg.NextProtos = []string{"http/1.1"}
	tc := tls.Client(conn, cfg)
	hctx, cancel := context.WithTimeout(ctx, connect)
	defer cancel()
	if err := tc.HandshakeContext(hctx); err != nil {
		conn.Close()
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("握手超时: %w", err)
		}
		return nil, &DialError{Host: host + "（经 Relay）", Stage: StageTLS, Err: err}
	}
	return tc, nil
}

// SetRoute 设置线路：mode 返回 RouteAuto、RouteDirect 或 RouteRelay；relay 返回 Relay 的地址和
// 令牌，它在请求的途中被调用，只能读本机现成的副本，不能再去访问保险库；onSwitch 在实际走的
// 线路变了的时候被调用。不调用 SetRoute 时只直连。
func (c *Client) SetRoute(mode func() string, relay func() (RelayRoute, bool), onSwitch func(via string, cause error)) {
	c.route.mu.Lock()
	c.route.mode, c.route.relay, c.route.onSwitch = mode, relay, onSwitch
	c.route.mu.Unlock()
}

// Via 返回最近一次走通的线路：ViaDirect 或 ViaRelay。
func (c *Client) Via() string { return c.route.Via() }

// RelayKind 问 Relay 提供哪种保险库中转："pipe" 或 "http"。
func (c *Client) RelayKind(ctx context.Context) (string, error) {
	_, rr, has := c.route.settings()
	if !has {
		return "", &RelayError{Code: "RELAY_NOT_CONFIGURED", Message: "这台机器还不知道 Relay 的地址和令牌"}
	}
	return c.route.relayKind(ctx, rr)
}

// Alive 只走指定的线路访问一次 /alive，返回用了多久。不影响之后的请求走哪条线路。
func (c *Client) Alive(ctx context.Context, via string) (time.Duration, error) {
	start := time.Now()
	err := c.alive(ctx, via)
	return time.Since(start), err
}

func (c *Client) alive(ctx context.Context, via string) error {
	req, err := http.NewRequestWithContext(withVia(ctx, via), http.MethodGet, c.BaseURL+"/alive", nil)
	if err != nil {
		return err
	}
	c.setCommonHeaders(req)
	status, _, err := c.do(req, 4096)
	if err != nil {
		return err
	}
	if status/100 != 2 {
		return &APIError{Status: status, Message: http.StatusText(status)}
	}
	return nil
}
