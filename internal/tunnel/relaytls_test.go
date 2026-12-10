package tunnel

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/relaypin"
)

const tlsTestToken = "tok-0123456789abcdef"

// selfSigned 生成一张只有 127.0.0.1 的自签证书，有效期 [notBefore, notAfter]。
func selfSigned(t *testing.T, notBefore, notAfter time.Time) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "relay"},
		NotBefore: notBefore, NotAfter: notAfter, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: c}, relaypin.OfCert(c)
}

// tlsRelay 是一个开了 TLS 的真 Relay，记下它收到了多少个 HTTP 请求。
type tlsRelay struct {
	url  string // wss://127.0.0.1:端口
	pin  string
	hits atomic.Int64
}

func startTLSRelay(t *testing.T, cert tls.Certificate, pin string) *tlsRelay {
	t.Helper()
	rs := relay.New(relay.Config{Token: tlsTestToken}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	tr := &tlsRelay{pin: pin}
	h := rs.Handler()
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tr.hits.Add(1)
		h.ServeHTTP(w, r)
	}))
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}}
	ts.Config.ErrorLog = nil
	ts.StartTLS()
	t.Cleanup(ts.Close)
	tr.url = "wss://" + strings.TrimPrefix(ts.URL, "https://")
	return tr
}

func newTLSRelay(t *testing.T) *tlsRelay {
	cert, pin := selfSigned(t, time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour))
	return startTLSRelay(t, cert, pin)
}

func certErr(t *testing.T, err error) *CertError {
	t.Helper()
	var ce *CertError
	if !errors.As(err, &ce) {
		t.Fatalf("应是证书错误，实际 %v", err)
	}
	return ce
}

// 『Agent 固定 Relay 的证书公钥』的"指纹相同时连上自签证书的 Relay"（地址是 IP）。
func TestPinnedQuery(t *testing.T) {
	r := newTLSRelay(t)
	cfg := RelayConfig{URL: r.url, Token: tlsTestToken, Pin: r.pin}
	if _, err := QueryRelay(context.Background(), cfg); err != nil {
		t.Fatalf("指纹相同时应能查询: %v", err)
	}
}

// 『Agent 固定 Relay 的证书公钥』的"指纹不同时不发令牌"。
func TestPinMismatchSendsNothing(t *testing.T) {
	r := newTLSRelay(t)
	_, other := selfSigned(t, time.Now(), time.Now().Add(time.Hour))
	cfg := RelayConfig{URL: r.url, Token: tlsTestToken, Pin: other}
	_, err := dialWS(context.Background(), cfg, "/v1/control", nil, "n-0123456789ab")
	if !errors.Is(err, ErrCertMismatch) {
		t.Fatalf("控制连接应因指纹不一致失败: %v", err)
	}
	if ce := certErr(t, err); ce.Pin != r.pin {
		t.Fatalf("错误里应带 Relay 实际的指纹 %s，实际 %s", r.pin, ce.Pin)
	}
	if _, err := QueryRelay(context.Background(), cfg); !errors.Is(err, ErrCertMismatch) {
		t.Fatalf("查询节点也应失败: %v", err)
	}
	if n := r.hits.Load(); n != 0 {
		t.Fatalf("Relay 收到了 %d 个请求，指纹不对时一个都不该发", n)
	}
	// 仍然算 Relay 不可用：已有的按 ErrRelayUnavailable 处理的地方不受影响。
	if !errors.Is(err, ErrRelayUnavailable) {
		t.Fatalf("证书错误也应是 ErrRelayUnavailable: %v", err)
	}
}

// 『Agent 固定 Relay 的证书公钥』的"没有指纹时按系统 CA 校验"。
func TestNoPinUsesSystemCA(t *testing.T) {
	r := newTLSRelay(t)
	_, err := QueryRelay(context.Background(), RelayConfig{URL: r.url, Token: tlsTestToken})
	if !errors.Is(err, ErrCertUntrusted) {
		t.Fatalf("自签证书没有指纹时应是证书不受信任: %v", err)
	}
	if ce := certErr(t, err); ce.Pin != r.pin {
		t.Fatalf("错误里应带 Relay 证书的指纹 %s，实际 %s", r.pin, ce.Pin)
	}
	if n := r.hits.Load(); n != 0 {
		t.Fatalf("证书不受信任时不该发出请求，Relay 收到了 %d 个", n)
	}
}

// 『Agent 固定 Relay 的证书公钥』的"过期但指纹相同"。
func TestPinnedExpired(t *testing.T) {
	cert, pin := selfSigned(t, time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour))
	r := startTLSRelay(t, cert, pin)
	if _, err := QueryRelay(context.Background(), RelayConfig{URL: r.url, Token: tlsTestToken, Pin: pin}); err != nil {
		t.Fatalf("过期但指纹相同应能查询: %v", err)
	}
}

// 没有指纹时 TLSConfig 是 nil（系统默认），有指纹时只看叶子证书的公钥。
func TestRelayTLSConfig(t *testing.T) {
	if (RelayConfig{URL: "wss://x"}).TLSConfig() != nil {
		t.Fatal("没有指纹时应用系统默认的设置")
	}
	c := (RelayConfig{URL: "wss://x", Pin: "SHA256:" + strings.Repeat("A", 43)}).TLSConfig()
	if c == nil || c.VerifyConnection == nil || c.MinVersion < tls.VersionTLS12 {
		t.Fatalf("有指纹时的设置不对: %+v", c)
	}
	if c.VerifyConnection(tls.ConnectionState{}) == nil {
		t.Fatal("没有证书时应拒绝")
	}
}

// 控制连接、发起连接、拨入配对都经自签证书、固定了指纹的 Relay 建立。
func TestTunnelOverPinnedTLSRelay(t *testing.T) {
	r := newTLSRelay(t)
	cfg := RelayConfig{URL: r.url, Token: tlsTestToken, Pin: r.pin}
	node, tunnelKey := newSigner(t), newSigner(t)
	exit := &Exit{NodeID: "office", Relay: cfg, HostKey: node, TunnelPub: tunnelKey.PublicKey(), Version: "t", Log: quiet}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go exit.Run(ctx)
	waitFor(t, func() bool { return exit.Status().Connected })

	d := &Dialer{
		Transport: RelayTransport(func() RelayConfig { return cfg }),
		TunnelKey: func() (ssh.Signer, error) { return tunnelKey, nil },
		NodeKey:   func(string) (ssh.PublicKey, bool) { return node.PublicKey(), true },
	}
	t.Cleanup(d.Close)
	c, err := d.Dial(context.Background(), "office", echoServer(t))
	if err != nil {
		t.Fatalf("经 TLS 的 Relay 发起连接失败: %v", err)
	}
	roundTrip(t, c, "over wss")
	_ = c.Close()

	// 指纹不对的出口节点连不上，状态里说明原因。
	_, other := selfSigned(t, time.Now(), time.Now().Add(time.Hour))
	bad := &Exit{NodeID: "home", Relay: RelayConfig{URL: r.url, Token: tlsTestToken, Pin: other}, HostKey: newSigner(t), TunnelPub: tunnelKey.PublicKey(), Log: quiet}
	go bad.Run(ctx)
	waitFor(t, func() bool { return strings.Contains(bad.Status().Error, "指纹") })
	if bad.Status().Connected {
		t.Fatal("指纹不对时不该连上")
	}
}

// AdminURL：wss 换成 https，保留路径前缀，去掉用户信息；不是 ws(s) 的报错。
func TestRelayAdminURL(t *testing.T) {
	for in, want := range map[string]string{
		"wss://relay.example.com":           "https://relay.example.com/admin/v1/users/a%2Fb?q=x",
		"wss://relay.example.com/":          "https://relay.example.com/admin/v1/users/a%2Fb?q=x",
		"wss://u:p@relay.example.com/relay": "https://relay.example.com/relay/admin/v1/users/a%2Fb?q=x",
		"ws://192.0.2.10:8080/a%20b/":       "http://192.0.2.10:8080/a%20b/admin/v1/users/a%2Fb?q=x",
	} {
		u, err := RelayConfig{URL: in}.AdminURL("/admin/v1/users/a/b", "/admin/v1/users/a%2Fb", "q=x")
		if err != nil || u.String() != want {
			t.Errorf("%s: %v %v，期望 %s", in, u, err, want)
		}
	}
	if u, err := (RelayConfig{URL: "wss://r.example.com/p"}).AdminURL("/admin/v1/overview", "", ""); err != nil || u.String() != "https://r.example.com/p/admin/v1/overview" {
		t.Errorf("没有 rawPath: %v %v", u, err)
	}
	for _, bad := range []string{"", "https://r.example.com", "wss://", "::"} {
		if _, err := (RelayConfig{URL: bad}).AdminURL("/admin/v1/overview", "", ""); err == nil {
			t.Errorf("%q 应报错", bad)
		}
	}
}
