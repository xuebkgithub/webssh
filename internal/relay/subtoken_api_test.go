package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 子令牌的 HTTP 接口、权限和用户状态。

func subDo(t *testing.T, method, url string, h http.Header, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	for k, v := range h {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

// issueSub 用 token 签发一个子令牌，返回编号和令牌。
func issueSub(t *testing.T, url, token, node string, connect []string) (id, sub string) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"node": node, "connect": connect, "ttlSeconds": 86400, "label": "测试"})
	code, m := subDo(t, "POST", url+"/v1/subtokens", hdr(token, "1", ""), string(b))
	if code != 201 {
		t.Fatalf("签发 = %d %v", code, m)
	}
	return m["id"].(string), m["token"].(string)
}

func TestSubtokenIssueByUser(t *testing.T) {
	s, url := start(t, Config{})
	ut := addUser(t, s, "alice@example.com")
	b := `{"node":"n-client01","connect":["g-gate0001"],"ttlSeconds":86400}`
	code, m := subDo(t, "POST", url+"/v1/subtokens", hdr(ut, "1", ""), b)
	if code != 201 || m["id"] == "" || m["token"] == "" || m["expires"] == "" {
		t.Fatalf("签发 = %d %v", code, m)
	}
	sub := m["token"].(string)
	c := online(t, url, sub, "n-client01")
	defer func() { _ = c.CloseNow() }()
	if ids := nodeIDs(t, url, ut); len(ids) != 1 || ids[0] != "n-client01" {
		t.Fatalf("Alice 的节点 = %v", ids)
	}
	// 共享令牌也能签发，属于共享这一组。
	if code, _ := subDo(t, "POST", url+"/v1/subtokens", hdr(tok, "1", ""), b); code != 201 {
		t.Fatalf("共享令牌签发 = %d", code)
	}
	// 参数不对。
	for _, bad := range []string{`{`, `{"node":"x","ttlSeconds":60}`, `{"node":"n-client01","ttlSeconds":0}`,
		`{"node":"n-client01","ttlSeconds":99999999}`,
		`{"node":"n-client01","ttlSeconds":60,"connect":["a-1111","a-2222","a-3333","a-4444","a-5555","a-6666","a-7777","a-8888","a-9999"]}`} {
		if code, m := subDo(t, "POST", url+"/v1/subtokens", hdr(ut, "1", ""), bad); code != 400 {
			t.Errorf("%s → %d %v，期望 400", bad, code, m)
		}
	}
}

func TestSubtokenCannotIssue(t *testing.T) {
	s, url := start(t, Config{})
	ut := addUser(t, s, "alice@example.com")
	_, sub := issueSub(t, url, ut, "n-client01", nil)
	code, m := subDo(t, "POST", url+"/v1/subtokens", hdr(sub, "1", ""), `{"node":"n-client01","ttlSeconds":60}`)
	if code != 403 || m["code"] != "SUBTOKEN_FORBIDDEN" {
		t.Fatalf("%d %v", code, m)
	}
	code, m = subDo(t, "DELETE", url+"/v1/subtokens/st-000000000000", hdr(sub, "1", ""), "")
	if code != 403 || m["code"] != "SUBTOKEN_FORBIDDEN" {
		t.Fatalf("删除 %d %v", code, m)
	}
}

func TestSubtokenDeleteOthers(t *testing.T) {
	s, url := start(t, Config{})
	at := addUser(t, s, "alice@example.com")
	bt := addUser(t, s, "bob@example.com")
	id, sub := issueSub(t, url, bt, "n-client01", nil)
	code, m := subDo(t, "DELETE", url+"/v1/subtokens/"+id, hdr(at, "1", ""), "")
	if code != 404 || m["code"] != "NOT_FOUND" {
		t.Fatalf("%d %v", code, m)
	}
	if code, _ := get(t, url+"/v1/nodes", hdr(sub, "1", "")); code != 200 {
		t.Fatalf("S 应仍然有效: %d", code)
	}
	if code, _ := subDo(t, "DELETE", url+"/v1/subtokens/st-ffffffffffff", hdr(at, "1", ""), ""); code != 404 {
		t.Fatalf("不存在的 = %d", code)
	}
	if code, _ := subDo(t, "DELETE", url+"/v1/subtokens/"+id, hdr(bt, "1", ""), ""); code != 204 && code != 200 {
		t.Fatalf("自己删 = %d", code)
	}
	if code, _ := get(t, url+"/v1/nodes", hdr(sub, "1", "")); code != 401 {
		t.Fatalf("删除后 = %d", code)
	}
}

func TestSubtokenDeleteKicks(t *testing.T) {
	s, url := start(t, Config{})
	ut := addUser(t, s, "alice@example.com")
	id, sub := issueSub(t, url, ut, "n-client01", nil)
	c := online(t, url, sub, "n-client01")
	other := online(t, url, ut, "n-other001")
	if code, _ := subDo(t, "DELETE", url+"/v1/subtokens/"+id, hdr(ut, "1", ""), ""); code/100 != 2 {
		t.Fatalf("删除 = %d", code)
	}
	if !closedWithin(c, 2*time.Second) {
		t.Fatal("子令牌的控制连接应在 2 秒内断开")
	}
	if !stillOpen(other, 300*time.Millisecond) {
		t.Fatal("同用户的另一节点不该断")
	}
}

func TestSubtokenWrongNode(t *testing.T) {
	s, url := start(t, Config{})
	ut := addUser(t, s, "alice@example.com")
	_, sub := issueSub(t, url, ut, "n-client01", nil)
	other := online(t, url, ut, "n-other001")
	code, m := get(t, url+"/v1/control", hdr(sub, "1", "n-other001"))
	if code != 403 || m["code"] != "SUBTOKEN_FORBIDDEN" {
		t.Fatalf("%d %v", code, m)
	}
	if code, m := get(t, url+"/v1/accept?conn=abc", hdr(sub, "1", "n-other001")); code != 403 || m["code"] != "SUBTOKEN_FORBIDDEN" {
		t.Fatalf("accept %d %v", code, m)
	}
	if !stillOpen(other, 300*time.Millisecond) {
		t.Fatal("已在线的 n-other001 被顶替了")
	}
}

func TestSubtokenConnectNotAllowed(t *testing.T) {
	s, url := start(t, Config{})
	ut := addUser(t, s, "alice@example.com")
	_, sub := issueSub(t, url, ut, "n-client01", []string{"g-gate0001"})
	target := online(t, url, ut, "n-aaaa1111")
	code, m := get(t, url+"/v1/connect?node=n-aaaa1111", hdr(sub, "1", ""))
	if code != 403 || m["code"] != "SUBTOKEN_FORBIDDEN" {
		t.Fatalf("%d %v", code, m)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, data, err := target.Read(ctx); err == nil {
		t.Fatalf("目标节点不该收到消息: %s", data)
	}
}

func TestSubtokenNoVault(t *testing.T) {
	for _, mode := range []string{"pipe", "http"} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		defer up.Close()
		cfgUp := "tcp://" + strings.TrimPrefix(up.URL, "http://")
		if mode == "http" {
			cfgUp = up.URL
		}
		s, url := start(t, Config{VaultUpstream: cfgUp})
		if s.VaultMode() == "" {
			t.Fatalf("%s: 保险库中转没开", mode)
		}
		ut := addUser(t, s, "alice@example.com")
		_, sub := issueSub(t, url, ut, "n-client01", nil)
		var code int
		var m map[string]any
		if s.VaultMode() == VaultPipe {
			code, m = get(t, url+pathVaultPipe, hdr(sub, "1", ""))
		} else {
			h := http.Header{}
			h.Set(HeaderToken, sub)
			h.Set(HeaderProto, "1")
			code, m = subDo(t, "GET", url+pathVaultHTTP+"/api/config", h, "")
		}
		if code != 403 || m["code"] != "SUBTOKEN_FORBIDDEN" {
			t.Errorf("%s: %d %v", s.VaultMode(), code, m)
		}
	}
}

func TestSubtokenUserDisabled(t *testing.T) {
	s, url := start(t, Config{})
	ut := addUser(t, s, "alice@example.com")
	_, sub := issueSub(t, url, ut, "n-client01", nil)
	c := online(t, url, sub, "n-client01")
	if err := s.DisableUser("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if !closedWithin(c, 2*time.Second) {
		t.Fatal("停用后子令牌的连接应断开")
	}
	code, m := get(t, url+"/v1/nodes", hdr(sub, "1", ""))
	if code != 403 || m["code"] != "USER_DISABLED" {
		t.Fatalf("%d %v", code, m)
	}
	if err := s.EnableUser("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, url+"/v1/nodes", hdr(sub, "1", "")); code != 200 {
		t.Fatalf("启用后 = %d", code)
	}
	// 自报邮箱和所属用户不一致的，同用户令牌的规则。
	if code, m := get(t, url+"/v1/nodes", userHdr(hdr(sub, "1", ""), "bob@example.com")); code != 403 || m["code"] != "USER_MISMATCH" {
		t.Fatalf("邮箱不一致 %d %v", code, m)
	}
	if code, _ := get(t, url+"/v1/nodes", userHdr(hdr(sub, "1", ""), "alice@example.com")); code != 200 {
		t.Fatalf("邮箱一致 = %d", code)
	}
}

func TestSubtokenUserReset(t *testing.T) {
	s, url := start(t, Config{})
	ut := addUser(t, s, "alice@example.com")
	_, sub := issueSub(t, url, ut, "n-client01", nil)
	if _, err := s.ResetUser("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, url+"/v1/nodes", hdr(sub, "1", "")); code != 200 {
		t.Fatalf("重置后 = %d", code)
	}
}

func TestSubtokenUserRemoved(t *testing.T) {
	s, url := start(t, Config{})
	ut := addUser(t, s, "alice@example.com")
	_, sub := issueSub(t, url, ut, "n-client01", nil)
	c := online(t, url, sub, "n-client01")
	if err := s.RemoveUser("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if !closedWithin(c, 2*time.Second) {
		t.Fatal("连接应断开")
	}
	if code, _ := get(t, url+"/v1/nodes", hdr(sub, "1", "")); code != 401 {
		t.Fatalf("删除用户后 = %d", code)
	}
	// 重建同一邮箱，旧子令牌仍然不行。
	addUser(t, s, "alice@example.com")
	if code, _ := get(t, url+"/v1/nodes", hdr(sub, "1", "")); code != 401 {
		t.Fatalf("重建后 = %d", code)
	}
}

func TestSubtokenSharedOff(t *testing.T) {
	subs, _ := LoadSubtokens("")
	_, url := start(t, Config{Subtokens: subs})
	_, sub := issueSub(t, url, tok, "n-client01", nil)
	if code, _ := get(t, url+"/v1/nodes", hdr(sub, "1", "")); code != 200 {
		t.Fatalf("共享令牌开着 = %d", code)
	}
	_, url2 := start(t, Config{Subtokens: subs, SharedTokenOff: true})
	code, m := get(t, url2+"/v1/nodes", hdr(sub, "1", ""))
	if code != 401 || m["code"] != "SHARED_TOKEN_DISABLED" {
		t.Fatalf("%d %v", code, m)
	}
}

// lockedBuf 让服务协程写日志、测试协程读日志不构成数据竞争。
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestSubtokenNotLogged(t *testing.T) {
	buf := &lockedBuf{}
	log := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := New(Config{Token: tok}, log)
	hs := httptest.NewServer(s.Handler())
	defer hs.Close()
	_, ut, _ := func() (User, string, error) { return s.AddUser("alice@example.com", "") }()
	id, sub := issueSub(t, hs.URL, ut, "n-client01", nil)
	c := online(t, hs.URL, sub, "n-client01")
	get(t, hs.URL+"/v1/nodes", hdr(sub+"x", "1", ""))
	subDo(t, "DELETE", hs.URL+"/v1/subtokens/"+id, hdr(ut, "1", ""), "")
	closedWithin(c, time.Second)
	out := buf.String()
	if strings.Contains(out, sub) || strings.Contains(out, sub+"x") {
		t.Fatalf("日志里有令牌原文:\n%s", out)
	}
	if !strings.Contains(out, id) || !strings.Contains(out, "alice@example.com") {
		t.Fatalf("签发/删除日志应含编号和范围:\n%s", out)
	}
}

func TestSubtokenExpiredCode(t *testing.T) {
	var shift atomic.Int64
	subs, _ := LoadSubtokens("")
	subs.now = func() time.Time { return time.Now().Add(time.Duration(shift.Load())) }
	s, url := start(t, Config{Subtokens: subs})
	ut := addUser(t, s, "alice@example.com")
	_, sub := issueSub(t, url, ut, "n-client01", nil)
	shift.Store(int64(48 * time.Hour))
	code, m := get(t, url+"/v1/nodes", hdr(sub, "1", ""))
	if code != 401 || m["code"] != "SUBTOKEN_EXPIRED" {
		t.Fatalf("%d %v", code, m)
	}
}
