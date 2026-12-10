package relay

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// relayPortStart 起一个在中继端口上也挂了管理接口的 Relay，返回它、中继地址和管理端口地址。
func relayPortStart(t *testing.T, cfg Config) (*Server, string, string) {
	t.Helper()
	cfg.AdminOnRelayPort = true
	if cfg.Users == nil {
		dir := t.TempDir()
		cfg.Users, _ = LoadUsers(filepath.Join(dir, "users.json"))
		cfg.AuditPath = filepath.Join(dir, "admin-audit.log")
	}
	return adminStart(t, cfg)
}

// 『中继端口上的管理接口』的"打开后在中继端口上可用""两处共用审计""中继令牌不能用于管理"
// "管理令牌不能用于中继"。
func TestAdminOnRelayPort(t *testing.T) {
	s, relayURL, admin := relayPortStart(t, Config{})
	alice := addUser(t, s, "alice@example.com")

	if m := aget(t, relayURL+"/admin/v1/overview"); m["users"] == nil {
		t.Fatalf("中继端口上的概览: %v", m)
	}
	for name, token := range map[string]string{"用户令牌": alice, "共享令牌": tok} {
		if code, m, _ := adminCall(t, "GET", relayURL+"/admin/v1/overview", token); code != 401 || m["code"] != "UNAUTHORIZED" {
			t.Errorf("%s用于管理: %d %v", name, code, m)
		}
	}
	if code, _ := get(t, relayURL+"/v1/nodes", hdr(adminTok, "1", "")); code != 401 {
		t.Errorf("管理令牌用于中继: %d", code)
	}
	// 中继照常。
	if code, _ := get(t, relayURL+"/v1/nodes", hdr(alice, "1", "")); code != 200 {
		t.Errorf("用户令牌用于中继: %d", code)
	}

	// 经中继端口停用，经管理端口看审计：同一份记录。
	if code, _, raw := adminCall(t, "POST", relayURL+"/admin/v1/users/alice@example.com/disable", adminTok); code != 200 {
		t.Fatalf("经中继端口停用: %d %s", code, raw)
	}
	its := items(aget(t, admin+"/admin/v1/audit"))
	if len(its) == 0 || its[0]["action"] != "user.disable" || its[0]["target"] != "alice@example.com" {
		t.Fatalf("管理端口上看到的审计: %v", its)
	}
	if !s.ListUsers()[0].Disabled {
		t.Fatal("应已停用")
	}
}

// 『管理接口的认证』在中继端口上再跑一遍。
func TestAdminAuthOnRelayPort(t *testing.T) {
	s, relayURL, _ := relayPortStart(t, Config{})
	alice := addUser(t, s, "alice@example.com")
	base := relayURL + "/admin/v1"
	for name, token := range map[string]string{"不带令牌": "", "用户令牌": alice, "共享令牌": tok, "错的": "wrong"} {
		code, m, _ := adminCall(t, "GET", base+"/overview", token)
		if code != 401 || m["code"] != "UNAUTHORIZED" || m["message"] == nil {
			t.Errorf("%s: %d %v", name, code, m)
		}
	}
	if code, _, _ := adminCall(t, "GET", base+"/overview?token="+adminTok, ""); code != 401 {
		t.Errorf("URL 里的令牌: %d", code)
	}
	if code, _, _ := adminCall(t, "GET", base+"/overview", "", "Authorization", adminTok); code != 401 {
		t.Errorf("不带 Bearer 前缀: %d", code)
	}
	if code, _, _ := adminCall(t, "GET", base+"/no-such-thing", ""); code != 401 {
		t.Errorf("未认证访问不存在的路径: %d", code)
	}
	if code, m, _ := adminCall(t, "GET", base+"/no-such-thing", adminTok); code != 404 || m["code"] != "NOT_FOUND" {
		t.Errorf("认证后访问不存在的路径: %d %v", code, m)
	}
	if code, _, _ := adminCall(t, "POST", base+"/users/alice@example.com/disable", ""); code != 401 {
		t.Errorf("未认证的停用: %d", code)
	}
	if s.ListUsers()[0].Disabled {
		t.Error("未认证的停用生效了")
	}
}

// 修改后的『管理端口与管理令牌』的"默认不监听"：没有打开时中继端口上的 /admin/ 是 404。
func TestAdminNotOnRelayPortByDefault(t *testing.T) {
	_, relayURL, _ := adminStart(t, Config{})
	if code, _, raw := adminCall(t, "GET", relayURL+"/admin/v1/overview", adminTok); code != 404 || strings.Contains(raw, "\"code\"") {
		t.Fatalf("没打开时应是普通的 404: %d %s", code, raw)
	}
}

// 『中继端口上管理请求的来源地址』的 2 个 Scenario。
func TestAdminSourceByMount(t *testing.T) {
	s, relayURL, admin := relayPortStart(t, Config{TrustedProxy: true})
	addUser(t, s, "alice@example.com")
	const cf = "198.51.100.7"
	adminCall(t, "POST", relayURL+"/admin/v1/users/alice@example.com/disable", adminTok, "CF-Connecting-IP", cf)
	adminCall(t, "POST", admin+"/admin/v1/users/alice@example.com/enable", adminTok, "CF-Connecting-IP", cf)
	its := items(aget(t, admin+"/admin/v1/audit"))
	if len(its) != 2 {
		t.Fatalf("%v", its)
	}
	if its[1]["source"] != cf {
		t.Errorf("经中继端口（trusted_proxy）应取 CF-Connecting-IP: %v", its[1])
	}
	if its[0]["source"] != "127.0.0.1" {
		t.Errorf("经管理端口应取连接的对端地址: %v", its[0])
	}
	// 写不出合法地址时取连接的对端地址（不带端口）。
	adminCall(t, "POST", relayURL+"/admin/v1/users/alice@example.com/disable", adminTok, "CF-Connecting-IP", "<b>")
	if its := items(aget(t, admin+"/admin/v1/audit")); its[0]["source"] != "127.0.0.1" {
		t.Errorf("不合法的转发头: %v", its[0])
	}
}

// fakeAdminClock 让限流用一个由测试拨动的时钟，窗口不受机器快慢影响。
func fakeAdminClock(t *testing.T) func(time.Duration) {
	t.Helper()
	var mu sync.Mutex
	now := time.Now()
	old := adminNow
	adminNow = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	t.Cleanup(func() { adminNow = old })
	return func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
}

// 『中继端口上的认证失败限流』的"一个来源被限流""别的来源不受影响""过了时间恢复"。
func TestAdminRelayPortFailLimit(t *testing.T) {
	advance := fakeAdminClock(t)
	s, relayURL, admin := relayPortStart(t, Config{TrustedProxy: true})
	addUser(t, s, "alice@example.com")
	from := func(ip, token, method, path string) (int, map[string]any, string) {
		return adminCall(t, method, relayURL+path, token, "CF-Connecting-IP", ip)
	}
	const a, b = "198.51.100.1", "198.51.100.2"
	for i := 1; i <= 11; i++ {
		code, m, _ := from(a, "wrong-token", "GET", "/admin/v1/overview")
		want := 401
		if i == 11 {
			want = 429
		}
		if code != want {
			t.Fatalf("第 %d 个: %d %v", i, code, m)
		}
		if i == 11 && m["code"] != "RATE_LIMITED" {
			t.Fatalf("第 11 个: %v", m)
		}
	}
	// 第 12 个带正确的令牌：照样 429，不返回数据，也不执行操作、不记审计。
	if code, m, _ := from(a, adminTok, "GET", "/admin/v1/overview"); code != 429 || m["code"] != "RATE_LIMITED" || m["users"] != nil {
		t.Fatalf("被限流时正确的令牌: %d %v", code, m)
	}
	if code, _, _ := from(a, adminTok, "POST", "/admin/v1/users/alice@example.com/disable"); code != 429 {
		t.Fatalf("被限流时的操作: %d", code)
	}
	if s.ListUsers()[0].Disabled {
		t.Fatal("被限流的操作不该执行")
	}
	if m := aget(t, admin+"/admin/v1/audit"); m["total"] != 0.0 {
		t.Fatalf("被限流的请求不该记审计: %v", m)
	}
	// 别的来源不受影响；管理端口也不受影响。
	if code, _, _ := from(b, adminTok, "GET", "/admin/v1/overview"); code != 200 {
		t.Fatalf("来源 B: %d", code)
	}
	aget(t, admin+"/admin/v1/overview")
	// 过了窗口恢复。
	advance(adminFailWindow)
	if code, _, _ := from(a, adminTok, "GET", "/admin/v1/overview"); code != 200 {
		t.Fatalf("过了窗口之后: %d", code)
	}
}

// 『中继端口上的认证失败限流』的"全体限流时管理端口和中继照常"，以及进入全体限流时的警告。
func TestAdminRelayPortGlobalLimit(t *testing.T) {
	fakeAdminClock(t)
	var buf bytes.Buffer
	var mu sync.Mutex
	cfg := Config{TrustedProxy: true}
	dir := t.TempDir()
	cfg.Users, _ = LoadUsers(filepath.Join(dir, "users.json"))
	cfg.AuditPath = filepath.Join(dir, "admin-audit.log")
	cfg.AdminOnRelayPort = true
	cfg.Token, cfg.AdminToken = tok, adminTok
	s := New(cfg, slog.New(slog.NewTextHandler(lockedWriter{w: &buf, mu: &mu}, nil)))
	hs := httptest.NewServer(s.Handler())
	t.Cleanup(hs.Close)
	as := httptest.NewServer(s.AdminHandler())
	t.Cleanup(as.Close)
	alice := addUser(t, s, "alice@example.com")

	// 100 个来源各失败一次。
	for i := 0; i < 100; i++ {
		adminCall(t, "GET", hs.URL+"/admin/v1/overview", "wrong", "CF-Connecting-IP", fmt.Sprintf("203.0.113.%d", i))
	}
	// 一个新的来源带正确的令牌：429。
	if code, m, _ := adminCall(t, "GET", hs.URL+"/admin/v1/overview", adminTok, "CF-Connecting-IP", "192.0.2.200"); code != 429 || m["code"] != "RATE_LIMITED" {
		t.Fatalf("全体限流时中继端口上的管理请求: %d %v", code, m)
	}
	// 管理端口和中继照常。
	aget(t, as.URL+"/admin/v1/overview")
	if code, _ := get(t, hs.URL+"/v1/nodes", hdr(alice, "1", "")); code != 200 {
		t.Fatalf("全体限流时的中继: %d", code)
	}
	mu.Lock()
	logged := buf.String()
	mu.Unlock()
	if strings.Count(logged, "全体限流") != 1 {
		t.Fatalf("进入全体限流时应记一条警告: %s", logged)
	}
}

// 来源表有上限：满了之后不再新增，按全体限流处理。
func TestAdminFailSourcesBounded(t *testing.T) {
	old := adminFailSources
	adminFailSources = 5
	t.Cleanup(func() { adminFailSources = old })
	l := &failLimiter{}
	now := time.Now()
	for i := 0; i < 5; i++ {
		tk, _ := l.admit(fmt.Sprintf("10.0.0.%d", i), now)
		l.failed(tk)
	}
	if _, why := l.admit("10.0.0.99", now); why == "" {
		t.Fatal("来源表满了之后新来源应被限流")
	}
	if len(l.sources) > 5 {
		t.Fatalf("来源表超过了上限: %d", len(l.sources))
	}
	// 窗口过去之后清理。
	later := now.Add(adminFailWindow + time.Second)
	if _, why := l.admit("10.0.0.99", later); why != "" || len(l.sources) != 1 {
		t.Fatalf("窗口过去之后应清空: %d", len(l.sources))
	}
}
