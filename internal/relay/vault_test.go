package relay

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestParseVaultUpstream(t *testing.T) {
	for raw, want := range map[string]string{
		"":                               VaultOff,
		"tcp://10.0.0.5:443":             VaultPipe,
		"tcp://vault.example.com:443":    VaultPipe,
		"http://127.0.0.1:8080":          VaultHTTP,
		"https://vault.example.com/":     VaultHTTP,
		"https://vault.example.com/base": VaultHTTP,
	} {
		if got, err := ParseVaultUpstream(raw); err != nil || got != want {
			t.Errorf("%q: got %q, %v，应为 %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"vault.example.com", "tcp://host", "tcp://host:0", "tcp://host:443/x", "ftp://host", "http://u:p@host", "https://host/?a=1"} {
		if _, err := ParseVaultUpstream(raw); err == nil {
			t.Errorf("%q 应当被拒绝", raw)
		}
	}
}

func vaultReq(t *testing.T, method, url string, h http.Header) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	req.Header = h
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func vaultHdr(token string) http.Header {
	h := http.Header{}
	if token != "" {
		h.Set(HeaderToken, token)
	}
	h.Set(HeaderProto, "1")
	return h
}

// 没有配置上游时，这组路径不存在，/v1/nodes 报告没有开。
func TestVaultOff(t *testing.T) {
	_, url := start(t, Config{})
	if code, body := get(t, url+"/v1/nodes", hdr(tok, "1", "")); code != 200 || body["vault"] != "" {
		t.Fatalf("code=%d vault=%v", code, body["vault"])
	}
	for _, p := range []string{"/v1/vault/http/alive", "/v1/vault/pipe"} {
		if resp, _ := vaultReq(t, http.MethodGet, url+p, vaultHdr(tok)); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d，应为 404", p, resp.StatusCode)
		}
	}
}

func TestVaultHTTP(t *testing.T) {
	var mu sync.Mutex
	var seen []*http.Request
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Clone(context.Background()))
		mu.Unlock()
		w.Header().Set(HeaderError, "FORGED")
		if r.URL.Path == "/base/api/sync" {
			w.WriteHeader(http.StatusUnauthorized)
		}
		w.Write([]byte("up:" + r.URL.Path + "?" + r.URL.RawQuery))
	}))
	defer up.Close()
	s, url := start(t, Config{VaultUpstream: up.URL + "/base/"})
	if s.VaultMode() != VaultHTTP {
		t.Fatalf("mode=%q", s.VaultMode())
	}
	if _, body := get(t, url+"/v1/nodes", hdr(tok, "1", "")); body["vault"] != "http" {
		t.Fatalf("vault=%v", body["vault"])
	}

	h := vaultHdr(tok)
	h.Set("Authorization", "Bearer vw-access-token")
	h.Set("X-Forwarded-For", "6.6.6.6")
	resp, body := vaultReq(t, http.MethodGet, url+"/v1/vault/http/api/sync?excludeDomains=true", h)
	// 上游答的 401 原样带回，而且不能带着 Relay 的错误标记。
	if resp.StatusCode != http.StatusUnauthorized || body != "up:/base/api/sync?excludeDomains=true" || resp.Header.Get(HeaderError) != "" {
		t.Fatalf("code=%d body=%q mark=%q", resp.StatusCode, body, resp.Header.Get(HeaderError))
	}
	mu.Lock()
	got := seen[0]
	mu.Unlock()
	if got.Header.Get("Authorization") != "Bearer vw-access-token" {
		t.Errorf("Vaultwarden 的访问令牌没有带到上游: %q", got.Header.Get("Authorization"))
	}
	if got.Header.Get(HeaderToken) != "" || got.Header.Get(HeaderProto) != "" {
		t.Errorf("Relay 的请求头不该带给上游: %v", got.Header)
	}
	if ip := got.Header.Get("X-Real-IP"); ip != "127.0.0.1" || got.Header.Get("X-Forwarded-For") != "127.0.0.1" {
		t.Errorf("来源地址应当是 Relay 看到的那个: X-Real-IP=%q XFF=%q", ip, got.Header.Get("X-Forwarded-For"))
	}

	// 令牌不对：Relay 自己答 401，带标记。
	for _, bad := range []string{"", "wrong"} {
		resp, _ := vaultReq(t, http.MethodGet, url+"/v1/vault/http/alive", vaultHdr(bad))
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get(HeaderError) != "UNAUTHORIZED" {
			t.Errorf("令牌 %q: code=%d mark=%q", bad, resp.StatusCode, resp.Header.Get(HeaderError))
		}
	}
	// Authorization 里放 Relay 令牌在这组路径上不算数。
	if resp, _ := vaultReq(t, http.MethodGet, url+"/v1/vault/http/alive", hdr(tok, "1", "")); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("code=%d，应为 401", resp.StatusCode)
	}

	// 白名单之外的路径不通，上游也收不到。
	mu.Lock()
	before := len(seen)
	mu.Unlock()
	for _, c := range []struct{ method, path string }{
		{"GET", "/admin"}, {"GET", "/admin/users"}, {"GET", "/api/accounts/profile"}, {"POST", "/api/sync"},
		{"GET", "/identity/connect/token"}, {"POST", "/alive"}, {"GET", "/api/ciphersx"}, {"GET", "/"},
	} {
		resp, _ := vaultReq(t, c.method, url+"/v1/vault/http"+c.path, vaultHdr(tok))
		if resp.StatusCode != http.StatusNotFound || resp.Header.Get(HeaderError) != "NOT_FOUND" {
			t.Errorf("%s %s: code=%d mark=%q，应为 404", c.method, c.path, resp.StatusCode, resp.Header.Get(HeaderError))
		}
	}
	for _, c := range []struct{ method, path string }{
		{"GET", "/alive"}, {"POST", "/identity/accounts/prelogin"}, {"POST", "/identity/connect/token"},
		{"POST", "/api/ciphers"}, {"PUT", "/api/ciphers/abc"}, {"PUT", "/api/ciphers/abc/delete"}, {"DELETE", "/api/folders/abc"},
	} {
		if resp, _ := vaultReq(t, c.method, url+"/v1/vault/http"+c.path, vaultHdr(tok)); resp.StatusCode != http.StatusOK {
			t.Errorf("%s %s: code=%d，应当放行", c.method, c.path, resp.StatusCode)
		}
	}
	mu.Lock()
	if n := len(seen) - before; n != 7 {
		t.Errorf("上游收到 %d 个请求，应为 7", n)
	}
	mu.Unlock()

	// 上游挂了：502，带标记。
	up.Close()
	resp, _ = vaultReq(t, http.MethodGet, url+"/v1/vault/http/alive", vaultHdr(tok))
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(HeaderError) != "VAULT_UPSTREAM_DOWN" {
		t.Errorf("code=%d mark=%q", resp.StatusCode, resp.Header.Get(HeaderError))
	}
	if st := s.Stats(); st.Vault != "http" || st.VaultConnections != 0 {
		t.Errorf("stats=%+v", st)
	}
}

func TestVaultPipe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	s, url := start(t, Config{VaultUpstream: "tcp://" + ln.Addr().String(), VaultMaxConnections: 1})
	if _, body := get(t, url+"/v1/nodes", hdr(tok, "1", "")); body["vault"] != "pipe" {
		t.Fatalf("vault=%v", body["vault"])
	}
	// 反向代理那组路径在这种方式下不存在。
	if resp, _ := vaultReq(t, http.MethodGet, url+"/v1/vault/http/alive", vaultHdr(tok)); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("code=%d", resp.StatusCode)
	}
	if resp, _ := vaultReq(t, http.MethodGet, url+"/v1/vault/pipe", hdr("wrong", "1", "")); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("code=%d，应为 401", resp.StatusCode)
	}

	c := ws(t, url+"/v1/vault/pipe", hdr(tok, "1", ""))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	msg := []byte(strings.Repeat("密文", 5000))
	if err := c.Write(ctx, websocket.MessageBinary, msg); err != nil {
		t.Fatal(err)
	}
	var got []byte
	for len(got) < len(msg) {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, data...)
	}
	if string(got) != string(msg) {
		t.Fatal("管道里的数据变了")
	}
	if st := s.Stats(); st.VaultConnections != 1 {
		t.Fatalf("连接数 %d，应为 1", st.VaultConnections)
	}
	// 上限是 1，第二条被拒。
	if resp, _ := vaultReq(t, http.MethodGet, url+"/v1/vault/pipe", hdr(tok, "1", "")); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("code=%d，应为 429", resp.StatusCode)
	}
	c.CloseNow()
	deadline := time.Now().Add(3 * time.Second)
	for s.Stats().VaultConnections != 0 {
		if time.Now().After(deadline) {
			t.Fatal("连接断开后名额没有还回来")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 上游连不上：握手之前就答 502。
	ln.Close()
	if resp, _ := vaultReq(t, http.MethodGet, url+"/v1/vault/pipe", hdr(tok, "1", "")); resp.StatusCode != http.StatusBadGateway || resp.Header.Get(HeaderError) != "VAULT_UPSTREAM_DOWN" {
		t.Fatalf("code=%d mark=%q", resp.StatusCode, resp.Header.Get(HeaderError))
	}
}
