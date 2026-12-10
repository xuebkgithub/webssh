package relay

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func asInt(v any) int {
	f, _ := v.(float64)
	return int(f)
}

// 『会话列表』
func TestAdminSessionsList(t *testing.T) {
	s, relayURL, adminURL := adminStart(t, Config{})
	alice := addUser(t, s, "alice@example.com")
	bob := addUser(t, s, "bob@example.com")
	aa, _ := pairAs(t, relayURL, alice, "n-aaaa1111", online(t, relayURL, alice, "n-aaaa1111"))
	ba, _ := pairAs(t, relayURL, bob, "n-bbbb2222", online(t, relayURL, bob, "n-bbbb2222"))
	// 一条没有报过的中转（旧版 Agent）：不出现在列表里。
	pairAs(t, relayURL, bob, "n-bbbb2222", online(t, relayURL, bob, "n-bbbb2222"))

	if m := aget(t, adminURL+"/admin/v1/sessions"); asInt(m["total"]) != 0 || len(m["items"].([]any)) != 0 {
		t.Fatalf("还没有上报时：%v", m)
	}
	sendText(t, aa, reportJSON(t, 3,
		map[string]any{"id": 3, "kind": "ssh", "target": "10.0.0.5:22", "name": "生产库", "since": 1765350030},
		map[string]any{"id": 4, "kind": "tcp", "target": "10.0.0.6:5432", "name": "数据库", "since": 1765350020},
		map[string]any{"id": 5, "kind": "tcp", "target": "10.0.0.7:80", "name": "测试机", "since": 1765350010}))
	sendText(t, ba, reportJSON(t, 1,
		map[string]any{"id": 1, "kind": "ssh", "target": "192.168.1.9:22", "name": "Bob 的机器", "since": 1765350040}))
	eventually(t, "四个会话", func() bool { return len(s.Sessions()) == 4 })
	var aliceRelay string
	for _, r := range s.Relays() {
		if r.User == "alice@example.com" {
			aliceRelay = r.ID
		}
	}

	m := aget(t, adminURL+"/admin/v1/sessions")
	all := items(m)
	if asInt(m["total"]) != 4 || len(all) != 4 {
		t.Fatalf("全部：%v", m)
	}
	// 从新到旧。
	if all[0]["name"] != "Bob 的机器" || all[1]["name"] != "生产库" || all[3]["name"] != "测试机" {
		t.Fatalf("顺序不对：%v", all)
	}
	it := all[1]
	if it["id"] != aliceRelay+".3" || it["relay"] != aliceRelay || it["user"] != "alice@example.com" || it["node"] != "n-aaaa1111" ||
		it["source"] == "" || it["kind"] != "ssh" || it["target"] != "10.0.0.5:22" || it["name"] != "生产库" ||
		!strings.HasPrefix(it["since"].(string), "20") {
		t.Fatalf("一项的字段：%v", it)
	}

	q := func(query string) map[string]any { return aget(t, adminURL+"/admin/v1/sessions?"+query) }
	if m := q("user=alice@example.com&kind=tcp"); asInt(m["total"]) != 2 || items(m)[0]["user"] != "alice@example.com" || items(m)[0]["kind"] != "tcp" || items(m)[1]["kind"] != "tcp" {
		t.Fatalf("按用户和种类：%v", m)
	}
	if m := q("q=" + url.QueryEscape("生产")); asInt(m["total"]) != 1 || items(m)[0]["name"] != "生产库" {
		t.Fatalf("按名称搜索：%v", m)
	}
	if m := q("q=192.168"); asInt(m["total"]) != 1 || items(m)[0]["user"] != "bob@example.com" {
		t.Fatalf("按目标搜索：%v", m)
	}
	if m := q("q=ALICE"); asInt(m["total"]) != 3 {
		t.Fatalf("按用户搜索：%v", m)
	}
	if m := q("node=n-bbbb2222"); asInt(m["total"]) != 1 {
		t.Fatalf("按节点：%v", m)
	}
	if m := q("limit=1&offset=1"); asInt(m["total"]) != 4 || len(items(m)) != 1 || items(m)[0]["name"] != "生产库" {
		t.Fatalf("分页：%v", m)
	}
	for _, bad := range []string{"user=not-an-email", "kind=quantum", "limit=-1", "offset=x"} {
		if code, body, _ := adminCall(t, "GET", adminURL+"/admin/v1/sessions?"+bad, adminTok); code != 400 || body["code"] != "BAD_REQUEST" {
			t.Errorf("%s 应是 400：%d %v", bad, code, body)
		}
	}
	if code, _, _ := adminCall(t, "GET", adminURL+"/admin/v1/sessions", ""); code != 401 {
		t.Fatalf("不带管理令牌应是 401：%d", code)
	}
}

// 『概览和中转列表里的会话数』
func TestAdminSessionCounts(t *testing.T) {
	s, relayURL, adminURL := adminStart(t, Config{VaultUpstream: "tcp://" + echoUpstream(t)})
	alice := addUser(t, s, "alice@example.com")
	ac := online(t, relayURL, alice, "n-aaaa1111")
	a1, _ := pairAs(t, relayURL, alice, "n-aaaa1111", ac)
	a2, _ := pairAs(t, relayURL, alice, "n-aaaa1111", ac)
	a3, _ := pairAs(t, relayURL, alice, "n-aaaa1111", ac)
	pairAs(t, relayURL, alice, "n-aaaa1111", ac) // 没有报过
	// 一条还在配对的、一条保险库中转：都不算在 reporting 和 silent 里。
	ws(t, relayURL+"/v1/connect?node=n-aaaa1111", hdr(alice, "1", ""))
	ws(t, relayURL+"/v1/vault/pipe", hdr(alice, "1", ""))

	sendText(t, a1, reportJSON(t, 2, map[string]any{"id": 1}, map[string]any{"id": 2}))
	sendText(t, a2, reportJSON(t, 0))
	var many []map[string]any
	for i := 1; i <= 200; i++ {
		many = append(many, map[string]any{"id": i, "kind": "tcp"})
	}
	sendText(t, a3, reportJSON(t, 250, many...))
	eventually(t, "三条中转都记下了", func() bool { return len(s.Sessions()) == 202 })
	eventually(t, "六条中转都在", func() bool { return len(s.Relays()) == 6 })

	ov := aget(t, adminURL+"/admin/v1/overview")["sessions"].(map[string]any)
	if asInt(ov["active"]) != 252 || asInt(ov["reporting"]) != 3 || asInt(ov["silent"]) != 1 {
		t.Fatalf("概览的会话数：%v", ov)
	}
	if m := aget(t, adminURL+"/admin/v1/sessions?limit=1"); asInt(m["total"]) != 202 {
		t.Fatalf("会话列表的 total 数的是列出来的项：%v", m["total"])
	}

	counts := map[string]int{}
	for _, rl := range items(aget(t, adminURL+"/admin/v1/relays")) {
		v, has := rl["sessions"]
		switch {
		case !has:
			t.Fatalf("中转里没有 sessions 字段：%v", rl)
		case v == nil:
			counts[rl["kind"].(string)+"/"+rl["state"].(string)+"/null"]++
		default:
			counts[itoa(asInt(v))]++
		}
	}
	// 报过 0 个的是 0，没有报过的是 null。
	want := map[string]int{"2": 1, "0": 1, "250": 1, "tunnel/active/null": 1, "tunnel/pairing/null": 1, "vault/active/null": 1}
	for k, n := range want {
		if counts[k] != n {
			t.Fatalf("中转的 sessions：%v，应为 %v", counts, want)
		}
	}
}

// 『断开一个会话』
func TestAdminCloseSession(t *testing.T) {
	s, relayURL, adminURL := adminStart(t, Config{})
	s.sessionCloseWait = 400 * time.Millisecond
	alice := addUser(t, s, "alice@example.com")
	ac := online(t, relayURL, alice, "n-aaaa1111")
	relayOf := func(c *websocket.Conn, ids ...int) string {
		t.Helper()
		var its []map[string]any
		for _, id := range ids {
			its = append(its, map[string]any{"id": id, "kind": "ssh"})
		}
		known := map[string]bool{}
		for _, r := range s.Relays() {
			if r.Sessions != nil {
				known[r.ID] = true
			}
		}
		sendText(t, c, reportJSON(t, len(ids), its...))
		var id string
		eventually(t, "记下上报", func() bool {
			for _, r := range s.Relays() {
				if r.Sessions != nil && !known[r.ID] {
					id = r.ID
					return true
				}
			}
			return false
		})
		return id
	}
	a, ab := pairAs(t, relayURL, alice, "n-aaaa1111", ac)
	aID := relayOf(a, 3, 4)
	b, bb := pairAs(t, relayURL, alice, "n-aaaa1111", ac)
	bID := relayOf(b, 1)

	// 不存在的、写法不对的。
	for _, id := range []string{"ffffffffffffffff.1", "not-an-id", aID + ".9"} {
		if code, body, _ := adminCall(t, "POST", adminURL+"/admin/v1/sessions/"+id+"/close", adminTok); code != 404 || body["code"] != "NOT_FOUND" {
			t.Fatalf("%s：%d %v", id, code, body)
		}
	}

	// B 的 Agent 照做。
	go func() {
		readFrame(t, b)
		sendText(t, b, reportJSON(t, 0))
	}()
	code, body, _ := adminCall(t, "POST", adminURL+"/admin/v1/sessions/"+bID+".1/close", adminTok)
	if code != 200 || body["closed"] != true || body["relayClosed"] != false || body["auditSaved"] != true {
		t.Fatalf("照做时：%d %v", code, body)
	}
	if m := aget(t, adminURL+"/admin/v1/sessions"); asInt(m["total"]) != 2 {
		t.Fatalf("B 的会话应当没有了、A 的两个还在：%v", m)
	}

	// A 的 Agent 不理会：到时关闭整条中转，B 和控制连接不受影响。
	began := time.Now()
	code, body, _ = adminCall(t, "POST", adminURL+"/admin/v1/sessions/"+aID+".3/close", adminTok)
	if code != 200 || body["closed"] != true || body["relayClosed"] != true || time.Since(began) < 400*time.Millisecond {
		t.Fatalf("不照做时：%d %v（%v）", code, body, time.Since(began))
	}
	if !closedWithin(a, 2*time.Second) || !closedWithin(ab, 2*time.Second) {
		t.Fatal("A 的两端没有被断开")
	}
	eventually(t, "A 从中转列表里消失", func() bool {
		rs := s.Relays()
		return len(rs) == 1 && rs[0].ID == bID
	})
	send(t, b, bb, 10)
	if got := nodeIDs(t, relayURL, alice); len(got) != 1 {
		t.Fatalf("控制连接不该断：%v", got)
	}
}

// 『断开会话的审计与限速』
func TestAdminCloseSessionAudit(t *testing.T) {
	dir := t.TempDir()
	auditPath := filepath.Join(dir, "admin-audit.log")
	s, relayURL, adminURL := adminStart(t, Config{AuditPath: auditPath})
	s.sessionCloseWait = 200 * time.Millisecond
	alice := addUser(t, s, "alice@example.com")
	ac := online(t, relayURL, alice, "n-aaaa1111")
	a, _ := pairAs(t, relayURL, alice, "n-aaaa1111", ac)
	sendText(t, a, reportJSON(t, 1, map[string]any{"id": 3, "kind": "ssh", "target": "10.0.0.5:22", "name": "生产库"}))
	eventually(t, "记下上报", func() bool { return len(s.Sessions()) == 1 })
	rid := s.Relays()[0].ID
	admin := EncodeUser("admin@example.com")

	// 照做：一条 session.close。
	go func() {
		readFrame(t, a)
		sendText(t, a, reportJSON(t, 1, map[string]any{"id": 4, "kind": "ssh", "target": "10.0.0.5:22", "name": "生产库"}))
	}()
	if code, _, raw := adminCall(t, "POST", adminURL+"/admin/v1/sessions/"+rid+".3/close", adminTok, HeaderUser, admin); code != 200 {
		t.Fatalf("%d %s", code, raw)
	}
	first := items(aget(t, adminURL+"/admin/v1/audit"))[0]
	if first["action"] != "session.close" || first["target"] != rid+".3" || first["result"] != "ok" || first["claimedBy"] != "admin@example.com" || first["source"] == "" {
		t.Fatalf("审计的第一条：%v", first)
	}

	// 不照做：session.close 之外另有一条 relay.close。
	if code, body, _ := adminCall(t, "POST", adminURL+"/admin/v1/sessions/"+rid+".4/close", adminTok, HeaderUser, admin); code != 200 || body["relayClosed"] != true {
		t.Fatalf("%d %v", code, body)
	}
	recent := items(aget(t, adminURL+"/admin/v1/audit"))
	got := map[string]string{}
	for _, e := range recent[:2] {
		got[e["action"].(string)] = e["target"].(string) + "/" + e["result"].(string) + "/" + e["claimedBy"].(string)
	}
	if got["session.close"] != rid+".4/ok/admin@example.com" || got["relay.close"] != rid+"/ok/admin@example.com" {
		t.Fatalf("连带关闭中转时的两条：%v", recent[:2])
	}

	// 找不到的、写法不对的。
	adminCall(t, "POST", adminURL+"/admin/v1/sessions/ffffffffffffffff.1/close", adminTok)
	if e := items(aget(t, adminURL+"/admin/v1/audit"))[0]; e["action"] != "session.close" || e["target"] != "ffffffffffffffff.1" || e["result"] != "not_found" {
		t.Fatalf("找不到的：%v", e)
	}
	adminCall(t, "POST", adminURL+"/admin/v1/sessions/tok-pasted-by-mistake/close", adminTok)
	if e := items(aget(t, adminURL+"/admin/v1/audit"))[0]; e["action"] != "session.close" || e["target"] != "<invalid>" || e["result"] != "not_found" {
		t.Fatalf("写法不对的：%v", e)
	}

	// 目标和名称不进审计。
	file, _ := os.ReadFile(auditPath)
	_, _, listed := adminCall(t, "GET", adminURL+"/admin/v1/audit", adminTok)
	for what, text := range map[string]string{"admin-audit.log": string(file), "GET /admin/v1/audit": listed} {
		if text == "" || strings.Contains(text, "10.0.0.5") || strings.Contains(text, "生产库") || strings.Contains(text, "tok-pasted") {
			t.Errorf("%s 里有不该有的内容:\n%s", what, text)
		}
	}
}

func TestAdminCloseSessionRateLimited(t *testing.T) {
	_, _, adminURL := adminStart(t, Config{AdminOpBurst: 5})
	before := asInt(aget(t, adminURL+"/admin/v1/audit")["total"])
	var notFound, limited int
	for i := 0; i < 20; i++ {
		switch code, body, _ := adminCall(t, "POST", adminURL+"/admin/v1/sessions/ffffffffffffffff.1/close", adminTok); {
		case code == 404:
			notFound++
		case code == 429 && body["code"] == "RATE_LIMITED":
			limited++
		}
	}
	if notFound < 5 || notFound > 8 || limited != 20-notFound {
		t.Fatalf("404 有 %d 个，429 有 %d 个", notFound, limited)
	}
	if after := asInt(aget(t, adminURL+"/admin/v1/audit")["total"]); after-before != notFound {
		t.Fatalf("被限制的请求不该记审计：多了 %d 条，执行了 %d 个", after-before, notFound)
	}
}
