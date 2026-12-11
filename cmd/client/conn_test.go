package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/clientcfg"
	"github.com/xuebkgithub/webssh/internal/clienttoken"
	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/relaypin"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

var quietLog = slog.New(slog.NewTextHandler(io.Discard, nil))

const (
	gateNodeID = "g-gate"
	clientID   = "c-0123456789ab"
	joinSecret = "join-secret-value"
	clientNode = "n-client01"
)

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}

// relayEnv 是一个真的 Relay（TLS，用证书指纹固定），hits 统计到它的请求数。
type relayEnv struct {
	srv  *httptest.Server
	hits atomic.Int32
	// connects 只数 /v1/connect：客户端连 Gate 才会用到它（Gate 自己的上线用 /v1/control）。
	connects atomic.Int32
	url      string
	pin      string
	acct     tunnel.RelayConfig // 账号令牌：Agent 的 Gate 用它上线、签发子令牌
}

// lanIP 返回本机一个非回环的 IPv4 地址，没有时返回空。Go 的环境变量代理对回环地址一律直连，
// 要看代理有没有被用上，目标不能是回环地址。
func lanIP() string {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() {
			return ipn.IP.String()
		}
	}
	return ""
}

func newRelayEnv(t *testing.T, lan bool) *relayEnv {
	t.Helper()
	subs, _ := relay.LoadSubtokens("")
	rs := relay.New(relay.Config{Token: "secret-token-0123456789", Subtokens: subs}, quietLog)
	_, token, err := rs.AddUser("alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	e := &relayEnv{}
	h := rs.Handler()
	e.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.hits.Add(1)
		if r.URL.Path == "/v1/connect" {
			e.connects.Add(1)
		}
		h.ServeHTTP(w, r)
	}))
	host := "127.0.0.1"
	if lan {
		if ip := lanIP(); ip != "" {
			ln, err := net.Listen("tcp", "0.0.0.0:0")
			if err != nil {
				t.Fatal(err)
			}
			_ = e.srv.Listener.Close()
			e.srv.Listener = ln
			host = ip
		}
	}
	e.srv.StartTLS()
	t.Cleanup(e.srv.Close)
	_, port, _ := net.SplitHostPort(e.srv.Listener.Addr().String())
	e.url = "wss://" + net.JoinHostPort(host, port)
	e.pin = relaypin.OfCert(e.srv.Certificate())
	e.acct = tunnel.RelayConfig{URL: e.url, Token: token, Pin: e.pin, User: "alice@example.com", NoEnvProxy: true}
	return e
}

// subtoken 为客户端签发一枚连 Gate 的子令牌。
func (e *relayEnv) subtoken(t *testing.T, ttl time.Duration) tunnel.SubtokenGrant {
	t.Helper()
	g, err := tunnel.CreateSubtoken(context.Background(), e.acct, clientNode, []string{gateNodeID}, ttl, "测试")
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// gateRig 是一个真的 tunnel.Gate，认识的客户端公钥登记在 keys 里。
type gateRig struct {
	g       *tunnel.Gate
	host    ssh.Signer
	addr    string // 直连地址，没有 listen 时为空
	pwCalls atomic.Int32
	cfgReqs atomic.Int32
	needTok atomic.Int32 // config 请求里 needRelayToken 为真的次数

	mu       sync.Mutex
	keys     map[string]tunnel.ClientGrant
	relay    *relayEnv
	configFn func(needToken bool) map[string]any // 返回 config 应答；nil 用默认
}

func newGateRig(t *testing.T) *gateRig {
	t.Helper()
	r := &gateRig{host: newSigner(t), keys: map[string]tunnel.ClientGrant{}}
	scopes := []string{"node", "config"}
	r.g = &tunnel.Gate{
		NodeID:  gateNodeID,
		HostKey: r.host,
		Version: "t",
		Log:     quietLog,
		Auth: func(key ssh.PublicKey) (tunnel.ClientGrant, bool) {
			r.mu.Lock()
			defer r.mu.Unlock()
			g, ok := r.keys[string(key.Marshal())]
			return g, ok
		},
		CheckJoin: func(id, secret string) bool {
			r.pwCalls.Add(1)
			return id == clientID && secret == joinSecret
		},
		Join: func(id, secret string, key ssh.PublicKey, host, version string) ([]byte, error) {
			r.allow(key, id, scopes...)
			p := r.reply(false)
			p["client"] = map[string]any{"id": id, "scopes": scopes}
			p["node"] = map[string]any{"id": clientNode, "tunnelPub": "", "enrolled": false}
			b, _ := json.Marshal(p)
			return b, nil
		},
		Config: func(g tunnel.ClientGrant, req []byte) []byte {
			r.cfgReqs.Add(1)
			var q struct {
				NeedRelayToken bool `json:"needRelayToken"`
			}
			_ = json.Unmarshal(req, &q)
			if q.NeedRelayToken {
				r.needTok.Add(1)
			}
			r.mu.Lock()
			fn := r.configFn
			r.mu.Unlock()
			var p map[string]any
			if fn != nil {
				p = fn(q.NeedRelayToken)
			} else {
				p = r.reply(false)
			}
			b, _ := json.Marshal(p)
			return b
		},
		Proxy: func(ctx context.Context, req tunnel.ProxyRequest) (func(net.Conn), error) {
			return func(c net.Conn) {
				if c != nil {
					_ = c.Close()
				}
			}, nil
		},
		Peer: &tunnel.PeerSessions{
			Allowed: func() bool { return true },
			List:    func(string) ([]byte, error) { return []byte(`[]`), nil },
			End:     func(string, string, bool) error { return nil },
		},
	}
	return r
}

// reply 是默认的同步应答：Relay 地址、指纹和网关节点。
func (r *gateRig) reply(_ bool) map[string]any {
	rl := map[string]any{"gate": gateNodeID}
	if r.relay != nil {
		rl["url"], rl["pin"] = r.relay.url, r.relay.pin
	}
	return map[string]any{"revision": "rev-1", "relay": rl}
}

func (r *gateRig) allow(key ssh.PublicKey, id string, scopes ...string) {
	r.mu.Lock()
	r.keys[string(key.Marshal())] = tunnel.ClientGrant{ID: id, Scopes: scopes}
	r.mu.Unlock()
}

// listen 打开直连入口。
func (r *gateRig) listen(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.addr = ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = r.g.Listen(ctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

// online 让 Gate 经 Relay 上线，并等到 Relay 看见它。
func (r *gateRig) online(t *testing.T, e *relayEnv) {
	t.Helper()
	r.relay = e
	r.g.Relay = func() tunnel.RelayConfig { return e.acct }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.g.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	waitFor(t, func() bool {
		st, err := tunnel.QueryRelay(ctx, e.acct)
		if err != nil {
			return false
		}
		for _, n := range st.Nodes {
			if n.ID == gateNodeID {
				return true
			}
		}
		return false
	})
}

// closedAddr 是一个没人听的本机地址。
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := ln.Addr().String()
	_ = ln.Close()
	return a
}

// joinedClient 在 dir 里准备一个已加入的客户端：身份密钥、Gate 认识它的公钥、配置已保存。
func (r *gateRig) joinedClient(t *testing.T, dir string, agent string, e *relayEnv, sub *tunnel.SubtokenGrant) (*clientcfg.Config, ssh.Signer) {
	t.Helper()
	key, err := clientcfg.NewIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	r.allow(key.PublicKey(), clientID, "node", "config")
	cfg := clientcfg.New()
	cfg.Agent, cfg.ClientID, cfg.GateNode = agent, clientID, gateNodeID
	cfg.Scopes = []string{"node", "config"}
	cfg.GateHostKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(r.host.PublicKey())))
	if e != nil {
		cfg.Relay.URL, cfg.Relay.Pin = e.url, e.pin
	}
	if sub != nil {
		cfg.Relay.Token, cfg.Relay.TokenID, cfg.Relay.Expires = sub.Token, sub.ID, sub.Expires
	}
	if err := cfg.Save(dir); err != nil {
		t.Fatal(err)
	}
	return cfg, key
}

func (r *gateRig) token(secret string, e *relayEnv, sub *tunnel.SubtokenGrant) string {
	t := clienttoken.Token{Client: clientID, Secret: secret, HostFP: ssh.FingerprintSHA256(r.host.PublicKey()), Gate: gateNodeID}
	if e != nil {
		t.RelayURL, t.RelayPin = e.url, e.pin
	}
	if sub != nil {
		t.RelayToken, t.RelayTokenID = sub.Token, sub.ID
	}
	return clienttoken.Encode(t)
}

func TestDirectFirst(t *testing.T) {
	e := newRelayEnv(t, false)
	r := newGateRig(t)
	r.listen(t)
	r.online(t, e)
	sub := e.subtoken(t, time.Hour)
	dir := t.TempDir()
	cfg, key := r.joinedClient(t, dir, r.addr, e, &sub)
	before := e.hits.Load()
	if _, err := doSync(context.Background(), dir, cfg, key, false); err != nil {
		t.Fatal(err)
	}
	if n := e.hits.Load() - before; n != 0 {
		t.Fatalf("直连可达时不应碰 Relay，实际 %d 次请求", n)
	}
	if cfg.Revision != "rev-1" || cfg.Relay.URL != e.url {
		t.Fatalf("配置没有应用: %+v", cfg)
	}
}

func TestFallbackToRelay(t *testing.T) {
	e := newRelayEnv(t, false)
	r := newGateRig(t)
	r.online(t, e)
	sub := e.subtoken(t, time.Hour)
	dir := t.TempDir()
	cfg, key := r.joinedClient(t, dir, closedAddr(t), e, &sub)
	before := e.hits.Load()
	if _, err := doSync(context.Background(), dir, cfg, key, false); err != nil {
		t.Fatal(err)
	}
	if e.hits.Load() == before {
		t.Fatal("直连不可达时应改走 Relay")
	}
	if cfg.Revision != "rev-1" {
		t.Fatalf("revision = %q", cfg.Revision)
	}
}

func TestBothFail(t *testing.T) {
	cfg := clientcfg.New()
	cfg.Agent = closedAddr(t)
	cfg.GateNode = gateNodeID
	_, err := transport(cfg)(context.Background(), gateNodeID)
	var re *routeError
	if !errors.As(err, &re) {
		t.Fatalf("应返回 *routeError: %v", err)
	}
	if re.Direct == nil || !strings.Contains(err.Error(), re.Direct.Error()) || !strings.Contains(err.Error(), "未配置中继") {
		t.Fatalf("错误串应同时含直连原因和未配置中继: %v", err)
	}
	// 命令行：非零退出并输出两条路径的原因。
	dir := t.TempDir()
	r := newGateRig(t)
	cfg2, _ := r.joinedClient(t, dir, closedAddr(t), nil, nil)
	_ = cfg2
	code, _, errs := runCmd("sync", "-data", dir)
	if code == 0 || !strings.Contains(errs, "未配置中继") {
		t.Fatalf("code=%d err=%q", code, errs)
	}
}

func TestJoinWrongHostKey(t *testing.T) {
	r := newGateRig(t)
	r.listen(t)
	// 令牌里的指纹是另一把密钥的。
	tok := clienttoken.Encode(clienttoken.Token{Client: clientID, Secret: joinSecret, HostFP: ssh.FingerprintSHA256(newSigner(t).PublicKey()), Gate: gateNodeID})
	dir := t.TempDir()
	code, out, errs := runCmd("join", "-data", dir, "-agent", r.addr, tok)
	if code == 0 {
		t.Fatalf("指纹不符应失败: out=%q", out)
	}
	if n := r.pwCalls.Load(); n != 0 {
		t.Fatalf("不应向服务端发送加入密钥，口令回调 %d 次", n)
	}
	if strings.Contains(out+errs, joinSecret) || strings.Contains(out+errs, tok) {
		t.Fatal("输出不应含令牌或加入密钥")
	}
	cfg, _ := clientcfg.Load(dir)
	if cfg.ClientID != "" {
		t.Fatal("失败的加入不应保存配置")
	}
	if _, err := clientcfg.LoadIdentity(dir); err == nil {
		t.Fatal("失败的加入不应留下新的身份密钥")
	}
}

func TestJoinKeepsOldIdentityOnFailure(t *testing.T) {
	r := newGateRig(t)
	r.listen(t)
	dir := t.TempDir()
	old, err := clientcfg.NewIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	tok := clienttoken.Encode(clienttoken.Token{Client: clientID, Secret: joinSecret, HostFP: "SHA256:bad", Gate: gateNodeID})
	if code, _, _ := runCmd("join", "-data", dir, "-agent", r.addr, tok); code == 0 {
		t.Fatal("应失败")
	}
	cur, err := clientcfg.LoadIdentity(dir)
	if err != nil || string(cur.PublicKey().Marshal()) != string(old.PublicKey().Marshal()) {
		t.Fatalf("原身份密钥应保留: %v", err)
	}
}

func TestJoinDirect(t *testing.T) {
	r := newGateRig(t)
	r.listen(t)
	dir := t.TempDir()
	code, out, errs := runCmd("join", "-data", dir, "-agent", r.addr, r.token(joinSecret, nil, nil))
	if code != 0 {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	cfg, err := clientcfg.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientID != clientID || cfg.GateHostKey == "" || cfg.Agent != r.addr || cfg.Node.ID != clientNode || len(cfg.Scopes) != 2 {
		t.Fatalf("配置不对: %+v", cfg)
	}
	if strings.Contains(out+errs, joinSecret) {
		t.Fatal("输出含加入密钥")
	}
	// 之后只用公钥：同步可以成功。
	if code, _, errs := runCmd("sync", "-data", dir); code != 0 {
		t.Fatalf("sync: %q", errs)
	}
	// 加入密钥只能用一次（假 Gate 对口令不限次，这里只核对 Gate 是否认得客户端公钥）。
}

func TestJoinViaRelayOnly(t *testing.T) {
	e := newRelayEnv(t, false)
	r := newGateRig(t)
	r.online(t, e)
	sub := e.subtoken(t, time.Hour)
	dir := t.TempDir()
	// 没有直连入口，也没有 -agent。
	code, out, errs := runCmd("join", "-data", dir, r.token(joinSecret, e, &sub))
	if code != 0 {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	cfg, _ := clientcfg.Load(dir)
	if cfg.ClientID != clientID || cfg.GateNode != gateNodeID || cfg.Relay.Token != sub.Token || cfg.GateHostKey == "" {
		t.Fatalf("配置不对: %+v", cfg)
	}
	if strings.Contains(out+errs, sub.Token) {
		t.Fatal("输出含 Relay 令牌")
	}
	if code, _, errs := runCmd("sync", "-data", dir); code != 0 {
		t.Fatalf("经 Relay 同步: %q", errs)
	}
}

func TestJoinTokenSources(t *testing.T) {
	r := newGateRig(t)
	r.listen(t)
	good := r.token(joinSecret, nil, nil)
	bad := r.token("wrong-secret", nil, nil)
	t.Setenv(tokenEnv, bad)
	// 参数优先于环境变量。
	dir := t.TempDir()
	if code, _, errs := runCmd("join", "-data", dir, "-agent", r.addr, good); code != 0 {
		t.Fatalf("参数: %q", errs)
	}
	// "-" 读标准输入，优先于环境变量。
	old := stdinReader
	t.Cleanup(func() { stdinReader = old })
	stdinReader = strings.NewReader(good + "\n")
	dir = t.TempDir()
	if code, _, errs := runCmd("join", "-data", dir, "-agent", r.addr, "-"); code != 0 {
		t.Fatalf("标准输入: %q", errs)
	}
	// 只有环境变量（这里是错的口令）：被用到并被拒绝。
	dir = t.TempDir()
	if code, _, _ := runCmd("join", "-data", dir, "-agent", r.addr); code == 0 {
		t.Fatal("环境变量里的令牌应被用到（口令错误，应失败）")
	}
	t.Setenv(tokenEnv, "")
	if code, _, errs := runCmd("join", "-data", t.TempDir()); code == 0 || !strings.Contains(errs, tokenEnv) {
		t.Fatalf("没有令牌应提示来源: %q", errs)
	}
}

// flakyListener 让前 drop 条连接一接受就关掉，之后的才交给 Gate。
type flakyListener struct {
	net.Listener
	drop atomic.Int32
}

func (l *flakyListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.drop.Add(-1) >= 0 {
			_ = c.Close()
			continue
		}
		return c, nil
	}
}

func (r *gateRig) listenFlaky(t *testing.T, drop int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fl := &flakyListener{Listener: ln}
	fl.drop.Store(drop)
	r.addr = ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = r.g.Listen(ctx, fl); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

// renewingGate 让 Gate 在被要求时签发新的子令牌。
func renewingGate(r *gateRig, e *relayEnv) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.configFn = func(need bool) map[string]any {
		p := r.reply(false)
		if need {
			g, err := tunnel.CreateSubtoken(context.Background(), e.acct, clientNode, []string{gateNodeID}, time.Hour, "换发")
			if err != nil {
				return map[string]any{"error": "RELAY_UNAVAILABLE"}
			}
			rl := p["relay"].(map[string]any)
			rl["token"], rl["tokenId"], rl["expires"] = g.Token, g.ID, g.Expires.UTC().Format(time.RFC3339)
		}
		return p
	}
}

func expiredSubtoken(t *testing.T, e *relayEnv) tunnel.SubtokenGrant {
	t.Helper()
	short := e.subtoken(t, time.Second)
	time.Sleep(2200 * time.Millisecond)
	if _, err := tunnel.RelayDial(context.Background(), tunnel.RelayConfig{URL: e.url, Pin: e.pin, Token: short.Token, NoEnvProxy: true}, gateNodeID); !errors.Is(err, tunnel.ErrSubtokenExpired) {
		t.Fatalf("前提：Relay 应拒绝过期的子令牌: %v", err)
	}
	return short
}

// 本地记的到期时间已过：直接经直连换新令牌。
func TestSyncRecoversExpiredSubtoken(t *testing.T) {
	e := newRelayEnv(t, false)
	r := newGateRig(t)
	r.listen(t)
	r.online(t, e)
	renewingGate(r, e)
	short := expiredSubtoken(t, e)
	dir := t.TempDir()
	r.joinedClient(t, dir, r.addr, e, &short)
	before := e.connects.Load()
	code, out, errs := runCmd("sync", "-data", dir)
	if code != 0 {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	if r.needTok.Load() != 1 {
		t.Fatalf("应请求新的 Relay 令牌，次数 %d", r.needTok.Load())
	}
	if e.connects.Load() != before {
		t.Fatal("换令牌走的是直连，不应碰 Relay")
	}
	got, _ := clientcfg.Load(dir)
	if got.Relay.Token == "" || got.Relay.Token == short.Token {
		t.Fatal("没有保存新令牌")
	}
	nc, err := tunnel.RelayDial(context.Background(), relayConfig(got), gateNodeID)
	if err != nil {
		t.Fatalf("新令牌应能连 Relay: %v", err)
	}
	_ = nc.Close()
}

// 本地不知道令牌过期：这次直连碰巧失败而走了 Relay，Relay 说令牌失效，随后直连重试并换新令牌。
func TestSyncRetriesDirectAfterRelayExpired(t *testing.T) {
	e := newRelayEnv(t, false)
	r := newGateRig(t)
	r.listenFlaky(t, 1)
	r.online(t, e)
	renewingGate(r, e)
	short := expiredSubtoken(t, e)
	dir := t.TempDir()
	cfg, _ := r.joinedClient(t, dir, r.addr, e, &short)
	cfg.Relay.Expires = time.Time{}
	if err := cfg.Save(dir); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCmd("sync", "-data", dir)
	if code != 0 {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	if r.needTok.Load() != 1 {
		t.Fatalf("应请求新的 Relay 令牌，次数 %d", r.needTok.Load())
	}
	got, _ := clientcfg.Load(dir)
	if got.Relay.Token == short.Token || got.Relay.Token == "" {
		t.Fatal("没有保存新令牌")
	}
}

// 直连能用时，sync 命令一次都不碰 Relay。
func TestSyncCommandDirectDoesNotTouchRelay(t *testing.T) {
	e := newRelayEnv(t, false)
	r := newGateRig(t)
	r.listen(t)
	r.online(t, e)
	sub := e.subtoken(t, time.Hour)
	dir := t.TempDir()
	r.joinedClient(t, dir, r.addr, e, &sub)
	before := e.hits.Load()
	if code, _, errs := runCmd("sync", "-data", dir); code != 0 {
		t.Fatalf("sync: %q", errs)
	}
	if n := e.hits.Load() - before; n != 0 {
		t.Fatalf("直连可达时 sync 命令不应碰 Relay，实际 %d 次请求", n)
	}
}

// 直连 TCP 通了但对端不说 SSH（握手超时）：改走 Relay。
func TestHandshakeFallbackToRelay(t *testing.T) {
	old := handshakeWait
	handshakeWait = 300 * time.Millisecond
	t.Cleanup(func() { handshakeWait = old })
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var held []net.Conn
	var hmu sync.Mutex
	go func() {
		for {
			c, err := silent.Accept()
			if err != nil {
				return
			}
			hmu.Lock()
			held = append(held, c)
			hmu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = silent.Close()
		hmu.Lock()
		for _, c := range held {
			_ = c.Close()
		}
		hmu.Unlock()
	})
	e := newRelayEnv(t, false)
	r := newGateRig(t)
	r.online(t, e)
	sub := e.subtoken(t, time.Hour)
	dir := t.TempDir()
	r.joinedClient(t, dir, silent.Addr().String(), e, &sub)
	before := e.hits.Load()
	if code, _, errs := runCmd("sync", "-data", dir); code != 0 {
		t.Fatalf("握手失败应改走 Relay: %q", errs)
	}
	if e.hits.Load() == before {
		t.Fatal("应经 Relay 同步")
	}
	// 同样的情形下 join 也改走 Relay。
	dir2 := t.TempDir()
	if code, _, errs := runCmd("join", "-data", dir2, "-agent", silent.Addr().String(), r.token(joinSecret, e, &sub)); code != 0 {
		t.Fatalf("join 握手失败应改走 Relay: %q", errs)
	}
}

// 公钥不符不是握手"没完成"：不换路径。
func TestHostKeyMismatchDoesNotFallBack(t *testing.T) {
	e := newRelayEnv(t, false)
	r := newGateRig(t)
	r.listen(t)
	r.online(t, e)
	sub := e.subtoken(t, time.Hour)
	dir := t.TempDir()
	cfg, key := r.joinedClient(t, dir, r.addr, e, &sub)
	cfg.GateHostKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(newSigner(t).PublicKey())))
	before := e.hits.Load()
	_, err := doSync(context.Background(), dir, cfg, key, false)
	if err == nil || !errors.Is(err, tunnel.ErrTunnelAuth) {
		t.Fatalf("公钥不符应失败: %v", err)
	}
	if n := e.hits.Load() - before; n != 0 {
		t.Fatalf("公钥不符不应改走 Relay，Relay 请求 %d 次", n)
	}
}

// LastSyncErr 随结果变化写盘：失败记下，同样的失败不重写，恢复后清掉。
func TestLastSyncErrSaved(t *testing.T) {
	r := newGateRig(t)
	r.listen(t)
	dir := t.TempDir()
	cfg, key := r.joinedClient(t, dir, r.addr, nil, nil)
	r.mu.Lock()
	r.configFn = func(bool) map[string]any { return map[string]any{"error": "NOT_FOUND"} }
	r.mu.Unlock()
	if _, err := doSync(context.Background(), dir, cfg, key, false); err == nil {
		t.Fatal("应失败")
	}
	got, _ := clientcfg.Load(dir)
	if got.LastSyncErr == "" {
		t.Fatal("失败原因应记入 client.json")
	}
	path := filepath.Join(dir, "client.json")
	st1, _ := os.Stat(path)
	time.Sleep(20 * time.Millisecond)
	if _, err := doSync(context.Background(), dir, cfg, key, false); err == nil {
		t.Fatal("应失败")
	}
	if st2, _ := os.Stat(path); !st2.ModTime().Equal(st1.ModTime()) {
		t.Fatal("同样的失败不应重写文件")
	}
	r.mu.Lock()
	r.configFn = nil
	r.mu.Unlock()
	if _, err := doSync(context.Background(), dir, cfg, key, false); err != nil {
		t.Fatal(err)
	}
	got, _ = clientcfg.Load(dir)
	if got.LastSyncErr != "" {
		t.Fatalf("恢复后应清掉: %q", got.LastSyncErr)
	}
}

func TestRelayConfigNoEnvProxy(t *testing.T) {
	for _, pin := range []string{"", "sha256/AAAA"} {
		cfg := clientcfg.New()
		cfg.Relay.URL, cfg.Relay.Pin = "wss://relay.example.com", pin
		rc := relayConfig(cfg)
		if !rc.NoEnvProxy || rc.Transport().Proxy != nil {
			t.Fatalf("pin=%q: 客户端的 Relay 传输不应读环境变量代理", pin)
		}
	}
}

// needRelayToken 时直连不通也不能退回 Relay（令牌已知失效）。
func TestNeedTokenDoesNotFallBackToRelay(t *testing.T) {
	e := newRelayEnv(t, false)
	r := newGateRig(t)
	r.online(t, e)
	short := expiredSubtoken(t, e)
	dir := t.TempDir()
	cfg, key := r.joinedClient(t, dir, closedAddr(t), e, &short)
	before := e.connects.Load()
	_, err := doSync(context.Background(), dir, cfg, key, true)
	if err == nil {
		t.Fatal("直连不通应失败")
	}
	var re *routeError
	if errors.As(err, &re) || strings.Contains(err.Error(), "sync") {
		t.Fatalf("应是只走直连的失败，不带两路径报告或循环提示: %v", err)
	}
	if n := e.connects.Load() - before; n != 0 {
		t.Fatalf("Relay 收到 %d 次 /v1/connect", n)
	}
}

func TestSyncExpiredWithoutDirect(t *testing.T) {
	e := newRelayEnv(t, false)
	r := newGateRig(t)
	r.online(t, e)
	short := e.subtoken(t, time.Second)
	time.Sleep(2200 * time.Millisecond)
	dir := t.TempDir()
	r.joinedClient(t, dir, "", e, &short)
	code, _, errs := runCmd("sync", "-data", dir)
	if code == 0 || !strings.Contains(errs, "直连") {
		t.Fatalf("没有直连地址时应提示: code=%d %q", code, errs)
	}
}

func TestStatusShowsPendingNode(t *testing.T) {
	dir := t.TempDir()
	cfg := clientcfg.New()
	cfg.ClientID, cfg.Scopes = clientID, []string{"node", "config"}
	cfg.Node.ID, cfg.Node.Enrolled = clientNode, false
	cfg.Relay.URL, cfg.Relay.Token = "wss://relay.example.com", "super-secret-relay-token"
	cfg.Relay.Expires = time.Now().Add(48 * time.Hour)
	if err := cfg.Save(dir); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCmd("status", "-data", dir)
	if code != 0 {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	for _, want := range []string{clientID, "等待 Agent 解锁后完成出口节点登记", "wss://relay.example.com"} {
		if !strings.Contains(out, want) {
			t.Errorf("status 输出缺少 %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "super-secret-relay-token") {
		t.Fatal("status 不应显示令牌")
	}
	cfg.Node.Enrolled = true
	_ = cfg.Save(dir)
	if _, out, _ := runCmd("status", "-data", dir); !strings.Contains(out, "已登记") {
		t.Fatalf("已登记: %s", out)
	}
	// 没加入时给出下一步。
	if _, out, _ := runCmd("status", "-data", t.TempDir()); !strings.Contains(out, "join") {
		t.Fatalf("未加入: %s", out)
	}
}

// 客户端不读 HTTPS_PROXY 等环境变量：设置了计数代理后，join 与 sync 都不经过它。
func TestNoEnvProxy(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		http.Error(w, "no", http.StatusBadGateway)
	}))
	defer proxy.Close()
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "https_proxy", "http_proxy", "all_proxy"} {
		t.Setenv(k, proxy.URL)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	e := newRelayEnv(t, true)
	r := newGateRig(t)
	r.online(t, e)
	sub := e.subtoken(t, time.Hour)
	if req, err := http.NewRequest("GET", strings.Replace(e.url, "wss://", "https://", 1), nil); err == nil {
		if pu, _ := http.ProxyFromEnvironment(req); pu == nil {
			t.Log("提示：本机没有非回环地址或代理环境变量已被缓存，计数断言偏弱；Transport 的 Proxy 为 nil 由 tunnel 包的测试保证")
		}
	}
	dir := t.TempDir()
	if code, out, errs := runCmd("join", "-data", dir, r.token(joinSecret, e, &sub)); code != 0 {
		t.Fatalf("join: code=%d out=%q err=%q", code, out, errs)
	}
	if code, _, errs := runCmd("sync", "-data", dir); code != 0 {
		t.Fatalf("sync: %q", errs)
	}
	if r.cfgReqs.Load() == 0 {
		t.Fatal("sync 应真的连到了 Gate")
	}
	if n := proxied.Load(); n != 0 {
		t.Fatalf("环境变量代理被使用了 %d 次", n)
	}
}
