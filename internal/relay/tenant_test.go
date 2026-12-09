package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// addUser 建一个用户，返回它的令牌。
func addUser(t *testing.T, s *Server, email string) string {
	t.Helper()
	_, token, err := s.AddUser(email, "")
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func userHdr(h http.Header, email string) http.Header {
	h.Set(HeaderUser, base64.RawURLEncoding.EncodeToString([]byte(email)))
	return h
}

// online 用给定的令牌和节点 ID 建一条控制连接，读掉 hello。
func online(t *testing.T, url, token, node string) *websocket.Conn {
	t.Helper()
	c := ws(t, url+"/v1/control", hdr(token, "1", node))
	if m := readJSON(t, c); m["t"] != "hello" {
		t.Fatalf("首条消息应是 hello: %v", m)
	}
	return c
}

func nodeIDs(t *testing.T, url, token string) []string {
	t.Helper()
	code, body := get(t, url+"/v1/nodes", hdr(token, "1", ""))
	if code != 200 {
		t.Fatalf("/v1/nodes = %d %v", code, body)
	}
	var ids []string
	for _, n := range body["nodes"].([]any) {
		ids = append(ids, n.(map[string]any)["id"].(string))
	}
	return ids
}

// pairAs 和 pair 一样，但发起端和节点各用给定的令牌。
func pairAs(t *testing.T, url, token, nodeID string, control *websocket.Conn) (initiator, exit *websocket.Conn) {
	t.Helper()
	ch := make(chan *websocket.Conn, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c, _, _ := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http")+"/v1/connect?node="+nodeID, &websocket.DialOptions{HTTPHeader: hdr(token, "1", "")})
		ch <- c
	}()
	var m map[string]any
	for m = readJSON(t, control); m["t"] != "incoming"; m = readJSON(t, control) {
	}
	exit = ws(t, url+"/v1/accept?conn="+m["conn"].(string), hdr(token, "1", nodeID))
	c := <-ch
	if c == nil {
		t.Fatal("发起端连接失败")
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	return c, exit
}

// closedWithin 报告连接是不是在 d 之内被对方断开。
func closedWithin(c *websocket.Conn, d time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	for {
		if _, _, err := c.Read(ctx); err != nil {
			return ctx.Err() == nil
		}
	}
}

// stillOpen 报告连接在 d 之内没有被断开。读超时会让连接作废，所以只能对之后不再用的连接问。
func stillOpen(c *websocket.Conn, d time.Duration) bool { return !closedWithin(c, d) }

// 『用户令牌认证』『停用的用户』
func TestUserTokenAuth(t *testing.T) {
	s, url := start(t, Config{})
	alice := addUser(t, s, "alice@example.com")

	if code, body := get(t, url+"/v1/nodes", hdr(alice, "1", "")); code != 200 {
		t.Fatalf("用户令牌: %d %v", code, body)
	}
	if code, body := get(t, url+"/v1/nodes", hdr("wru_not-a-real-token", "1", "")); code != 401 || body["code"] != "UNAUTHORIZED" {
		t.Fatalf("不认识的令牌: %d %v", code, body)
	}
	// 自报邮箱不能代替令牌。
	if code, body := get(t, url+"/v1/nodes", userHdr(hdr("wrong", "1", ""), "alice@example.com")); code != 401 || body["code"] != "UNAUTHORIZED" {
		t.Fatalf("自报邮箱加错误的令牌: %d %v", code, body)
	}

	if err := s.DisableUser("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	code, body := get(t, url+"/v1/nodes", hdr(alice, "1", ""))
	if code != 403 || body["code"] != "USER_DISABLED" {
		t.Fatalf("停用后: %d %v", code, body)
	}
	// 停用的用户连 WebSocket 也建不起来。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http")+"/v1/control", &websocket.DialOptions{HTTPHeader: hdr(alice, "1", "n-aaaa1111")}); err == nil {
		_ = c.CloseNow()
		t.Fatal("停用的用户建起了控制连接")
	} else if resp == nil || resp.StatusCode != 403 || resp.Header.Get(HeaderError) != "USER_DISABLED" {
		t.Fatalf("停用的用户建控制连接: %v", resp)
	}
	if err := s.EnableUser("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, url+"/v1/nodes", hdr(alice, "1", "")); code != 200 {
		t.Fatalf("重新启用后: %d", code)
	}
}

// 保险库反向代理那组路径用同一套判定。
func TestUserTokenOnVaultHTTP(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("alive")) }))
	defer up.Close()
	s, url := start(t, Config{VaultUpstream: up.URL})
	alice := addUser(t, s, "alice@example.com")

	resp, body := vaultReq(t, http.MethodGet, url+"/v1/vault/http/alive", vaultHdr(alice))
	if resp.StatusCode != 200 || body != "alive" {
		t.Fatalf("用户令牌走反向代理: %d %q", resp.StatusCode, body)
	}
	if resp, _ := vaultReq(t, http.MethodGet, url+"/v1/vault/http/alive", vaultHdr("wru_nope")); resp.StatusCode != 401 || resp.Header.Get(HeaderError) != "UNAUTHORIZED" {
		t.Fatalf("不认识的令牌: %d", resp.StatusCode)
	}
	h := userHdr(vaultHdr(alice), "bob@example.com")
	if resp, _ := vaultReq(t, http.MethodGet, url+"/v1/vault/http/alive", h); resp.StatusCode != 403 || resp.Header.Get(HeaderError) != "USER_MISMATCH" {
		t.Fatalf("邮箱不一致: %d %s", resp.StatusCode, resp.Header.Get(HeaderError))
	}
	_ = s.DisableUser("alice@example.com")
	if resp, _ := vaultReq(t, http.MethodGet, url+"/v1/vault/http/alive", vaultHdr(alice)); resp.StatusCode != 403 || resp.Header.Get(HeaderError) != "USER_DISABLED" {
		t.Fatalf("停用后: %d", resp.StatusCode)
	}
}

// 『邮箱请求头核对』
func TestUserHeaderCheck(t *testing.T) {
	s, url := start(t, Config{})
	alice := addUser(t, s, "alice@example.com")

	if code, body := get(t, url+"/v1/nodes", userHdr(hdr(alice, "1", ""), " Alice@Example.com ")); code != 200 {
		t.Fatalf("邮箱一致（大小写和空白不同）: %d %v", code, body)
	}
	if code, body := get(t, url+"/v1/nodes", userHdr(hdr(alice, "1", ""), "bob@example.com")); code != 403 || body["code"] != "USER_MISMATCH" {
		t.Fatalf("邮箱不一致: %d %v", code, body)
	}
	bad := hdr(alice, "1", "")
	bad.Set(HeaderUser, "%%%不是 base64")
	if code, body := get(t, url+"/v1/nodes", bad); code != 403 || body["code"] != "USER_MISMATCH" {
		t.Fatalf("解不出的请求头: %d %v", code, body)
	}
	if code, _ := get(t, url+"/v1/nodes", hdr(alice, "1", "")); code != 200 {
		t.Fatalf("不带请求头: %d", code)
	}
	// 共享令牌不核对。
	if code, _ := get(t, url+"/v1/nodes", userHdr(hdr(tok, "1", ""), "whoever@example.com")); code != 200 {
		t.Fatalf("共享令牌带任意邮箱: %d", code)
	}
	bad = hdr(tok, "1", "")
	bad.Set(HeaderUser, "%%%")
	if code, _ := get(t, url+"/v1/nodes", bad); code != 200 {
		t.Fatalf("共享令牌带解不出的请求头: %d", code)
	}
}

// 『共享令牌的过渡开关』
func TestSharedTokenSwitch(t *testing.T) {
	// 默认开：没有用户时和以前一样。
	_, url := start(t, Config{})
	online(t, url, tok, "n-cccc3333")
	if ids := nodeIDs(t, url, tok); len(ids) != 1 || ids[0] != "n-cccc3333" {
		t.Fatalf("默认情况下共享令牌看到的节点: %v", ids)
	}

	// 关掉：共享令牌被拒，用户令牌照常。
	s, url := start(t, Config{SharedTokenOff: true})
	alice := addUser(t, s, "alice@example.com")
	if code, body := get(t, url+"/v1/nodes", hdr(tok, "1", "")); code != 401 || body["code"] != "SHARED_TOKEN_DISABLED" {
		t.Fatalf("关掉后的共享令牌: %d %v", code, body)
	}
	if code, _ := get(t, url+"/v1/nodes", hdr(alice, "1", "")); code != 200 {
		t.Fatalf("关掉共享令牌后的用户令牌: %d", code)
	}
	// 关掉后，错的令牌仍然是 UNAUTHORIZED，不透露别的。
	if code, body := get(t, url+"/v1/nodes", hdr("wrong", "1", "")); code != 401 || body["code"] != "UNAUTHORIZED" {
		t.Fatalf("关掉后的错误令牌: %d %v", code, body)
	}
}

// 『节点列表按用户隔离』
func TestNodesIsolated(t *testing.T) {
	s, url := start(t, Config{})
	alice, bob := addUser(t, s, "alice@example.com"), addUser(t, s, "bob@example.com")
	online(t, url, alice, "n-aaaa1111")
	online(t, url, bob, "n-bbbb2222")
	online(t, url, tok, "n-cccc3333")

	for token, want := range map[string]string{alice: "n-aaaa1111", bob: "n-bbbb2222", tok: "n-cccc3333"} {
		if ids := nodeIDs(t, url, token); len(ids) != 1 || ids[0] != want {
			t.Errorf("期望只看到 %s，实际 %v", want, ids)
		}
	}
}

// 『同 ID 节点只在同一个用户内顶替』
func TestNodeReplaceScoped(t *testing.T) {
	s, url := start(t, Config{})
	alice, bob := addUser(t, s, "alice@example.com"), addUser(t, s, "bob@example.com")
	a := online(t, url, alice, "n-same0001")
	b := online(t, url, bob, "n-same0001")
	c := online(t, url, tok, "n-same0001")
	for _, token := range []string{alice, bob, tok} {
		if ids := nodeIDs(t, url, token); len(ids) != 1 || ids[0] != "n-same0001" {
			t.Fatalf("各自应看到自己的 n-same0001: %v", ids)
		}
	}
	// 同一个用户再上线一次：只顶掉自己的。
	a2 := online(t, url, alice, "n-same0001")
	if !closedWithin(a, 2*time.Second) {
		t.Fatal("同一个用户的旧控制连接应被顶掉")
	}
	if ids := nodeIDs(t, url, alice); len(ids) != 1 {
		t.Fatalf("顶替后 Alice 的节点: %v", ids)
	}
	var wg sync.WaitGroup
	for name, conn := range map[string]*websocket.Conn{"Bob": b, "共享令牌": c, "Alice 的新连接": a2} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !stillOpen(conn, 500*time.Millisecond) {
				t.Errorf("%s 的控制连接不该断", name)
			}
		}()
	}
	wg.Wait()
}

// 『只能连接自己的节点』
func TestConnectScoped(t *testing.T) {
	s, url := start(t, Config{})
	alice, bob := addUser(t, s, "alice@example.com"), addUser(t, s, "bob@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	bc := online(t, url, bob, "n-bbbb2222")
	sc := online(t, url, tok, "n-cccc3333")

	// 连别人的节点：和不在线一样，对方收不到通知。
	for _, c := range []struct{ token, node string }{{alice, "n-bbbb2222"}, {alice, "n-cccc3333"}, {tok, "n-aaaa1111"}, {bob, "n-aaaa1111"}} {
		if code, body := get(t, url+"/v1/connect?node="+c.node, hdr(c.token, "1", "")); code != 404 || body["code"] != "NODE_OFFLINE" {
			t.Fatalf("跨用户连接 %s: %d %v", c.node, code, body)
		}
	}

	// 连自己的节点：配对并转发。
	a, b := pairAs(t, url, alice, "n-aaaa1111", ac)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Write(ctx, websocket.MessageBinary, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	if _, data, err := b.Read(ctx); err != nil || string(data) != "ping" {
		t.Fatalf("转发: %q %v", data, err)
	}

	// 上面的跨用户请求没有让 Bob 和共享令牌的节点收到 incoming。
	var wg sync.WaitGroup
	for name, conn := range map[string]*websocket.Conn{"Bob": bc, "共享令牌": sc} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rctx, rc := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer rc()
			if _, data, err := conn.Read(rctx); err == nil {
				t.Errorf("%s 的节点收到了不该有的消息: %s", name, data)
			}
		}()
	}
	wg.Wait()
}

// 别的用户用相同的节点 ID 冒领配对。
func TestAcceptScoped(t *testing.T) {
	s, url := start(t, Config{})
	alice, bob := addUser(t, s, "alice@example.com"), addUser(t, s, "bob@example.com")
	ac := online(t, url, alice, "n-same0001")
	online(t, url, bob, "n-same0001")

	done := make(chan *websocket.Conn, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c, _, _ := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http")+"/v1/connect?node=n-same0001", &websocket.DialOptions{HTTPHeader: hdr(alice, "1", "")})
		done <- c
	}()
	var m map[string]any
	for m = readJSON(t, ac); m["t"] != "incoming"; m = readJSON(t, ac) {
	}
	conn := m["conn"].(string)
	if code, body := get(t, url+"/v1/accept?conn="+conn, hdr(bob, "1", "n-same0001")); code != 404 || body["code"] != "CONN_GONE" {
		t.Fatalf("Bob 冒领 Alice 的配对: %d %v", code, body)
	}
	if code, body := get(t, url+"/v1/accept?conn="+conn, hdr(tok, "1", "n-same0001")); code != 404 || body["code"] != "CONN_GONE" {
		t.Fatalf("共享令牌冒领 Alice 的配对: %d %v", code, body)
	}
	if c := <-done; c != nil {
		_ = c.CloseNow()
	}
}

// 『停用、删除和重置时断开连接』
func TestKickOnDisable(t *testing.T) {
	s, url := start(t, Config{})
	alice, bob := addUser(t, s, "alice@example.com"), addUser(t, s, "bob@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	bc := online(t, url, bob, "n-bbbb2222")
	sc := online(t, url, tok, "n-cccc3333")

	if err := s.DisableUser("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if !closedWithin(ac, 2*time.Second) {
		t.Fatal("停用后控制连接应在 2 秒内断开")
	}
	// 带原令牌重连被拒。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http")+"/v1/control", &websocket.DialOptions{HTTPHeader: hdr(alice, "1", "n-aaaa1111")})
	if err == nil {
		_ = c.CloseNow()
		t.Fatal("停用后重连成功了")
	}
	if resp == nil || resp.StatusCode != 403 || resp.Header.Get(HeaderError) != "USER_DISABLED" {
		t.Fatalf("停用后重连: %v", resp)
	}
	// 要在下面的 stillOpen 之前看：它的读超时会让客户端这边的连接作废。
	for deadline := time.Now().Add(3 * time.Second); len(s.Stats().Nodes) != 2; {
		if time.Now().After(deadline) {
			t.Fatalf("停用 Alice 后在线节点应剩 2 个: %+v", s.Stats().Nodes)
		}
		time.Sleep(10 * time.Millisecond)
	}
	var wg sync.WaitGroup
	for name, conn := range map[string]*websocket.Conn{"Bob": bc, "共享令牌": sc} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !stillOpen(conn, 500*time.Millisecond) {
				t.Errorf("%s 的控制连接不该断", name)
			}
		}()
	}
	wg.Wait()
}

func TestKickOnReset(t *testing.T) {
	s, url := start(t, Config{})
	alice := addUser(t, s, "alice@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	a, b := pairAs(t, url, alice, "n-aaaa1111", ac)

	fresh, err := s.ResetUser("alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for name, conn := range map[string]*websocket.Conn{"发起端": a, "节点的数据连接": b, "控制连接": ac} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !closedWithin(conn, 2*time.Second) {
				t.Errorf("重置令牌后%s应在 2 秒内断开", name)
			}
		}()
	}
	wg.Wait()
	if code, body := get(t, url+"/v1/nodes", hdr(alice, "1", "")); code != 401 || body["code"] != "UNAUTHORIZED" {
		t.Fatalf("旧令牌: %d %v", code, body)
	}
	if code, _ := get(t, url+"/v1/nodes", hdr(fresh, "1", "")); code != 200 {
		t.Fatalf("新令牌: %d", code)
	}
	for i := 0; s.active.Load() != 0; i++ {
		if i > 100 {
			t.Fatal("配对的名额没有释放")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestKickOnRemove(t *testing.T) {
	s, url := start(t, Config{})
	alice, bob := addUser(t, s, "alice@example.com"), addUser(t, s, "bob@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	bc := online(t, url, bob, "n-bbbb2222")
	if err := s.RemoveUser("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if !closedWithin(ac, 2*time.Second) {
		t.Fatal("删除后控制连接应断开")
	}
	if !stillOpen(bc, 500*time.Millisecond) {
		t.Fatal("Bob 的控制连接不该断")
	}
	if code, body := get(t, url+"/v1/nodes", hdr(alice, "1", "")); code != 401 || body["code"] != "UNAUTHORIZED" {
		t.Fatalf("删除后的令牌: %d %v", code, body)
	}
}

// 正在等节点拨入的发起端也要被断开。
func TestKickWaitingInitiator(t *testing.T) {
	s, url := start(t, Config{})
	alice := addUser(t, s, "alice@example.com")
	online(t, url, alice, "n-aaaa1111") // 这个节点不去拨 accept
	a := ws(t, url+"/v1/connect?node=n-aaaa1111", hdr(alice, "1", ""))
	if err := s.DisableUser("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if !closedWithin(a, 2*time.Second) {
		t.Fatal("等待配对的发起端应在 2 秒内断开")
	}
}

// 盲管道方式的保险库中转也要断开。
func TestKickVaultPipe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	s, url := start(t, Config{VaultUpstream: "tcp://" + ln.Addr().String()})
	alice := addUser(t, s, "alice@example.com")
	mine := ws(t, url+"/v1/vault/pipe", hdr(alice, "1", ""))
	shared := ws(t, url+"/v1/vault/pipe", hdr(tok, "1", ""))
	if err := s.DisableUser("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if !closedWithin(mine, 2*time.Second) {
		t.Fatal("停用后盲管道应在 2 秒内断开")
	}
	if !stillOpen(shared, 500*time.Millisecond) {
		t.Fatal("共享令牌的盲管道不该断")
	}
	deadline := time.Now().Add(3 * time.Second)
	for s.Stats().VaultConnections != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("盲管道的名额没有还回来: %d", s.Stats().VaultConnections)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 连接结束后登记表里不留东西。
func TestConnRegistryCleanup(t *testing.T) {
	s, url := start(t, Config{})
	alice := addUser(t, s, "alice@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	a, _ := pairAs(t, url, alice, "n-aaaa1111", ac)
	_ = a.CloseNow()
	_ = ac.CloseNow()
	deadline := time.Now().Add(3 * time.Second)
	for {
		s.mu.Lock()
		n := len(s.conns)
		s.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("连接都结束了，登记表里还有 %d 个范围", n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// 『状态里的用户信息』和用户列表里的在线节点数。
func TestStatsUsers(t *testing.T) {
	s, url := start(t, Config{})
	alice := addUser(t, s, "alice@example.com")
	addUser(t, s, "bob@example.com")
	online(t, url, alice, "n-aaaa1111")
	online(t, url, tok, "n-cccc3333")

	st := s.Stats()
	if st.Users != 2 || !st.SharedToken || len(st.Nodes) != 2 {
		t.Fatalf("Stats = %+v", st)
	}
	got := map[string]string{}
	for _, n := range st.Nodes {
		got[n.ID] = n.User
	}
	if got["n-aaaa1111"] != "alice@example.com" || got["n-cccc3333"] != "" {
		t.Fatalf("节点的用户: %v", got)
	}
	l := s.ListUsers()
	if len(l) != 2 || l[0].Email != "alice@example.com" || l[0].Nodes != 1 || l[1].Email != "bob@example.com" || l[1].Nodes != 0 {
		t.Fatalf("ListUsers = %+v", l)
	}

	off, _ := start(t, Config{SharedTokenOff: true})
	if off.Stats().SharedToken {
		t.Fatal("关掉共享令牌后 SharedToken 应为假")
	}
}

// 用户表的每次变更记一条日志，日志里没有令牌。
func TestUserChangesLogged(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	log := slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := New(Config{Token: tok}, log)
	hs := httptest.NewServer(s.Handler())
	defer hs.Close()

	_, t1, err := s.AddUser("alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	online(t, hs.URL, t1, "n-aaaa1111")
	get(t, hs.URL+"/v1/nodes", hdr(t1, "1", ""))
	get(t, hs.URL+"/v1/nodes", userHdr(hdr(t1, "1", ""), "bob@example.com"))
	t2, err := s.ResetUser("alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	get(t, hs.URL+"/v1/nodes", hdr(t1, "1", "")) // 旧令牌，会记一条"令牌错误"
	_ = s.DisableUser("alice@example.com")
	get(t, hs.URL+"/v1/nodes", hdr(t2, "1", ""))
	_ = s.EnableUser("alice@example.com")
	_ = s.RemoveUser("alice@example.com")

	mu.Lock()
	out := buf.String()
	mu.Unlock()
	for _, secret := range []string{t1, t2, strings.TrimPrefix(t1, TokenPrefix), strings.TrimPrefix(t2, TokenPrefix)} {
		if strings.Contains(out, secret) {
			t.Fatalf("日志里有令牌:\n%s", out)
		}
	}
	for _, action := range []string{"add", "reset", "disable", "enable", "remove"} {
		if !strings.Contains(out, "action="+action) {
			t.Errorf("日志里没有 %s 的记录:\n%s", action, out)
		}
	}
	if n := strings.Count(out, "user=alice@example.com"); n < 6 {
		t.Errorf("带邮箱的日志只有 %d 条（5 次变更加节点上线）:\n%s", n, out)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// 控制连接上的 reject 也只对自己这个用户的配对有效。
func TestRejectScoped(t *testing.T) {
	s, url := start(t, Config{})
	alice, bob := addUser(t, s, "alice@example.com"), addUser(t, s, "bob@example.com")
	ac := online(t, url, alice, "n-same0001")
	bc := online(t, url, bob, "n-same0001")

	a := ws(t, url+"/v1/connect?node=n-same0001", hdr(alice, "1", ""))
	var m map[string]any
	for m = readJSON(t, ac); m["t"] != "incoming"; m = readJSON(t, ac) {
	}
	conn := m["conn"].(string)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Bob 的同名节点替 Alice 的配对说"拒绝"：不该有效。
	if err := bc.Write(ctx, websocket.MessageText, []byte(`{"t":"reject","conn":"`+conn+`"}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	// Alice 真正的节点这时仍然能拨入并完成配对。
	b := ws(t, url+"/v1/accept?conn="+conn, hdr(alice, "1", "n-same0001"))
	if err := a.Write(ctx, websocket.MessageBinary, []byte("ping")); err != nil {
		t.Fatalf("Bob 的 reject 把 Alice 的配对取消了: %v", err)
	}
	if _, data, err := b.Read(ctx); err != nil || string(data) != "ping" {
		t.Fatalf("Bob 的 reject 之后 Alice 的配对应照常完成: %q %v", data, err)
	}
}

// 别人冒领失败之后，配对还在，真正的节点照常能接。
func TestAcceptAfterFailedClaim(t *testing.T) {
	s, url := start(t, Config{})
	alice, bob := addUser(t, s, "alice@example.com"), addUser(t, s, "bob@example.com")
	ac := online(t, url, alice, "n-same0001")
	a := ws(t, url+"/v1/connect?node=n-same0001", hdr(alice, "1", ""))
	var m map[string]any
	for m = readJSON(t, ac); m["t"] != "incoming"; m = readJSON(t, ac) {
	}
	conn := m["conn"].(string)
	if code, _ := get(t, url+"/v1/accept?conn="+conn, hdr(bob, "1", "n-same0001")); code != 404 {
		t.Fatalf("冒领: %d", code)
	}
	if code, _ := get(t, url+"/v1/accept?conn="+conn, hdr(alice, "1", "n-other001")); code != 404 {
		t.Fatalf("同一个用户的另一个节点冒领: %d", code)
	}
	b := ws(t, url+"/v1/accept?conn="+conn, hdr(alice, "1", "n-same0001"))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.Write(ctx, websocket.MessageBinary, []byte("pong")); err != nil {
		t.Fatal(err)
	}
	if _, data, err := a.Read(ctx); err != nil || string(data) != "pong" {
		t.Fatalf("冒领失败之后真正的节点应能完成配对: %q %v", data, err)
	}
}

// 认证之后、登记之前用户状态变了的请求不被登记。这是"停用即断开"没有漏网的关键：
// kick 必须先让 epoch 前进，track 必须拿认证时的 epoch 来比。
func TestTrackRejectsStalePrincipal(t *testing.T) {
	s, _ := start(t, Config{})
	addUser(t, s, "alice@example.com")
	before := principal{scope: "alice@example.com", epoch: s.epochOf("alice@example.com")}
	other := principal{scope: "bob@example.com", epoch: s.epochOf("bob@example.com")}
	shared := principal{}

	cancelled := 0
	untrack, ok := s.track(before, func() { cancelled++ })
	if !ok {
		t.Fatal("状态没变时应能登记")
	}
	if n := s.kick("alice@example.com"); n != 1 || cancelled != 1 {
		t.Fatalf("kick 应取消已登记的那一条: n=%d cancelled=%d", n, cancelled)
	}
	untrack()
	if _, ok := s.track(before, func() {}); ok {
		t.Fatal("kick 之前通过认证的请求，kick 之后不该再登记得上")
	}
	// 之后重新认证的请求可以。
	if un, ok := s.track(principal{scope: "alice@example.com", epoch: s.epochOf("alice@example.com")}, func() {}); !ok {
		t.Fatal("kick 之后重新认证的请求应能登记")
	} else {
		un()
	}
	// 别的用户和共享令牌不受影响。
	for _, p := range []principal{other, shared} {
		un, ok := s.track(p, func() {})
		if !ok {
			t.Fatalf("%q 不该受 Alice 被踢的影响", p.scope)
		}
		un()
	}
	s.mu.Lock()
	left := len(s.conns)
	s.mu.Unlock()
	if left != 0 {
		t.Fatalf("注销之后登记表里还有 %d 个范围", left)
	}
}

// 整条请求路径上的同一件事：用户在请求通过认证之后被停用，连接建不起来。
func TestStaleRequestRefused(t *testing.T) {
	s, _ := start(t, Config{})
	alice := addUser(t, s, "alice@example.com")
	// 在认证和处理函数之间插一步：停用用户。
	h := s.guard(func(w http.ResponseWriter, r *http.Request) {
		if err := s.DisableUser("alice@example.com"); err != nil {
			t.Error(err)
		}
		// 认证的结论（principal）沿用，只是处理得晚了。
		s.handleControl(w, r)
	})
	hs := httptest.NewServer(h)
	defer hs.Close()
	code, body := get(t, hs.URL+"/v1/control", hdr(alice, "1", "n-aaaa1111"))
	if code != 401 || body["code"] != "UNAUTHORIZED" {
		t.Fatalf("认证后被停用的请求: %d %v", code, body)
	}
	if st := s.Stats(); len(st.Nodes) != 0 {
		t.Fatalf("被停用的用户登记上了节点: %+v", st.Nodes)
	}
}

// 反向代理方式的保险库中转：停用时在途的请求也被取消。
func TestKickVaultHTTP(t *testing.T) {
	release := make(chan struct{})
	reached := make(chan struct{}, 4)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	defer close(release)
	s, url := start(t, Config{VaultUpstream: up.URL})
	alice := addUser(t, s, "alice@example.com")

	done := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, url+"/v1/vault/http/api/sync", nil)
		req.Header = vaultHdr(alice)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- -1
			return
		}
		_ = resp.Body.Close()
		done <- resp.StatusCode
	}()
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("请求没有到上游")
	}
	if err := s.DisableUser("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code == 200 {
			t.Fatalf("停用后在途的请求不该成功: %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("停用后在途的保险库请求应在 2 秒内结束")
	}
	deadline := time.Now().Add(3 * time.Second)
	for s.Stats().VaultConnections != 0 {
		if time.Now().After(deadline) {
			t.Fatal("名额没有还回来")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 认证失败的日志不把请求的路径原样写进去（反向代理那组路径是前缀匹配，路径由对方定）。
func TestAuthFailureLogBounded(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	log := slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil))
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	s := New(Config{Token: tok, VaultUpstream: up.URL}, log)
	hs := httptest.NewServer(s.Handler())
	defer hs.Close()
	long := strings.Repeat("a", 5000)
	resp, _ := vaultReq(t, http.MethodGet, hs.URL+"/v1/vault/http/api/ciphers/"+long, vaultHdr("wrong"))
	if resp.StatusCode != 401 {
		t.Fatalf("code=%d", resp.StatusCode)
	}
	mu.Lock()
	out := buf.String()
	mu.Unlock()
	if !strings.Contains(out, "令牌错误") || strings.Contains(out, long[:300]) {
		t.Fatalf("认证失败的日志带上了对方给的路径（长度 %d）", len(out))
	}
}
