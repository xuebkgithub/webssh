package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const adminTok = "admin-0123456789abcdef-0123456789"

// adminStart 起一个带管理处理器的 Relay，返回它、中继地址和管理地址。
func adminStart(t *testing.T, cfg Config) (*Server, string, string) {
	t.Helper()
	cfg.Token, cfg.AdminToken = tok, adminTok
	s := New(cfg, quiet)
	hs := httptest.NewServer(s.Handler())
	t.Cleanup(hs.Close)
	as := httptest.NewServer(s.AdminHandler())
	t.Cleanup(as.Close)
	return s, hs.URL, as.URL
}

// adminCall 向管理接口发请求。token 为空时不带 Authorization。
func adminCall(t *testing.T, method, url, token string, extra ...string) (int, map[string]any, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		req.Header.Set(extra[i], extra[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, string(raw)
}

func aget(t *testing.T, url string) map[string]any {
	t.Helper()
	code, m, raw := adminCall(t, "GET", url, adminTok)
	if code != 200 {
		t.Fatalf("GET %s = %d %s", url, code, raw)
	}
	return m
}

func items(m map[string]any) []map[string]any {
	var out []map[string]any
	for _, it := range m["items"].([]any) {
		out = append(out, it.(map[string]any))
	}
	return out
}

func emails(m map[string]any) string {
	var out []string
	for _, it := range items(m) {
		e := it["email"].(string)
		if it["shared"] == true {
			e = "<shared>"
		}
		out = append(out, e)
	}
	return strings.Join(out, ",")
}

// 『管理接口的认证』
func TestAdminAuth(t *testing.T) {
	s, relayURL, admin := adminStart(t, Config{})
	alice := addUser(t, s, "alice@example.com")

	for name, token := range map[string]string{"不带令牌": "", "用户令牌": alice, "共享令牌": tok, "错的": "wrong"} {
		code, m, _ := adminCall(t, "GET", admin+"/admin/v1/overview", token)
		if code != 401 || m["code"] != "UNAUTHORIZED" || m["message"] == nil {
			t.Errorf("%s: %d %v", name, code, m)
		}
	}
	// 令牌放在 URL 里不被接受。
	if code, _, _ := adminCall(t, "GET", admin+"/admin/v1/overview?token="+adminTok, ""); code != 401 {
		t.Errorf("URL 里的令牌: %d", code)
	}
	// 不是 Bearer 的写法不被接受。
	if code, _, _ := adminCall(t, "GET", admin+"/admin/v1/overview", "", "Authorization", adminTok); code != 401 {
		t.Errorf("不带 Bearer 前缀: %d", code)
	}
	// 未认证时不透露路径是否存在；认证之后才是 404。
	if code, _, _ := adminCall(t, "GET", admin+"/admin/v1/no-such-thing", ""); code != 401 {
		t.Errorf("未认证访问不存在的路径: %d", code)
	}
	if code, m, _ := adminCall(t, "GET", admin+"/admin/v1/no-such-thing", adminTok); code != 404 || m["code"] != "NOT_FOUND" {
		t.Errorf("认证后访问不存在的路径: %d %v", code, m)
	}
	// 未认证的操作不执行。
	if code, _, _ := adminCall(t, "POST", admin+"/admin/v1/users/alice@example.com/disable", ""); code != 401 {
		t.Errorf("未认证的停用: %d", code)
	}
	if code, _ := get(t, relayURL+"/v1/nodes", hdr(alice, "1", "")); code != 200 {
		t.Errorf("未认证的停用生效了: %d", code)
	}
	// 管理接口只在管理端口上：中继端口上没有。
	if code, _ := get(t, relayURL+"/admin/v1/overview", hdr(adminTok, "1", "")); code != 404 {
		t.Errorf("中继端口上的管理路径: %d", code)
	}
	// 管理令牌在中继端口上什么也不是。
	if code, _ := get(t, relayURL+"/v1/nodes", hdr(adminTok, "1", "")); code != 401 {
		t.Errorf("管理令牌用在中继端口上: %d", code)
	}
	if code, _, _ := adminCall(t, "GET", admin+"/admin/v1/overview", adminTok); code != 200 {
		t.Errorf("正确的管理令牌: %d", code)
	}
}

// 没有配置管理令牌的 Relay，管理处理器谁也不放行。
func TestAdminHandlerWithoutToken(t *testing.T) {
	s := New(Config{Token: tok}, quiet)
	as := httptest.NewServer(s.AdminHandler())
	defer as.Close()
	for _, token := range []string{"", tok, "anything"} {
		if code, _, _ := adminCall(t, "GET", as.URL+"/admin/v1/overview", token); code != 401 {
			t.Errorf("没有管理令牌时 %q 被放行了: %d", token, code)
		}
	}
	req, _ := http.NewRequest("GET", as.URL+"/admin/v1/overview", nil)
	req.Header.Set("Authorization", "Bearer ")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 401 {
		t.Errorf("空的 Bearer: %v %v", resp, err)
	}
}

// 失败的认证限量记录，日志里没有对方给的令牌。
func TestAdminAuthFailureLog(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	s := New(Config{Token: tok, AdminToken: adminTok}, slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil)))
	as := httptest.NewServer(s.AdminHandler())
	defer as.Close()
	for i := 0; i < 20; i++ {
		adminCall(t, "GET", as.URL+"/admin/v1/overview", "guess-number-one-two-three")
	}
	mu.Lock()
	out := buf.String()
	mu.Unlock()
	if n := strings.Count(out, "管理接口认证失败"); n != 1 {
		t.Errorf("20 次失败记了 %d 条，应为 1 条:\n%s", n, out)
	}
	if strings.Contains(out, "guess-number") {
		t.Errorf("日志里有对方给的令牌:\n%s", out)
	}
}

// 『概览接口』
func TestAdminOverview(t *testing.T) {
	s, url, admin := adminStart(t, Config{MaxConnections: 9})
	s.Version = "1.2.3"
	// 用户表为空、只有共享令牌的节点：不算用户。
	sc := online(t, url, tok, "n-cccc3333")
	m := aget(t, admin+"/admin/v1/overview")
	users := m["users"].(map[string]any)
	if users["total"] != 0.0 || users["online"] != 0.0 || m["nodesOnline"] != 1.0 || m["sharedToken"] != true || m["version"] != "1.2.3" {
		t.Fatalf("只有共享令牌的节点时: %v", m)
	}
	_ = sc.CloseNow()
	eventually(t, "共享令牌的节点下线", func() bool { return len(s.Stats().Nodes) == 0 })

	alice := addUser(t, s, "alice@example.com")
	addUser(t, s, "bob@example.com")
	addUser(t, s, "carol@example.com")
	if err := s.DisableUser("carol@example.com"); err != nil {
		t.Fatal(err)
	}
	ac := online(t, url, alice, "n-aaaa1111")
	a, b := pairAs(t, url, alice, "n-aaaa1111", ac)
	send(t, a, b, 1000)
	send(t, b, a, 300)
	var rel, traffic map[string]any
	eventually(t, "概览里的数字到位", func() bool {
		m = aget(t, admin+"/admin/v1/overview")
		rel, traffic = m["relays"].(map[string]any), m["traffic"].(map[string]any)
		return rel["active"] == 1.0 && traffic["bytesUp"] == 1000.0 && traffic["bytesDown"] == 300.0
	})
	users = m["users"].(map[string]any)
	if users["total"] != 3.0 || users["online"] != 1.0 || users["disabled"] != 1.0 || m["nodesOnline"] != 1.0 ||
		rel["pairing"] != 0.0 || rel["max"] != 9.0 {
		t.Fatalf("概览: %v", m)
	}
	res := m["resources"].(map[string]any)
	if res["goroutines"].(float64) <= 0 || res["heapBytes"].(float64) <= 0 || res["sysBytes"].(float64) <= 0 || m["uptimeSeconds"].(float64) < 0 {
		t.Fatalf("资源占用: %v", res)
	}
	if v := m["vault"].(map[string]any); v["mode"] != "" || v["active"] != 0.0 || v["max"] != 16.0 {
		t.Fatalf("保险库中转: %v", v)
	}
	if _, err := time.Parse(time.RFC3339Nano, m["started"].(string)); err != nil {
		t.Fatalf("started: %v", m["started"])
	}
}

// 『用户列表』
func TestAdminUsersList(t *testing.T) {
	s, url, admin := adminStart(t, Config{})
	alice := addUser(t, s, "alice@example.com")
	if _, _, err := s.AddUser("bob@example.com", "办公室 Office"); err != nil {
		t.Fatal(err)
	}
	addUser(t, s, "carol@example.com")
	if err := s.DisableUser("carol@example.com"); err != nil {
		t.Fatal(err)
	}
	ac := online(t, url, alice, "n-aaaa1111")
	a, b := pairAs(t, url, alice, "n-aaaa1111", ac)
	send(t, a, b, 1000)

	code, m, raw := adminCall(t, "GET", admin+"/admin/v1/users", adminTok)
	if code != 200 || m["total"] != 4.0 || emails(m) != "alice@example.com,bob@example.com,carol@example.com,<shared>" {
		t.Fatalf("列表: %d %s", code, raw)
	}
	// 从没有过连接的用户，首次和最近出现的时间是 null，不是零值日期。
	if bobItem := items(m)[1]; bobItem["firstSeen"] != nil || bobItem["lastSeen"] != nil || strings.Contains(raw, "0001-01-01") {
		t.Errorf("没有出现过的用户的时间应为 null: %v", bobItem)
	}
	al := items(m)[0]
	for _, k := range []string{"email", "disabled", "created", "note", "online", "nodes", "relays", "bytesUp", "bytesDown", "firstSeen", "lastSeen"} {
		if _, ok := al[k]; !ok {
			t.Errorf("用户项缺少 %s: %v", k, al)
		}
	}
	if al["online"] != true || al["nodes"] != 1.0 || al["relays"] != 1.0 || al["bytesUp"] != 1000.0 || al["disabled"] != false {
		t.Errorf("Alice 的一项: %v", al)
	}
	low := strings.ToLower(raw)
	if strings.Contains(raw, alice) || strings.Contains(raw, strings.TrimPrefix(alice, TokenPrefix)) || strings.Contains(low, "token") || strings.Contains(low, "sha256") {
		t.Errorf("列表里有令牌或哈希: %s", raw)
	}

	for query, want := range map[string]string{
		"q=ALI":                    "alice@example.com",
		"q=office":                 "bob@example.com",
		"state=online":             "alice@example.com",
		"state=offline":            "bob@example.com",
		"state=disabled":           "carol@example.com",
		"offset=1&limit=2":         "bob@example.com,carol@example.com",
		"limit=1":                  "alice@example.com",
		"offset=99":                "",
		"limit=100000":             "alice@example.com,bob@example.com,carol@example.com,<shared>",
		"q=nobody":                 "",
		"q=example&state=disabled": "carol@example.com",
	} {
		got := aget(t, admin+"/admin/v1/users?"+query)
		if emails(got) != want {
			t.Errorf("?%s → %q，期望 %q", query, emails(got), want)
		}
	}
	// total 是筛选之后、分页之前的项数。
	if got := aget(t, admin+"/admin/v1/users?offset=1&limit=2"); got["total"] != 4.0 {
		t.Errorf("分页时的 total: %v", got["total"])
	}
	if got := aget(t, admin+"/admin/v1/users?q=ALI&limit=1&offset=5"); got["total"] != 1.0 {
		t.Errorf("筛选后的 total: %v", got["total"])
	}
	for _, bad := range []string{"limit=abc", "offset=-1", "limit=-5", "state=sleeping", "offset=1.5"} {
		if code, m, _ := adminCall(t, "GET", admin+"/admin/v1/users?"+bad, adminTok); code != 400 || m["code"] != "BAD_REQUEST" {
			t.Errorf("?%s: %d %v", bad, code, m)
		}
	}
}

// 共享令牌关闭且没有过流量时，列表里没有"共享令牌"一项。
func TestAdminUsersSharedRow(t *testing.T) {
	s, _, admin := adminStart(t, Config{SharedTokenOff: true})
	for _, e := range []string{"a@x.io", "b@x.io", "c@x.io", "d@x.io", "e@x.io"} {
		addUser(t, s, e)
	}
	m := aget(t, admin+"/admin/v1/users?offset=2&limit=2")
	if m["total"] != 5.0 || emails(m) != "c@x.io,d@x.io" {
		t.Fatalf("分页: %v %s", m["total"], emails(m))
	}
	// 关了但有过流量：仍然列出。
	s.addTraffic(principal{}, 10, 0)
	if m := aget(t, admin+"/admin/v1/users"); m["total"] != 6.0 || !strings.HasSuffix(emails(m), ",<shared>") {
		t.Fatalf("有过流量的共享令牌一组应列出: %s", emails(m))
	}
}

// 『单个用户的详情』
func TestAdminUserDetail(t *testing.T) {
	s, url, admin := adminStart(t, Config{})
	alice := addUser(t, s, "alice@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	a, b := pairAs(t, url, alice, "n-aaaa1111", ac)
	send(t, a, b, 10)
	online(t, url, tok, "n-cccc3333")

	m := aget(t, admin+"/admin/v1/users/Alice@Example.com")
	nodes, relays := m["nodeList"].([]any), m["relayList"].([]any)
	if m["email"] != "alice@example.com" || len(nodes) != 1 || len(relays) != 1 {
		t.Fatalf("详情: %v", m)
	}
	n := nodes[0].(map[string]any)
	if n["id"] != "n-aaaa1111" || n["since"] == nil || n["ip"] == "" {
		t.Fatalf("节点: %v", n)
	}
	if _, ok := n["version"]; !ok {
		t.Fatalf("节点缺少 version: %v", n)
	}
	if r := relays[0].(map[string]any); r["node"] != "n-aaaa1111" || r["user"] != "alice@example.com" || r["kind"] != "tunnel" {
		t.Fatalf("中转: %v", r)
	}

	sh := aget(t, admin+"/admin/v1/users/shared")
	if sh["shared"] != true || sh["email"] != "" || len(sh["nodeList"].([]any)) != 1 ||
		sh["nodeList"].([]any)[0].(map[string]any)["id"] != "n-cccc3333" || len(sh["relayList"].([]any)) != 0 {
		t.Fatalf("共享令牌一组的详情: %v", sh)
	}
	if code, m, _ := adminCall(t, "GET", admin+"/admin/v1/users/nobody@example.com", adminTok); code != 404 || m["code"] != "NOT_FOUND" {
		t.Fatalf("不存在的用户: %d %v", code, m)
	}
	if code, m, _ := adminCall(t, "GET", admin+"/admin/v1/users/not-an-email", adminTok); code != 404 || m["code"] != "NOT_FOUND" {
		t.Fatalf("写法不对的邮箱: %d %v", code, m)
	}
}

// tick 等到时钟往前走了一格：之后建立的中转，开始时间一定比之前的晚，不靠睡眠的长短。
func tick() {
	for t0 := time.Now(); !time.Now().After(t0); {
	}
}

// 『中转列表』
func TestAdminRelaysList(t *testing.T) {
	s, url, admin := adminStart(t, Config{VaultUpstream: "tcp://" + echoUpstream(t)})
	alice, bob := addUser(t, s, "alice@example.com"), addUser(t, s, "bob@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	bc := online(t, url, bob, "n-bbbb2222")
	a, b := pairAs(t, url, alice, "n-aaaa1111", ac)
	send(t, a, b, 1000)
	tick()
	// pairAs 返回时中转可能还没转成 active（handleConnect 拿到节点连接后才转）；发一帧数据保证已经在转发。
	ba, bb := pairAs(t, url, bob, "n-bbbb2222", bc)
	send(t, ba, bb, 1)
	tick()
	vp := ws(t, url+"/v1/vault/pipe", hdr(tok, "1", ""))
	tick()
	// 第四条：Alice 发起、节点还没拨入。
	_ = ws(t, url+"/v1/connect?node=n-aaaa1111", hdr(alice, "1", ""))

	var m map[string]any
	eventually(t, "四条中转都在", func() bool { m = aget(t, admin+"/admin/v1/relays"); return m["total"] == 4.0 })
	its := items(m)
	// 从新到旧。
	if its[0]["state"] != "pairing" || its[1]["kind"] != "vault" || its[2]["user"] != "bob@example.com" || its[3]["user"] != "alice@example.com" {
		t.Fatalf("排序: %v", its)
	}
	first := its[3]
	for _, k := range []string{"id", "kind", "user", "node", "source", "state", "since", "lastActive", "bytesUp", "bytesDown"} {
		if _, ok := first[k]; !ok {
			t.Errorf("中转项缺少 %s: %v", k, first)
		}
	}
	if first["kind"] != "tunnel" || first["node"] != "n-aaaa1111" || first["state"] != "active" || first["source"] == "" || first["bytesUp"] != 1000.0 {
		t.Errorf("Alice 的中转: %v", first)
	}
	if its[1]["user"] != "" || its[1]["node"] != "" {
		t.Errorf("共享令牌的盲管道: %v", its[1])
	}

	for query, want := range map[string]float64{
		"user=bob@example.com":                1,
		"user=BOB@example.com":                1,
		"user=shared":                         1,
		"user=alice@example.com":              2,
		"user=alice@example.com&state=active": 1,
		"node=n-aaaa1111":                     2,
		"kind=vault":                          1,
		"kind=tunnel":                         3,
		"state=pairing":                       1,
		"q=bbbb":                              1,
		"q=ALICE":                             2,
		"q=127.0.0.1":                         4,
		"user=nobody@example.com":             0,
	} {
		if got := aget(t, admin+"/admin/v1/relays?"+query); got["total"] != want {
			t.Errorf("?%s → total %v，期望 %v", query, got["total"], want)
		}
	}
	if got := aget(t, admin+"/admin/v1/relays?offset=1&limit=2"); got["total"] != 4.0 || len(items(got)) != 2 || items(got)[0]["kind"] != "vault" {
		t.Errorf("分页: %v", got)
	}
	for _, bad := range []string{"kind=udp", "state=done", "limit=x"} {
		if code, m, _ := adminCall(t, "GET", admin+"/admin/v1/relays?"+bad, adminTok); code != 400 || m["code"] != "BAD_REQUEST" {
			t.Errorf("?%s: %d %v", bad, code, m)
		}
	}
	// 结束的不再列出。
	_ = a.CloseNow()
	_ = vp.CloseNow()
	eventually(t, "结束的中转不再列出", func() bool { return aget(t, admin+"/admin/v1/relays")["total"] == 2.0 })
}

// 『关闭一条中转』经接口。
func TestAdminCloseRelay(t *testing.T) {
	s, url, admin := adminStart(t, Config{})
	alice := addUser(t, s, "alice@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	a1, b1 := pairAs(t, url, alice, "n-aaaa1111", ac)
	send(t, a1, b1, 111)
	a2, b2 := pairAs(t, url, alice, "n-aaaa1111", ac)
	send(t, a2, b2, 222)
	var id string
	eventually(t, "找到第一条", func() bool {
		for _, it := range items(aget(t, admin+"/admin/v1/relays")) {
			if it["bytesUp"] == 111.0 {
				id = it["id"].(string)
			}
		}
		return id != ""
	})
	if code, m, _ := adminCall(t, "POST", admin+"/admin/v1/relays/ffffffffffffffff/close", adminTok); code != 404 || m["code"] != "NOT_FOUND" {
		t.Fatalf("不存在的中转: %d %v", code, m)
	}
	code, m, _ := adminCall(t, "POST", admin+"/admin/v1/relays/"+id+"/close", adminTok)
	if code != 200 || m["closed"] != true || m["auditSaved"] != true {
		t.Fatalf("关闭: %d %v", code, m)
	}
	if !closedWithin(a1, 2*time.Second) {
		t.Fatal("被关闭的中转应在 2 秒内断开")
	}
	send(t, a2, b2, 5)
	if code, _, _ := adminCall(t, "GET", admin+"/admin/v1/relays/"+id+"/close", adminTok); code < 400 {
		t.Fatalf("GET 不该能关闭: %d", code)
	}
}

// 『断开、停用和启用用户』
func TestAdminUserOps(t *testing.T) {
	s, url, admin := adminStart(t, Config{})
	alice, bob := addUser(t, s, "alice@example.com"), addUser(t, s, "bob@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	bc := online(t, url, bob, "n-bbbb2222")
	a, b := pairAs(t, url, alice, "n-aaaa1111", ac)

	// 断开但不停用。
	code, m, _ := adminCall(t, "POST", admin+"/admin/v1/users/alice@example.com/kick", adminTok)
	if code != 200 || m["closed"].(float64) < 3 {
		t.Fatalf("kick: %d %v", code, m)
	}
	var wg sync.WaitGroup
	for name, c := range map[string]*websocket.Conn{"控制连接": ac, "发起端": a, "节点的数据连接": b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !closedWithin(c, 2*time.Second) {
				t.Errorf("kick 之后%s应在 2 秒内断开", name)
			}
		}()
	}
	wg.Wait()
	ac = online(t, url, alice, "n-aaaa1111") // 带原令牌重新连接成功
	if l := s.ListUsers(); l[0].Disabled {
		t.Fatal("kick 不该停用用户")
	}

	// 停用。
	code, m, _ = adminCall(t, "POST", admin+"/admin/v1/users/ALICE@example.com/disable", adminTok)
	if code != 200 || m["closed"].(float64) < 1 || m["sharedToken"] != true {
		t.Fatalf("disable: %d %v", code, m)
	}
	if !closedWithin(ac, 2*time.Second) {
		t.Fatal("停用后控制连接应断开")
	}
	if code, body := get(t, url+"/v1/nodes", hdr(alice, "1", "")); code != 403 || body["code"] != "USER_DISABLED" {
		t.Fatalf("停用后: %d %v", code, body)
	}
	// 启用。
	if code, _, _ := adminCall(t, "POST", admin+"/admin/v1/users/alice@example.com/enable", adminTok); code != 200 {
		t.Fatalf("enable: %d", code)
	}
	if code, _ := get(t, url+"/v1/nodes", hdr(alice, "1", "")); code != 200 {
		t.Fatalf("启用后: %d", code)
	}

	// 共享令牌一组：可以断开，不能停用、启用。
	sc := online(t, url, tok, "n-cccc3333")
	if code, m, _ := adminCall(t, "POST", admin+"/admin/v1/users/shared/kick", adminTok); code != 200 || m["closed"] != 1.0 {
		t.Fatalf("断开共享令牌一组: %d %v", code, m)
	}
	if !closedWithin(sc, 2*time.Second) {
		t.Fatal("共享令牌一组的连接应断开")
	}
	for _, op := range []string{"disable", "enable"} {
		if code, m, _ := adminCall(t, "POST", admin+"/admin/v1/users/shared/"+op, adminTok); code != 400 || m["code"] != "BAD_REQUEST" {
			t.Fatalf("shared/%s: %d %v", op, code, m)
		}
	}
	// 不存在的用户。
	for _, op := range []string{"kick", "disable", "enable"} {
		if code, m, _ := adminCall(t, "POST", admin+"/admin/v1/users/nobody@example.com/"+op, adminTok); code != 404 || m["code"] != "NOT_FOUND" {
			t.Fatalf("nobody/%s: %d %v", op, code, m)
		}
	}
	// 这一路下来 Bob 的控制连接没有断过。
	if !stillOpen(bc, 300*time.Millisecond) {
		t.Fatal("Bob 的控制连接不该断")
	}

	// 没有签发令牌的接口，任何应答里都没有令牌。
	before := len(s.ListUsers())
	for _, c := range [][2]string{{"POST", "/admin/v1/users"}, {"POST", "/admin/v1/users/alice@example.com/reset"},
		{"DELETE", "/admin/v1/users/alice@example.com"}, {"PUT", "/admin/v1/users/alice@example.com"}} {
		code, _, raw := adminCall(t, c[0], admin+c[1], adminTok)
		if code >= 200 && code < 300 {
			t.Errorf("%s %s 不该成功: %d", c[0], c[1], code)
		}
		if strings.Contains(raw, TokenPrefix) {
			t.Errorf("%s %s 的应答里有令牌: %s", c[0], c[1], raw)
		}
	}
	if len(s.ListUsers()) != before {
		t.Fatal("用户表变了")
	}
	if code, _ := get(t, url+"/v1/nodes", hdr(alice, "1", "")); code != 200 {
		t.Fatalf("Alice 的令牌被换掉了: %d", code)
	}
}

// 『管理操作的审计』
func TestAdminAudit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "admin-audit.log")
	users, _ := LoadUsers(filepath.Join(dir, "users.json"))
	s, _, admin := adminStart(t, Config{Users: users, AuditPath: path})
	alice := addUser(t, s, "alice@example.com")

	if m := aget(t, admin+"/admin/v1/audit"); m["total"] != 0.0 || len(m["items"].([]any)) != 0 {
		t.Fatalf("一开始应没有记录: %v", m)
	}
	// 查询不记审计。
	for i := 0; i < 3; i++ {
		aget(t, admin+"/admin/v1/overview")
		aget(t, admin+"/admin/v1/users")
		aget(t, admin+"/admin/v1/relays")
		aget(t, admin+"/admin/v1/users/alice@example.com")
	}
	if m := aget(t, admin+"/admin/v1/audit"); m["total"] != 0.0 {
		t.Fatalf("查询被记了审计: %v", m)
	}

	t0 := time.Now().Add(-time.Second)
	who := EncodeUser("Admin@Example.com")
	if code, _, _ := adminCall(t, "POST", admin+"/admin/v1/users/alice@example.com/disable", adminTok, HeaderUser, who); code != 200 {
		t.Fatal(code)
	}
	if code, _, _ := adminCall(t, "POST", admin+"/admin/v1/relays/ffffffffffffffff/close", adminTok); code != 404 {
		t.Fatal(code)
	}
	adminCall(t, "POST", admin+"/admin/v1/users/alice@example.com/enable", adminTok, HeaderUser, "%%%不是 base64")
	adminCall(t, "POST", admin+"/admin/v1/users/shared/disable", adminTok)
	adminCall(t, "POST", admin+"/admin/v1/users/nobody@example.com/kick", adminTok)
	adminCall(t, "POST", admin+"/admin/v1/users/shared/kick", adminTok)

	m := aget(t, admin+"/admin/v1/audit")
	its := items(m)
	if m["total"] != 6.0 || len(its) != 6 {
		t.Fatalf("审计记录: %v", m)
	}
	// 从新到旧。
	want := [][3]string{{"user.kick", "shared", "ok"}, {"user.kick", "nobody@example.com", "not_found"}, {"user.disable", "shared", "bad_request"},
		{"user.enable", "alice@example.com", "ok"}, {"relay.close", "ffffffffffffffff", "not_found"}, {"user.disable", "alice@example.com", "ok"}}
	for i, w := range want {
		if its[i]["action"] != w[0] || its[i]["target"] != w[1] || its[i]["result"] != w[2] {
			t.Errorf("第 %d 条: %v，期望 %v", i, its[i], w)
		}
	}
	last := its[5]
	ts, err := time.Parse(time.RFC3339Nano, last["time"].(string))
	if err != nil || ts.Before(t0) || last["source"] == "" || last["claimedBy"] != "admin@example.com" {
		t.Errorf("停用的那一条: %v", last)
	}
	if its[3]["claimedBy"] != "" || its[4]["claimedBy"] != "" {
		t.Errorf("没有自报或自报不合规时应为空: %v %v", its[3], its[4])
	}
	if got := aget(t, admin+"/admin/v1/audit?offset=1&limit=2"); got["total"] != 6.0 || len(items(got)) != 2 || items(got)[0]["target"] != "nobody@example.com" {
		t.Errorf("审计分页: %v", got)
	}

	// 文件：0600，每行一条 JSON，没有任何令牌。
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("审计文件: %v %v", fi, err)
	}
	raw, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("审计文件有 %d 行", len(lines))
	}
	for _, l := range lines {
		var e map[string]any
		if json.Unmarshal([]byte(l), &e) != nil || e["action"] == nil {
			t.Errorf("审计文件的一行不是 JSON: %q", l)
		}
	}
	for _, secret := range []string{adminTok, alice, tok} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("审计文件里有令牌")
		}
	}

	// 重启后仍能查到。
	s2 := New(Config{Token: tok, AdminToken: adminTok, Users: users, AuditPath: path}, quiet)
	as2 := httptest.NewServer(s2.AdminHandler())
	defer as2.Close()
	m2 := aget(t, as2.URL+"/admin/v1/audit")
	if m2["total"] != 6.0 || items(m2)[5]["action"] != "user.disable" || items(m2)[0]["target"] != "shared" {
		t.Fatalf("重启后的审计记录: %v", m2)
	}
}

// 审计日志也进 Relay 的日志；内存里只留最近 500 条；文件超过上限时轮换，重启后跨两个文件读回。
func TestAdminAuditLimits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "admin-audit.log")
	var buf bytes.Buffer
	var mu sync.Mutex
	cfg := Config{Token: tok, AdminToken: adminTok, AuditPath: path, AuditMaxBytes: 2000, AdminOpBurst: 1000}
	s := New(cfg, slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil)))
	as := httptest.NewServer(s.AdminHandler())
	defer as.Close()
	for i := 0; i < 30; i++ {
		adminCall(t, "POST", as.URL+"/admin/v1/users/shared/kick", adminTok)
	}
	mu.Lock()
	logged := strings.Count(buf.String(), "管理操作")
	mu.Unlock()
	if logged != 30 {
		t.Errorf("Relay 的日志里有 %d 条管理操作，应为 30 条", logged)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Size() > 2000+400 {
		t.Fatalf("审计文件没有轮换: %v %v", fi, err)
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("没有轮换出的上一个文件: %v", err)
	}
	if m := aget(t, as.URL+"/admin/v1/audit?limit=200"); m["total"] != 30.0 || len(items(m)) != 30 {
		t.Fatalf("轮换之后内存里的记录: %v", m["total"])
	}
	// 重启：从当前文件和上一个文件读回（两个文件加起来够的部分）。
	s2 := New(cfg, quiet)
	as2 := httptest.NewServer(s2.AdminHandler())
	defer as2.Close()
	cur, _ := os.ReadFile(path)
	prev, _ := os.ReadFile(path + ".1")
	onDisk := float64(strings.Count(string(cur), "\n") + strings.Count(string(prev), "\n"))
	if m := aget(t, as2.URL+"/admin/v1/audit?limit=200"); m["total"] != onDisk || onDisk <= float64(strings.Count(string(cur), "\n")) {
		t.Fatalf("重启后读回 %v 条，磁盘上两个文件共 %v 条", m["total"], onDisk)
	}

	// 内存里最多 500 条。
	s3 := New(Config{Token: tok, AdminToken: adminTok}, quiet)
	for i := 0; i < 520; i++ {
		s3.audit.record(auditEntry{Action: "user.kick", Target: "shared", Result: "ok"})
	}
	as3 := httptest.NewServer(s3.AdminHandler())
	defer as3.Close()
	if m := aget(t, as3.URL+"/admin/v1/audit?limit=100000"); m["total"] != 500.0 || len(items(m)) != 200 {
		t.Fatalf("内存里的上限: total=%v items=%d", m["total"], len(items(m)))
	}
}

// 『管理面不影响转发』：审计文件写不了时操作照常执行。
func TestAdminAuditUnwritable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root 不受目录权限限制")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "admin-audit.log")
	_ = os.Mkdir(filepath.Join(dir, "sub"), 0o700)
	s, url, admin := adminStart(t, Config{AuditPath: path})
	alice := addUser(t, s, "alice@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	_ = os.Chmod(filepath.Join(dir, "sub"), 0o500)
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "sub"), 0o700) })

	code, m, _ := adminCall(t, "POST", admin+"/admin/v1/users/alice@example.com/kick", adminTok)
	if code != 200 || m["auditSaved"] != false || m["closed"] != 1.0 {
		t.Fatalf("审计文件写不了时的 kick: %d %v", code, m)
	}
	if !closedWithin(ac, 2*time.Second) {
		t.Fatal("连接应照常被断开")
	}
	if got := aget(t, admin+"/admin/v1/audit"); got["total"] != 1.0 || items(got)[0]["action"] != "user.kick" {
		t.Fatalf("内存里应仍能查到这一条: %v", got)
	}
	// 中继照常。
	online(t, url, alice, "n-aaaa1111")
}

// 请求体有上限；管理接口不认 GET 以外的方法去读数据。
func TestAdminBodyLimit(t *testing.T) {
	_, _, admin := adminStart(t, Config{})
	req, _ := http.NewRequest("POST", admin+"/admin/v1/users/shared/kick", strings.NewReader(strings.Repeat("x", 70<<10)))
	req.Header.Set("Authorization", "Bearer "+adminTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("超过 64 KiB 的请求体: %d", resp.StatusCode)
	}
}

// 断开"共享令牌"这一组之后，用共享令牌的可以马上重新连上：断开不是停用。
func TestAdminKickSharedThenReconnect(t *testing.T) {
	s, url, admin := adminStart(t, Config{})
	sc := online(t, url, tok, "n-cccc3333")
	for i := 0; i < 3; i++ {
		if code, m, _ := adminCall(t, "POST", admin+"/admin/v1/users/shared/kick", adminTok); code != 200 || m["closed"] != 1.0 {
			t.Fatalf("第 %d 次断开共享令牌一组: %d %v", i+1, code, m)
		}
		if !closedWithin(sc, 2*time.Second) {
			t.Fatal("连接应断开")
		}
		sc = online(t, url, tok, "n-cccc3333") // 之前这里会得到 401"令牌刚刚失效"，直到重启
	}
	a, b := pair(t, url, "n-cccc3333", sc)
	send(t, a, b, 9)
	_ = s
}

// lastSeen 是最近一次"有连接"的时间：一直连着的，它跟着现在走；断开时记下断开的时刻。
func TestLastSeenFollowsConnection(t *testing.T) {
	s, url, _ := adminStart(t, Config{})
	alice := addUser(t, s, "alice@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	first := s.Traffic("alice@example.com").LastSeen
	time.Sleep(1100 * time.Millisecond)
	if got := s.Traffic("alice@example.com").LastSeen; !got.After(first) {
		t.Fatalf("连着的时候 lastSeen 没有跟着走: %v → %v", first, got)
	}
	time.Sleep(1100 * time.Millisecond)
	_ = ac.CloseNow()
	eventually(t, "节点下线", func() bool { return len(s.Stats().Nodes) == 0 })
	gone := s.Traffic("alice@example.com").LastSeen
	if gone.Sub(first) < 2*time.Second {
		t.Fatalf("断开时应记下断开的时刻: 首次 %v，断开后 %v", first, gone)
	}
	time.Sleep(1100 * time.Millisecond)
	if got := s.Traffic("alice@example.com").LastSeen; !got.Equal(gone) {
		t.Fatalf("断开之后 lastSeen 不该再动: %v → %v", gone, got)
	}
}

// 管理操作有速率限制：超出的是 429，不执行、不记审计。这样拿到管理令牌的人不能在几秒里
// 用大量操作把审计记录挤掉。查询不受这个限制。
func TestAdminOpRateLimit(t *testing.T) {
	_, _, admin := adminStart(t, Config{AdminOpBurst: 5})
	var ok, limited int
	for i := 0; i < 40; i++ {
		code, m, _ := adminCall(t, "POST", admin+"/admin/v1/users/shared/kick", adminTok)
		switch code {
		case 200:
			ok++
		case 429:
			limited++
			if m["code"] != "RATE_LIMITED" {
				t.Fatalf("429 的错误码: %v", m)
			}
		default:
			t.Fatalf("意外的应答: %d %v", code, m)
		}
	}
	if ok < 5 || ok > 8 || limited != 40-ok {
		t.Fatalf("放行 %d 次、限制 %d 次，突发上限是 5", ok, limited)
	}
	if m := aget(t, admin+"/admin/v1/audit"); m["total"] != float64(ok) {
		t.Fatalf("被限制的操作不该记审计: total=%v ok=%d", m["total"], ok)
	}
	// 查询不受限制。
	for i := 0; i < 30; i++ {
		aget(t, admin+"/admin/v1/overview")
	}
	// 失败的操作也算在限制里。
	if code, _, _ := adminCall(t, "POST", admin+"/admin/v1/relays/ffffffffffffffff/close", adminTok); code != 429 {
		t.Fatalf("限制期间失败的操作: %d", code)
	}
}

// 审计里的目标：写法不对的只记一个固定的标记，不把调用方写在路径里的东西原样记下来。
func TestAdminAuditTargetSanitized(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "admin-audit.log")
	_, _, admin := adminStart(t, Config{AuditPath: path})
	secret := "wru_PRETEND-THIS-IS-A-PASTED-TOKEN-0123456789"
	adminCall(t, "POST", admin+"/admin/v1/users/"+secret+"/kick", adminTok)
	adminCall(t, "POST", admin+"/admin/v1/relays/"+secret+"/close", adminTok)
	adminCall(t, "POST", admin+"/admin/v1/relays/zzzzzzzzzzzzzzzz/close", adminTok)
	adminCall(t, "POST", admin+"/admin/v1/users/a%20b@example.com/disable", adminTok)
	_, m, raw := adminCall(t, "GET", admin+"/admin/v1/audit", adminTok)
	for _, it := range items(m) {
		if it["target"] != "<invalid>" || it["result"] != "not_found" {
			t.Errorf("写法不对的目标应记成 <invalid>: %v", it)
		}
	}
	file, _ := os.ReadFile(path)
	if m["total"] != 4.0 || strings.Contains(raw, "PRETEND") || strings.Contains(string(file), "PRETEND") {
		t.Fatalf("调用方写在路径里的东西进了审计: %s", raw)
	}
}

// 审计文件：已经存在且权限过宽的会被收紧；上次崩溃留下的半行不连累下一条记录。
func TestAdminAuditFileHardening(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "admin-audit.log")
	good := `{"time":"2026-12-01T00:00:00Z","action":"user.kick","target":"shared","result":"ok","source":"127.0.0.1","claimedBy":""}`
	if err := os.WriteFile(path, []byte(good+"\n"+`{"time":"2026-12-01T00:00:01Z","action":"user.di`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, admin := adminStart(t, Config{AuditPath: path})
	if code, _, _ := adminCall(t, "POST", admin+"/admin/v1/users/shared/kick", adminTok); code != 200 {
		t.Fatal(code)
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("已有的审计文件权限没有收紧: %o", fi.Mode().Perm())
	}
	// 重新读：半行被跳过，它前后的两条都在。
	s2 := New(Config{Token: tok, AdminToken: adminTok, AuditPath: path}, quiet)
	if got := s2.audit.list(); len(got) != 2 {
		raw, _ := os.ReadFile(path)
		t.Fatalf("半行之后的记录丢了：读回 %d 条\n%s", len(got), raw)
	}
}

// 管理接口返回的字符串在入口处就校验过：节点自报的版本号、代理头里的来源地址。
func TestAdminViewsSanitized(t *testing.T) {
	s, url, admin := adminStart(t, Config{TrustedProxy: true})
	alice := addUser(t, s, "alice@example.com")
	h := hdr(alice, "1", "n-aaaa1111")
	h.Set("CF-Connecting-IP", `"><img src=x onerror=alert(1)>`)
	c := ws(t, url+"/v1/control", h)
	readJSON(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"t":"hello","version":"<script>alert(1)</script>"}`)); err != nil {
		t.Fatal(err)
	}
	h2 := hdr(alice, "1", "n-aaaa2222")
	h2.Set("CF-Connecting-IP", "203.0.113.7")
	c2 := ws(t, url+"/v1/control", h2)
	readJSON(t, c2)
	if err := c2.Write(ctx, websocket.MessageText, []byte(`{"t":"hello","version":"0.9.10+build.5"}`)); err != nil {
		t.Fatal(err)
	}
	h3 := hdr(alice, "1", "n-aaaa3333")
	h3.Set("CF-Connecting-IP", strings.Repeat("9", 5000))
	c3 := ws(t, url+"/v1/control", h3)
	readJSON(t, c3)
	if err := c3.Write(ctx, websocket.MessageText, []byte(`{"t":"hello","version":"`+strings.Repeat("1", 200)+`"}`)); err != nil {
		t.Fatal(err)
	}

	var nodes []any
	eventually(t, "三个节点都报了版本", func() bool {
		nodes = aget(t, admin+"/admin/v1/users/alice@example.com")["nodeList"].([]any)
		for _, n := range nodes {
			if n.(map[string]any)["id"] == "n-aaaa2222" && n.(map[string]any)["version"] == "0.9.10+build.5" {
				return len(nodes) == 3
			}
		}
		return false
	})
	for _, it := range nodes {
		n := it.(map[string]any)
		ip, ver := n["ip"].(string), n["version"].(string)
		if strings.ContainsAny(ip+ver, "<>\"'") || len(ip) > 64 || len(ver) > 32 {
			t.Errorf("节点 %v 的字段没有校验: ip=%.60q version=%.60q", n["id"], ip, ver)
		}
		switch n["id"] {
		case "n-aaaa1111", "n-aaaa3333":
			if ver != "" || !strings.HasPrefix(ip, "127.0.0.1") {
				t.Errorf("不合规的版本号应丢弃、不是地址的代理头应退回连接的地址: %v", n)
			}
		case "n-aaaa2222":
			if ip != "203.0.113.7" {
				t.Errorf("合法的代理头应照用: %v", n)
			}
		}
	}
	resp, err := http.Get(admin + "/admin/v1/overview")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("管理应答缺少 nosniff 或 no-store: %v", resp.Header)
	}
}

// 列表参数的边界；"共享令牌"一项不被邮箱搜索带出来。
func TestAdminListEdges(t *testing.T) {
	s, _, admin := adminStart(t, Config{})
	addUser(t, s, "alice@example.com")
	for query, want := range map[string]string{
		"q=a":      "alice@example.com",
		"q=e":      "alice@example.com",
		"q=red":    "",
		"q=shared": "<shared>",
		"q=共享":     "<shared>",
		"q=SHA":    "<shared>",
	} {
		if got := emails(aget(t, admin+"/admin/v1/users?"+query)); got != want {
			t.Errorf("?%s → %q，期望 %q", query, got, want)
		}
	}
	for _, bad := range []string{"/admin/v1/users?limit=0", "/admin/v1/relays?limit=0", "/admin/v1/audit?limit=0",
		"/admin/v1/relays?user=not-an-email", "/admin/v1/relays?user=a%20b@example.com"} {
		if code, m, _ := adminCall(t, "GET", admin+bad, adminTok); code != 400 || m["code"] != "BAD_REQUEST" {
			t.Errorf("%s: %d %v", bad, code, m)
		}
	}
	// 分块发送的超大请求体也被拒绝，错误码说的是"太大"。
	pr, pw := io.Pipe()
	go func() { _, _ = pw.Write(make([]byte, 70<<10)); _ = pw.Close() }()
	req, _ := http.NewRequest("POST", admin+"/admin/v1/users/shared/kick", pr)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	_ = resp.Body.Close()
	if resp.StatusCode != 413 || m["code"] != "TOO_LARGE" {
		t.Errorf("分块的超大请求体: %d %v", resp.StatusCode, m)
	}
}

// 管理接口的每一种应答里都没有令牌。
func TestAdminResponsesCarryNoToken(t *testing.T) {
	s, url, admin := adminStart(t, Config{VaultUpstream: "tcp://" + echoUpstream(t)})
	alice, bob := addUser(t, s, "alice@example.com"), addUser(t, s, "bob@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	a, b := pairAs(t, url, alice, "n-aaaa1111", ac)
	send(t, a, b, 10)
	_ = ws(t, url+"/v1/vault/pipe", hdr(bob, "1", ""))
	_ = ws(t, url+"/v1/connect?node=n-aaaa1111", hdr(alice, "1", "")) // 等待配对的，它的连接 ID 也不能露出来
	var conn string
	for m := readJSON(t, ac); ; m = readJSON(t, ac) {
		if m["t"] == "incoming" {
			conn = m["conn"].(string)
			break
		}
	}
	secrets := []string{adminTok, tok, alice, bob, strings.TrimPrefix(alice, TokenPrefix), conn, hashToken(alice), hashToken(bob)}
	calls := [][2]string{{"GET", "/admin/v1/overview"}, {"GET", "/admin/v1/users"}, {"GET", "/admin/v1/users/alice@example.com"},
		{"GET", "/admin/v1/users/shared"}, {"GET", "/admin/v1/relays"}, {"POST", "/admin/v1/users/bob@example.com/kick"},
		{"POST", "/admin/v1/users/bob@example.com/disable"}, {"POST", "/admin/v1/users/bob@example.com/enable"},
		{"POST", "/admin/v1/relays/ffffffffffffffff/close"}, {"GET", "/admin/v1/audit"}, {"GET", "/admin/v1/nope"}}
	for _, c := range calls {
		_, _, raw := adminCall(t, c[0], admin+c[1], adminTok)
		for _, sec := range secrets {
			if strings.Contains(raw, sec) {
				t.Errorf("%s %s 的应答里有令牌、哈希或配对用的连接 ID", c[0], c[1])
			}
		}
	}
}

// 认证失败的日志：来源很多时总量也有上限，记录表不会一直长。
func TestAdminAuthFailureLogBoundedAcrossSources(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	s := New(Config{Token: tok, AdminToken: adminTok}, slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil)))
	h := s.AdminHandler()
	for i := 0; i < 5000; i++ {
		req := httptest.NewRequest("GET", "/admin/v1/overview", nil)
		req.RemoteAddr = "10." + strings.Join([]string{itoa(i >> 16 & 255), itoa(i >> 8 & 255), itoa(i & 255)}, ".") + ":1234"
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	mu.Lock()
	n := strings.Count(buf.String(), "管理接口认证失败")
	mu.Unlock()
	if n > 100 {
		t.Errorf("5000 个不同来源的失败记了 %d 条日志", n)
	}
	s.admin.mu.Lock()
	size := len(s.admin.failLogged)
	s.admin.mu.Unlock()
	if size > 1100 {
		t.Errorf("记录表长到了 %d 项", size)
	}
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

// 概览里 relays 只计配对连接，保险库中转在 vault 里；反向代理方式下在途的请求也算进 vault.active。
func TestAdminOverviewVaultCounts(t *testing.T) {
	s, url, admin := adminStart(t, Config{VaultUpstream: "tcp://" + echoUpstream(t)})
	alice := addUser(t, s, "alice@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	a, b := pairAs(t, url, alice, "n-aaaa1111", ac)
	send(t, a, b, 1)
	_ = ws(t, url+"/v1/vault/pipe", hdr(alice, "1", ""))
	eventually(t, "一条隧道、一条盲管道", func() bool {
		m := aget(t, admin+"/admin/v1/overview")
		return m["relays"].(map[string]any)["active"] == 1.0 && m["relays"].(map[string]any)["pairing"] == 0.0 &&
			m["vault"].(map[string]any)["active"] == 1.0 && m["vault"].(map[string]any)["mode"] == "pipe"
	})

	hold := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-hold }))
	defer up.Close()
	defer close(hold)
	s2, url2, admin2 := adminStart(t, Config{VaultUpstream: up.URL})
	tok2 := addUser(t, s2, "alice@example.com")
	go func() {
		req, _ := http.NewRequest(http.MethodGet, url2+"/v1/vault/http/api/sync", nil)
		req.Header = vaultHdr(tok2)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	eventually(t, "反向代理在途的请求算进 vault.active", func() bool {
		m := aget(t, admin2+"/admin/v1/overview")
		return m["vault"].(map[string]any)["active"] == 1.0 && m["relays"].(map[string]any)["active"] == 0.0
	})
}
