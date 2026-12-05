package vault

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// stall 起一个只接受 TCP、不回应握手的监听：这次线上故障的样子。
func stall(t *testing.T, ip string) (port string, accepted *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Skipf("不能监听 %s: %v", ip, err)
	}
	accepted = new(atomic.Int32)
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
	})
	_, port, _ = net.SplitHostPort(ln.Addr().String())
	return port, accepted
}

func shorten(t *testing.T) {
	t.Helper()
	oldStagger, oldWait := dialStagger, retryWait
	dialStagger = 100 * time.Millisecond
	retryWait = func(int) time.Duration { return 10 * time.Millisecond }
	t.Cleanup(func() { dialStagger, retryWait = oldStagger, oldWait })
}

// tlsOn 在指定的地址和端口上起一个 HTTPS 服务。
func tlsOn(t *testing.T, addr string, h http.Handler) *httptest.Server {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("不能监听 %s: %v", addr, err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Listener.Close()
	srv.Listener = ln
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// direct 让测试不受本机代理环境变量的影响。
func direct(c *Client) *Client {
	c.route.direct.Proxy = nil
	c.route.hop.Proxy = nil
	return c
}

func trust(c *Client, srv *httptest.Server) {
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	c.dialer.tls = &tls.Config{RootCAs: pool, ServerName: "example.com"}
}

// 握手卡住的地址要放弃，换下一个地址完成请求；失败过的地址下次排到最后。
func TestDialSkipsStalledHandshake(t *testing.T) {
	shorten(t)
	// 127.0.0.2 上只接受连接不握手，127.0.0.1 的同一个端口上是真的服务。
	port, accepted := stall(t, "127.0.0.2")
	srv := tlsOn(t, "127.0.0.1:"+port, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`))
	}))
	c := direct(NewClient("https://vault.test:"+port, "dev", "test"))
	c.Tuning = func() Tuning { return Tuning{Connect: time.Second, Request: 5 * time.Second} }
	trust(c, srv)
	c.dialer.lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.2")}, {IP: net.ParseIP("127.0.0.1")}}, nil
	}
	get := func() time.Duration {
		t.Helper()
		start := time.Now()
		req, _ := http.NewRequest(http.MethodGet, c.BaseURL+"/x", nil)
		status, body, err := c.do(req, 1<<20)
		if err != nil || status != 200 || string(body) != `{"ok":true}` {
			t.Fatalf("status=%d body=%q err=%v", status, body, err)
		}
		return time.Since(start)
	}
	if took := get(); took > 900*time.Millisecond {
		t.Errorf("应当在 dialStagger 后就换到好的地址，实际用了 %v", took)
	}
	if n := accepted.Load(); n != 1 {
		t.Fatalf("卡住的地址应当被试过 1 次，实际 %d 次", n)
	}
	// 新的连接：坏地址排到最后，不再碰它。
	c.HTTP.CloseIdleConnections()
	get()
	if n := accepted.Load(); n != 1 {
		t.Errorf("失败过的地址应当排到最后，这次不该再连它，实际共 %d 次", n)
	}
}

// 所有地址都握手不了：报出阶段和试过的地址，并且算作"连不上"。
func TestDialAllStalled(t *testing.T) {
	shorten(t)
	port, _ := stall(t, "127.0.0.1")
	c := direct(NewClient("https://vault.test:"+port, "dev", "test"))
	c.Tuning = func() Tuning { return Tuning{Connect: 300 * time.Millisecond, Request: 5 * time.Second} }
	c.dialer.lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	req, _ := http.NewRequest(http.MethodGet, c.BaseURL+"/x", nil)
	start := time.Now()
	_, _, err := c.do(req, 1<<20)
	if err == nil {
		t.Fatal("应当失败")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("应当在 Connect 超时后放弃，实际用了 %v", took)
	}
	if Stage(err) != StageTLS {
		t.Errorf("阶段应当是 tls，实际 %q（%v）", Stage(err), err)
	}
	if got := Tried(err); len(got) != 1 || got[0] != "127.0.0.1" {
		t.Errorf("试过的地址不对: %v", got)
	}
	if !isUnavailable(err) {
		t.Error("握手超时应当算连不上")
	}
	if msg := describeOffline(err); !strings.Contains(msg, "TLS 握手") {
		t.Errorf("离线原因应当说明是握手: %q", msg)
	}
}

func TestDialOrder(t *testing.T) {
	d := &dialer{bad: map[string]time.Time{}}
	ips := func(ss ...string) (out []net.IPAddr) {
		for _, s := range ss {
			out = append(out, net.IPAddr{IP: net.ParseIP(s)})
		}
		return
	}
	str := func(in []net.IPAddr) string {
		var ss []string
		for _, ip := range in {
			ss = append(ss, ip.String())
		}
		return strings.Join(ss, " ")
	}
	in := ips("2001:db8::1", "2001:db8::2", "192.0.2.1", "192.0.2.2")
	if got, want := str(d.order(in)), "2001:db8::1 192.0.2.1 2001:db8::2 192.0.2.2"; got != want {
		t.Errorf("两族应当交替:\n got %s\nwant %s", got, want)
	}
	d.mark("2001:db8::1", true)
	if got, want := str(d.order(in)), "192.0.2.1 2001:db8::2 192.0.2.2 2001:db8::1"; got != want {
		t.Errorf("失败过的应当排到最后:\n got %s\nwant %s", got, want)
	}
	d.mark("2001:db8::1", false)
	if got, want := str(d.order(in)), "2001:db8::1 192.0.2.1 2001:db8::2 192.0.2.2"; got != want {
		t.Errorf("成功后应当恢复原位:\n got %s\nwant %s", got, want)
	}
}

// fakeServer 是只会同步和续期的假服务器。
type fakeServer struct {
	*httptest.Server
	syncs, refreshes atomic.Int32
	onSync           func(n int32, w http.ResponseWriter) // 返回前可以写错误
	refreshDelay     time.Duration
}

func newFake(t *testing.T) *fakeServer {
	f := &fakeServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/identity/connect/token", func(w http.ResponseWriter, r *http.Request) {
		f.refreshes.Add(1)
		time.Sleep(f.refreshDelay)
		json.NewEncoder(w).Encode(map[string]any{"access_token": "new", "refresh_token": "r2", "expires_in": 3600})
	})
	mux.HandleFunc("/api/sync", func(w http.ResponseWriter, r *http.Request) {
		n := f.syncs.Add(1)
		if f.onSync != nil {
			f.onSync(n, w)
			return
		}
		w.Write([]byte(`{}`))
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func unlockedVault(f *fakeServer) *Vault {
	v := Open(Config{ServerURL: f.URL, Email: "a@example.com"})
	direct(v.client)
	v.unlocked, v.online = true, true
	v.client.accessToken, v.client.refreshToken = "tok", "r1"
	v.client.expiresAt = time.Now().Add(time.Hour)
	return v
}

// hijackClose 不回应就断开连接，客户端看到的是网络错误。
func hijackClose(w http.ResponseWriter) {
	c, _, _ := w.(http.Hijacker).Hijack()
	c.Close()
}

// 连不上的同步在内部重试，成功了就一直在线。
func TestSyncRetriesUnavailable(t *testing.T) {
	shorten(t)
	f := newFake(t)
	f.onSync = func(n int32, w http.ResponseWriter) {
		if n < 3 {
			hijackClose(w)
			return
		}
		w.Write([]byte(`{}`))
	}
	v := unlockedVault(f)
	if err := v.Sync(context.Background()); err != nil {
		t.Fatalf("第三次应当成功: %v", err)
	}
	if n := f.syncs.Load(); n != 3 {
		t.Errorf("应当请求 3 次，实际 %d 次", n)
	}
	if !v.Status().Online {
		t.Error("重试成功后应当在线")
	}
}

// 重试用尽才转为离线，错误里带着试了几次。
func TestSyncOfflineAfterRetries(t *testing.T) {
	shorten(t)
	f := newFake(t)
	f.onSync = func(n int32, w http.ResponseWriter) { hijackClose(w) }
	v := unlockedVault(f)
	err := v.Sync(context.Background())
	var se *SyncError
	if !errors.As(err, &se) || se.Attempts != 3 {
		t.Fatalf("应当是试了 3 次的 SyncError，实际 %v", err)
	}
	if n := f.syncs.Load(); n != 3 {
		t.Errorf("应当请求 3 次，实际 %d 次", n)
	}
	st := v.Status()
	if st.Online || !st.OfflineRetry {
		t.Errorf("应当离线且值得再试: %+v", st)
	}
}

// 服务器明确拒绝的不重试，也不转为离线。
func TestSyncNoRetryOnRejection(t *testing.T) {
	shorten(t)
	f := newFake(t)
	f.onSync = func(n int32, w http.ResponseWriter) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"message":"no"}`))
	}
	v := unlockedVault(f)
	if err := v.Sync(context.Background()); err == nil {
		t.Fatal("应当失败")
	}
	if n := f.syncs.Load(); n != 1 {
		t.Errorf("4xx 不该重试，实际请求 %d 次", n)
	}
	if !v.Status().Online {
		t.Error("服务器明确拒绝时不该转为离线")
	}
}

// 重试次数可以关掉。
func TestSyncRetriesDisabled(t *testing.T) {
	shorten(t)
	f := newFake(t)
	f.onSync = func(n int32, w http.ResponseWriter) { hijackClose(w) }
	v := unlockedVault(f)
	v.SetTuning(func() Tuning { return Tuning{Retries: -1} })
	if err := v.Sync(context.Background()); err == nil {
		t.Fatal("应当失败")
	}
	if n := f.syncs.Load(); n != 1 {
		t.Errorf("关掉重试后只该请求 1 次，实际 %d 次", n)
	}
}

// 响应体收到一半超时：算连不上，原因里说明收到了多少。
func TestBodyTimeout(t *testing.T) {
	shorten(t)
	f := newFake(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	f.onSync = func(n int32, w http.ResponseWriter) {
		w.Write(make([]byte, 4096))
		w.(http.Flusher).Flush()
		<-release
	}
	v := unlockedVault(f)
	v.SetTuning(func() Tuning { return Tuning{Request: 200 * time.Millisecond, Retries: -1} })
	err := v.Sync(context.Background())
	var be *BodyError
	if !errors.As(err, &be) || be.Got != 4096 {
		t.Fatalf("应当是收到 4096 字节的 BodyError，实际 %v", err)
	}
	if Stage(err) != StageBody || !isUnavailable(err) {
		t.Errorf("阶段 %q，是否算连不上 %v", Stage(err), isUnavailable(err))
	}
	if v.Status().Online {
		t.Error("应当转为离线")
	}
}

// 续期慢的时候：并发的请求只发一次续期，等的人按自己的期限放弃，不被拖着。
func TestRefreshSingleFlightAndBounded(t *testing.T) {
	f := newFake(t)
	f.refreshDelay = 400 * time.Millisecond
	v := unlockedVault(f)
	v.client.expiresAt = time.Now().Add(10 * time.Second) // 快过期，要续期

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := v.client.Sync(context.Background()); err != nil {
				t.Errorf("同步失败: %v", err)
			}
		}()
	}
	// 另一个请求只肯等 100 毫秒。
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := v.client.Sync(ctx)
	if err == nil || !isUnavailable(err) {
		t.Errorf("等不到续期应当按连不上报错，实际 %v", err)
	}
	if took := time.Since(start); took > 300*time.Millisecond {
		t.Errorf("应当按自己的期限放弃，实际等了 %v", took)
	}
	wg.Wait()
	if n := f.refreshes.Load(); n != 1 {
		t.Errorf("应当只续期 1 次，实际 %d 次", n)
	}
}

// 续期的响应回来之前已经锁定：令牌不能留下。
func TestLogoutDuringRefresh(t *testing.T) {
	f := newFake(t)
	f.refreshDelay = 200 * time.Millisecond
	v := unlockedVault(f)
	v.client.expiresAt = time.Now()
	done := make(chan error, 1)
	go func() { _, err := v.client.Sync(context.Background()); done <- err }()
	time.Sleep(50 * time.Millisecond)
	v.client.Logout()
	if err := <-done; !errors.Is(err, ErrNotLoggedIn) {
		t.Errorf("应当是未登录，实际 %v", err)
	}
	v.client.mu.Lock()
	defer v.client.mu.Unlock()
	if v.client.accessToken != "" {
		t.Error("锁定后不该留下令牌")
	}
}
