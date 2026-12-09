package tunnel

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/relay"
)

// recorder 记下每个路径最近一次请求的请求头。
type recorder struct {
	mu   sync.Mutex
	seen map[string]http.Header
}

func (r *recorder) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		if r.seen == nil {
			r.seen = map[string]http.Header{}
		}
		r.seen[req.URL.Path] = req.Header.Clone()
		r.mu.Unlock()
		next.ServeHTTP(w, req)
	})
}

func (r *recorder) get(path string) http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seen[path]
}

// party 是一个账号的一对端点：一个出口节点和一个发起端，共用一份 Relay 设置。
type party struct {
	cfg    RelayConfig
	exit   *Exit
	dialer *Dialer
}

func newParty(t *testing.T, url, token, email, nodeID string) *party {
	t.Helper()
	host, key := newSigner(t), newSigner(t)
	p := &party{cfg: RelayConfig{URL: "ws" + strings.TrimPrefix(url, "http"), Token: token, User: email}}
	p.exit = &Exit{NodeID: nodeID, Relay: p.cfg, HostKey: host, TunnelPub: key.PublicKey(), Version: "t", Log: quiet}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go p.exit.Run(ctx)
	p.dialer = &Dialer{
		Transport: RelayTransport(func() RelayConfig { return p.cfg }),
		TunnelKey: func() (ssh.Signer, error) { return key, nil },
		// 只认自己这个账号的节点的身份密钥：连到别人的同名节点会在隧道认证上失败。
		NodeKey: func(string) (ssh.PublicKey, bool) { return host.PublicKey(), true },
	}
	t.Cleanup(p.dialer.Close)
	waitFor(t, func() bool { return p.exit.Status().Connected })
	return p
}

func userOf(t *testing.T, h http.Header) string {
	t.Helper()
	raw := h.Get(relay.HeaderUser)
	if raw == "" {
		return ""
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		t.Fatalf("%s 不是不带填充的 base64url: %q", relay.HeaderUser, raw)
	}
	return string(b)
}

// 『Agent 向 Relay 表明邮箱』：四种请求都带邮箱，协议版本仍是 1。
func TestRelayUserHeader(t *testing.T) {
	rs := relay.New(relay.Config{Token: "secret-token-0123456789"}, quiet)
	_, token, err := rs.AddUser("alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	srv := httptest.NewServer(rec.wrap(rs.Handler()))
	t.Cleanup(srv.Close)

	p := newParty(t, srv.URL, token, "alice@example.com", "office")
	c, err := p.dialer.Dial(context.Background(), "office", echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c, "经用户令牌的隧道")
	_ = c.Close()
	if _, err := QueryRelay(context.Background(), p.cfg); err != nil {
		t.Fatal(err)
	}
	req, err := p.cfg.NodesRequest(context.Background())
	if err != nil || userOf(t, req.Header) != "alice@example.com" {
		t.Fatalf("NodesRequest 的请求头: %v %v", req, err)
	}
	for _, path := range []string{"/v1/nodes", "/v1/control", "/v1/connect", "/v1/accept"} {
		h := rec.get(path)
		if h == nil {
			t.Fatalf("没有见到 %s 的请求", path)
		}
		if got := userOf(t, h); got != "alice@example.com" {
			t.Errorf("%s 的 %s = %q", path, relay.HeaderUser, got)
		}
		if got := h.Get(relay.HeaderProto); got != "1" {
			t.Errorf("%s 的协议版本 = %q，应仍是 1", path, got)
		}
	}

	// 没有配置邮箱时不带这个请求头。
	bare := RelayConfig{URL: p.cfg.URL, Token: "secret-token-0123456789"}
	if _, err := QueryRelay(context.Background(), bare); err != nil {
		t.Fatal(err)
	}
	if _, has := rec.get("/v1/nodes")[http.CanonicalHeaderKey(relay.HeaderUser)]; has {
		t.Error("没有邮箱时不该带 X-WebSSH-User")
	}

	// 邮箱不随 Relay 设置写进保险库或本机文件。
	raw, _ := json.Marshal(p.cfg)
	if strings.Contains(string(raw), "alice") || strings.Contains(strings.ToLower(string(raw)), "user") {
		t.Errorf("RelayConfig 序列化后带上了邮箱: %s", raw)
	}
}

// Relay 以三个新错误码拒绝时，错误信息里有它给出的说明。
func TestRelayRejectMessages(t *testing.T) {
	rs := relay.New(relay.Config{Token: "secret-token-0123456789"}, quiet)
	_, token, _ := rs.AddUser("alice@example.com", "")
	srv := httptest.NewServer(rs.Handler())
	t.Cleanup(srv.Close)
	off := relay.New(relay.Config{Token: "secret-token-0123456789", SharedTokenOff: true}, quiet)
	srvOff := httptest.NewServer(off.Handler())
	t.Cleanup(srvOff.Close)
	ctx := context.Background()

	_, err := QueryRelay(ctx, RelayConfig{URL: srv.URL, Token: token, User: "bob@example.com"})
	if !errors.Is(err, ErrRelayUnavailable) || !strings.Contains(err.Error(), "属于另一个邮箱") {
		t.Errorf("USER_MISMATCH: %v", err)
	}
	_ = rs.DisableUser("alice@example.com")
	_, err = QueryRelay(ctx, RelayConfig{URL: srv.URL, Token: token, User: "alice@example.com"})
	if !errors.Is(err, ErrRelayUnavailable) || !strings.Contains(err.Error(), "已被停用") {
		t.Errorf("USER_DISABLED: %v", err)
	}
	// 建隧道时的拒绝也带说明。
	d := &Dialer{Transport: RelayTransport(func() RelayConfig { return RelayConfig{URL: srv.URL, Token: token} }),
		TunnelKey: func() (ssh.Signer, error) { return newSigner(t), nil },
		NodeKey:   func(string) (ssh.PublicKey, bool) { return newSigner(t).PublicKey(), true }}
	t.Cleanup(d.Close)
	if _, err := d.Dial(ctx, "office", "127.0.0.1:1"); err == nil || !strings.Contains(err.Error(), "已被停用") {
		t.Errorf("被停用的用户建隧道: %v", err)
	}
	_, err = QueryRelay(ctx, RelayConfig{URL: srvOff.URL, Token: "secret-token-0123456789"})
	if !errors.Is(err, ErrRelayUnavailable) || !strings.Contains(err.Error(), "不再接受共享令牌") {
		t.Errorf("SHARED_TOKEN_DISABLED: %v", err)
	}
}

// 两个用户共用一台 Relay：各自能用，互相看不到也连不上，停用一个不影响另一个。
func TestTwoUsersOneRelay(t *testing.T) {
	rs := relay.New(relay.Config{Token: "secret-token-0123456789"}, quiet)
	_, at, _ := rs.AddUser("alice@example.com", "")
	_, bt, _ := rs.AddUser("bob@example.com", "")
	srv := httptest.NewServer(rs.Handler())
	t.Cleanup(srv.Close)
	ctx := context.Background()

	// 两人的节点 ID 相同，各自在线，互不顶替。
	alice := newParty(t, srv.URL, at, "alice@example.com", "office")
	bob := newParty(t, srv.URL, bt, "bob@example.com", "office")
	target := echoServer(t)

	ac, err := alice.dialer.Dial(ctx, "office", target)
	if err != nil {
		t.Fatalf("Alice 连自己的节点: %v", err)
	}
	roundTrip(t, ac, "alice")
	bc, err := bob.dialer.Dial(ctx, "office", target)
	if err != nil {
		t.Fatalf("Bob 连自己的节点: %v", err)
	}
	roundTrip(t, bc, "bob")
	if !alice.exit.Status().Connected || !bob.exit.Status().Connected {
		t.Fatal("同 ID 的两个节点应各自在线")
	}
	for name, p := range map[string]*party{"Alice": alice, "Bob": bob} {
		st, err := QueryRelay(ctx, p.cfg)
		if err != nil || len(st.Nodes) != 1 || st.Nodes[0].ID != "office" {
			t.Fatalf("%s 看到的节点: %+v %v", name, st, err)
		}
	}

	// Bob 另有一个节点，Alice 看不到也连不上。
	bob2 := newParty(t, srv.URL, bt, "bob@example.com", "bob-only")
	if st, _ := QueryRelay(ctx, alice.cfg); len(st.Nodes) != 1 {
		t.Fatalf("Alice 不该看到 Bob 的节点: %+v", st.Nodes)
	}
	if _, err := alice.dialer.Dial(ctx, "bob-only", target); !errors.Is(err, ErrNodeOffline) {
		t.Fatalf("Alice 连 Bob 的节点应得到“不在线”: %v", err)
	}
	if n := bob2.exit.Status().Tunnels; n != 0 {
		t.Fatalf("Bob 的节点不该收到 Alice 的连接: %d", n)
	}

	// 停用 Alice：她的隧道断开、连不回来；Bob 已有的连接和新连接都不受影响。
	if err := rs.DisableUser("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	_ = ac.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := ac.Read(make([]byte, 1)); err == nil {
		t.Fatal("停用后 Alice 已有的连接应断开")
	}
	waitFor(t, func() bool { return !alice.exit.Status().Connected })
	if _, err := alice.dialer.Dial(ctx, "office", target); err == nil || !strings.Contains(err.Error(), "已被停用") {
		t.Fatalf("停用后 Alice 再连: %v", err)
	}
	roundTrip(t, bc, "bob still here")
	bc2, err := bob.dialer.Dial(ctx, "office", target)
	if err != nil {
		t.Fatalf("Alice 被停用后 Bob 新建连接: %v", err)
	}
	roundTrip(t, bc2, "bob again")
}
