package vault

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"math/big"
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
	"github.com/xuebkgithub/webssh/internal/relaypin"
)

// tlsRelayFor 起一个开了 TLS（httptest 的自签证书）、中转到 upstream 的 Relay，记下收到的请求数。
// own 为真时用一张新生成的证书：httptest 的服务器共用同一张内置证书，指纹都一样。
func tlsRelayFor(t *testing.T, upstream string, own bool) (rr RelayRoute, pin string, hits *atomic.Int64) {
	t.Helper()
	s := relay.New(relay.Config{Token: relayTok, VaultUpstream: upstream}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	hits = &atomic.Int64{}
	h := s.Handler()
	hs := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		h.ServeHTTP(w, r)
	}))
	if own {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		hs.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	}
	hs.StartTLS()
	t.Cleanup(hs.Close)
	pin = relaypin.OfCert(hs.Certificate())
	return RelayRoute{URL: "wss://" + hs.Listener.Addr().String(), Token: relayTok}, pin, hits
}

// 保险库盲管道经开了 TLS、带指纹的 Relay 建立；指纹不对时失败，Relay 收不到任何请求。
func TestRoutePipePinnedRelay(t *testing.T) {
	srv := tlsOn(t, "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("vault:" + r.URL.Path))
	}))
	u, _ := url.Parse(srv.URL)
	rr, pin, _ := tlsRelayFor(t, "tcp://"+u.Host, false)

	rr.Pin = pin
	c, _ := routed(t, "https://example.com:"+u.Port(), RouteRelay, rr)
	trust(c, srv)
	status, body, err := fetch(c, http.MethodGet, "/alive", nil)
	if err != nil || status != 200 || body != "vault:/alive" {
		t.Fatalf("经带指纹的 Relay 应能访问保险库: %d %q %v", status, body, err)
	}

	// 指纹不对：失败，Relay 一个请求都没收到。
	rr2, pin2, hits2 := tlsRelayFor(t, "tcp://"+u.Host, true)
	if pin2 == pin {
		t.Fatal("两个 Relay 的证书应当不同")
	}
	rr2.Pin = pin // 是第一个 Relay 的指纹，不是这一个的
	c2, _ := routed(t, "https://example.com:"+u.Port(), RouteRelay, rr2)
	trust(c2, srv)
	_, _, err = fetch(c2, http.MethodGet, "/alive", nil)
	if kind, got := relaypin.Problem(err); kind != relaypin.Mismatch || got != pin2 {
		t.Fatalf("应是指纹不一致并带回对方的指纹: %q %q %v", kind, got, err)
	}
	if n := hits2.Load(); n != 0 {
		t.Fatalf("指纹不对时 Relay 收到了 %d 个请求", n)
	}

	// 没有指纹：按系统 CA 校验，自签证书不受信任。
	rr2.Pin = ""
	c3, _ := routed(t, "https://example.com:"+u.Port(), RouteRelay, rr2)
	trust(c3, srv)
	_, _, err = fetch(c3, http.MethodGet, "/alive", nil)
	if kind, _ := relaypin.Problem(err); kind != relaypin.Untrusted {
		t.Fatalf("没有指纹时应是证书不受信任: %v", err)
	}
	if hits2.Load() != 0 {
		t.Fatal("证书不受信任时不该发出请求")
	}
	var de *DialError
	if !errors.As(err, &de) || de.Stage != StageTLS {
		t.Fatalf("应停在 TLS 阶段: %v", err)
	}
}

// 指纹算在 Relay 设置里：只换了指纹也是换了设置。
func TestRelayRouteKeyIncludesPin(t *testing.T) {
	a := RelayRoute{URL: "wss://r", Token: relayTok}
	b := a
	b.Pin = "SHA256:x"
	if a.key() == b.key() {
		t.Fatal("指纹不同的两份设置应当不同")
	}
}

// 换了指纹之后，不复用按旧指纹握手的空闲连接：中间出过一次 Relay 的错误（问到的中转方式被忘掉）也一样。
func TestRouteNewPinDropsOldConnections(t *testing.T) {
	vs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("vault:" + r.URL.Path))
	}))
	t.Cleanup(vs.Close)
	rr, pin, _ := tlsRelayFor(t, vs.URL, true)
	var mu sync.Mutex
	rr.Pin = pin
	cur := rr
	c, _ := routed(t, "https://example.com", RouteRelay, rr)
	c.SetRoute(func() string { return RouteRelay }, func() (RelayRoute, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, true
	}, nil)
	if status, body, err := fetch(c, http.MethodGet, "/alive", nil); err != nil || status != 200 || body != "vault:/alive" {
		t.Fatalf("经带指纹的 Relay 应能访问: %d %q %v", status, body, err)
	}
	c.route.forgetKind() // 例如之前有一次 Relay 的错误
	mu.Lock()
	cur.Pin = "SHA256:" + strings.Repeat("A", 43)
	mu.Unlock()
	_, _, err := fetch(c, http.MethodGet, "/alive", nil)
	if kind, got := relaypin.Problem(err); kind != relaypin.Mismatch || got != pin {
		t.Fatalf("换成不对的指纹之后应当失败，不能复用旧连接: %q %q %v", kind, got, err)
	}
}

// connectProxy 是一个最简单的 HTTP CONNECT 代理，记下经它建立的隧道数。
func connectProxy(t *testing.T) (*url.URL, *atomic.Int64) {
	t.Helper()
	n := &atomic.Int64{}
	ps := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "only CONNECT", http.StatusMethodNotAllowed)
			return
		}
		up, err := net.Dial("tcp", r.Host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		n.Add(1)
		w.WriteHeader(http.StatusOK)
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			_ = up.Close()
			return
		}
		go func() { _, _ = io.Copy(up, conn); _ = up.Close() }()
		_, _ = io.Copy(conn, up)
		_ = conn.Close()
	}))
	t.Cleanup(ps.Close)
	u, _ := url.Parse(ps.URL)
	return u, n
}

// 到 Relay 的连接经 HTTP 代理时（标准库自己握手），同样按指纹校验：指纹不对就失败，不发请求。
func TestRoutePinnedRelayViaProxy(t *testing.T) {
	vs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("vault:" + r.URL.Path))
	}))
	t.Cleanup(vs.Close)
	rr, pin, hits := tlsRelayFor(t, vs.URL, true)
	proxy, tunnels := connectProxy(t)
	for _, tc := range []struct {
		name, pin, want string
	}{
		{"指纹不对", "SHA256:" + strings.Repeat("A", 43), relaypin.Mismatch},
		{"没有指纹", "", relaypin.Untrusted},
		{"指纹相同", pin, ""},
	} {
		before := hits.Load()
		r := rr
		r.Pin = tc.pin
		c, _ := routed(t, "https://example.com", RouteRelay, r)
		c.route.hop.Proxy = http.ProxyURL(proxy)
		status, body, err := fetch(c, http.MethodGet, "/alive", nil)
		if tc.want == "" {
			if err != nil || status != 200 || body != "vault:/alive" {
				t.Fatalf("%s：经代理应能访问: %d %q %v", tc.name, status, body, err)
			}
			continue
		}
		if kind, got := relaypin.Problem(err); kind != tc.want || got != pin {
			t.Fatalf("%s：应是 %q 并带回对方的指纹，实际 %q %q %v", tc.name, tc.want, kind, got, err)
		}
		if hits.Load() != before {
			t.Fatalf("%s：Relay 不该收到请求", tc.name)
		}
	}
	if tunnels.Load() == 0 {
		t.Fatal("请求应当经过代理")
	}
}
