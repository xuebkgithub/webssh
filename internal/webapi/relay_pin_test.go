package webapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/relaypin"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

const pinTestToken = "tok-0123456789abcdef"

func pinServer(t *testing.T) *Server {
	t.Helper()
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// selfSignedRelay 起一个开了 TLS 的真 Relay，用一张新生成的自签证书（地址是 IP），返回 wss 地址和指纹。
func selfSignedRelay(t *testing.T) (string, string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	rs := relay.New(relay.Config{Token: pinTestToken}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ts := httptest.NewUnstartedServer(rs.Handler())
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return "wss://" + strings.TrimPrefix(ts.URL, "https://"), relaypin.OfCert(c)
}

func strp(s string) *string { return &s }

// saveRelayLike 走一遍 PUT /relay 在写保险库之前的步骤：算出新的设置并试连。
func saveRelayLike(s *Server, cur tunnel.RelayConfig, in relayInput) (tunnel.RelayConfig, *apiError) {
	next, err := nextRelay(cur, in)
	if err == nil {
		err = checkRelay(context.Background(), next)
	}
	if err != nil {
		return next, s.toAPIError(err)
	}
	return next, nil
}

// 『保存 Relay 设置时确认证书指纹』的"第一次连自签证书的 Relay""确认指纹后保存""指纹不对"。
func TestPutRelayPinFlow(t *testing.T) {
	s := pinServer(t)
	url, pin := selfSignedRelay(t)
	acc := &node.Account{}

	// 第一次：没有给指纹。502 RELAY_CERT_UNTRUSTED，带回指纹；设置不变。
	_, e := saveRelayLike(s, acc.Relay, relayInput{URL: url, Token: strp(pinTestToken)})
	if e == nil || e.Status != http.StatusBadGateway || e.Code != "RELAY_CERT_UNTRUSTED" || e.Extra["pin"] != pin {
		t.Fatalf("第一次应要求确认指纹: %+v", e)
	}
	if acc.Relay.URL != "" {
		t.Fatal("设置不该变")
	}

	// 确认指纹之后保存。
	next, e := saveRelayLike(s, acc.Relay, relayInput{URL: url, Token: strp(pinTestToken), Pin: strp(pin)})
	if e != nil || next.Pin != pin {
		t.Fatalf("确认指纹后应能保存: %+v %+v", e, next)
	}
	acc.Relay = next
	if v := relayView(acc); v["pin"] != pin || v["url"] != url {
		t.Fatalf("GET /relay 应返回指纹: %v", v)
	}

	// 指纹不对：502 RELAY_CERT_MISMATCH，带回实际的指纹。
	wrong := "SHA256:" + strings.Repeat("A", 43)
	_, e = saveRelayLike(s, acc.Relay, relayInput{URL: url, Token: strp(pinTestToken), Pin: strp(wrong)})
	if e == nil || e.Status != http.StatusBadGateway || e.Code != "RELAY_CERT_MISMATCH" || e.Extra["pin"] != pin {
		t.Fatalf("指纹不对应拒绝: %+v", e)
	}

	// pin 为 null 且地址没变：保留原来的指纹，照样连得上。
	if next, e := saveRelayLike(s, acc.Relay, relayInput{URL: url, Token: nil}); e != nil || next.Pin != pin {
		t.Fatalf("pin 为 null 应保留原来的: %+v %+v", e, next)
	}
	// 空串：不再固定。
	if next, _ := nextRelay(acc.Relay, relayInput{URL: url, Pin: strp("")}); next.Pin != "" {
		t.Fatalf("空串应清掉指纹: %+v", next)
	}
}

// 『保存 Relay 设置时确认证书指纹』的"换了地址不沿用指纹""ws 地址不能带指纹"，以及指纹的写法。
func TestPutRelayPinRules(t *testing.T) {
	s := pinServer(t)
	pin := "SHA256:" + strings.Repeat("A", 43)
	cur := tunnel.RelayConfig{URL: "wss://relay.example.com", Token: pinTestToken, Pin: pin}

	next, err := nextRelay(cur, relayInput{URL: "wss://other.example.com", Token: nil})
	if err != nil || next.Pin != "" || next.Token != pinTestToken {
		t.Fatalf("换了地址不应沿用指纹: %+v %v", next, err)
	}
	// 地址只是写法不同（末尾的斜杠、https://）不算换了地址。
	if next, _ := nextRelay(cur, relayInput{URL: "https://relay.example.com/"}); next.Pin != pin {
		t.Fatalf("同一个地址应保留指纹: %+v", next)
	}

	for name, in := range map[string]relayInput{
		"ws 地址带指纹":   {URL: "ws://192.0.2.10:8080", Token: strp(pinTestToken), Pin: strp(pin)},
		"http 地址带指纹": {URL: "http://192.0.2.10:8080", Token: strp(pinTestToken), Pin: strp(pin)},
		"指纹写法不对":     {URL: "wss://relay.example.com", Token: strp(pinTestToken), Pin: strp("SHA256:abc")},
		"指纹带填充":      {URL: "wss://relay.example.com", Token: strp(pinTestToken), Pin: strp(pin + "=")},
	} {
		_, err := nextRelay(cur, in)
		if e := s.toAPIError(err); err == nil || e.Status != http.StatusBadRequest || e.Code != "BAD_REQUEST" {
			t.Errorf("%s：应 400 BAD_REQUEST，实际 %v", name, err)
		}
	}
	// ws 地址、pin 为 null：原来的指纹清掉，不报错。
	if next, err := nextRelay(cur, relayInput{URL: "ws://192.0.2.10:8080"}); err != nil || next.Pin != "" {
		t.Fatalf("换成 ws 地址应清掉指纹: %+v %v", next, err)
	}
	// 旧版 Agent 把地址改成了 ws://，顶层的指纹还在：照原样保存（pin 为 null）不报错，指纹清掉，
	// GET /relay 也不显示它。
	stale := tunnel.RelayConfig{URL: "ws://192.0.2.10:8080", Token: pinTestToken, Pin: pin}
	if next, err := nextRelay(stale, relayInput{URL: stale.URL}); err != nil || next.Pin != "" {
		t.Fatalf("ws 地址上残留的指纹应清掉: %+v %v", next, err)
	}
	if v := relayView(&node.Account{Relay: stale}); v["pin"] != "" {
		t.Fatalf("ws 地址不该显示指纹: %v", v)
	}
	// 没有指纹时 GET /relay 的 pin 是空串。
	if v := relayView(&node.Account{}); v["pin"] != "" {
		t.Fatalf("%v", v)
	}
}
