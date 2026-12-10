package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/xuebkgithub/webssh/internal/relay"
)

// raTunnel 在 e 的 Relay 上建一条已配对的中转，返回发起端的连接。发起端报了给定的会话。
func raTunnel(t *testing.T, e *raEnv, items ...map[string]any) (initiator *websocket.Conn, relayID string) {
	t.Helper()
	hs := httptest.NewServer(e.relay.Handler())
	t.Cleanup(hs.Close)
	base := "ws" + strings.TrimPrefix(hs.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dial := func(path, nodeID string) *websocket.Conn {
		t.Helper()
		h := http.Header{}
		h.Set("Authorization", "Bearer "+raRelayToken)
		h.Set(relay.HeaderProto, "1")
		if nodeID != "" {
			h.Set(relay.HeaderNode, nodeID)
		}
		c, _, err := websocket.Dial(ctx, base+path, &websocket.DialOptions{HTTPHeader: h})
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		t.Cleanup(func() { _ = c.CloseNow() })
		return c
	}
	control := dial("/v1/control", "n-exit0000001")
	ch := make(chan *websocket.Conn, 1)
	go func() { ch <- dial("/v1/connect?node=n-exit0000001", "") }()
	for {
		_, data, err := control.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["t"] == "incoming" {
			dial("/v1/accept?conn="+m["conn"].(string), "n-exit0000001")
			break
		}
	}
	initiator = <-ch
	report, _ := json.Marshal(map[string]any{"t": "sessions", "v": 1, "total": len(items), "items": items})
	if err := initiator.Write(ctx, websocket.MessageText, report); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Relay 记下上报", func() bool {
		for _, r := range e.relay.Relays() {
			if r.Sessions != nil {
				relayID = r.ID
				return true
			}
		}
		return false
	})
	return initiator, relayID
}

// 『Agent 转交会话请求』『断开会话的本机记录』
func TestRelayAdminSessions(t *testing.T) {
	e := newRAEnv(t)
	// 路由是固定的十一个，加上设置的三个。
	if len(e.auth) != 14 {
		t.Fatalf("登记了 %d 条路由，应为 14：%v", len(e.auth), e.auth)
	}
	for pattern, auth := range e.auth {
		if !auth {
			t.Errorf("%s 没有要求登录", pattern)
		}
	}
	a, rid := raTunnel(t, e,
		map[string]any{"id": 3, "kind": "ssh", "target": "10.0.0.5:22", "name": "生产库"},
		map[string]any{"id": 4, "kind": "tcp", "target": "10.0.0.6:5432", "name": "数据库"})

	// 查询：参数原样转交，不记日志。
	m := e.expect(t, "GET", "/relay-admin/sessions?kind=ssh", 200, "")
	items := m["items"].([]any)
	if m["total"] != 1.0 || items[0].(map[string]any)["id"] != rid+".3" || items[0].(map[string]any)["name"] != "生产库" {
		t.Fatalf("转交的会话列表：%v", m)
	}
	last := e.up.requests()[len(e.up.requests())-1]
	if last.Method != "GET" || last.URL.Path != "/admin/v1/sessions" || last.URL.RawQuery != "kind=ssh" || last.Header.Get("Authorization") != "Bearer "+raAdminToken {
		t.Fatalf("发给管理端口的请求：%s %s?%s", last.Method, last.URL.Path, last.URL.RawQuery)
	}
	if e.logs.String() != "" {
		t.Fatalf("查询被记了日志:\n%s", e.logs.String())
	}

	// 断开：那台 Agent 照做。
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, _, err := a.Read(ctx); err != nil {
			return
		}
		left, _ := json.Marshal(map[string]any{"t": "sessions", "v": 1, "total": 1, "items": []map[string]any{{"id": 4, "kind": "tcp"}}})
		_ = a.Write(ctx, websocket.MessageText, left)
	}()
	m = e.expect(t, "POST", "/relay-admin/sessions/"+rid+".3/close", 200, "")
	if m["closed"] != true || m["relayClosed"] != false {
		t.Fatalf("照做时的应答：%v", m)
	}
	last = e.up.requests()[len(e.up.requests())-1]
	if last.Method != "POST" || last.URL.Path != "/admin/v1/sessions/"+rid+".3/close" {
		t.Fatalf("发给管理端口的请求：%s %s", last.Method, last.URL.Path)
	}
	audit := e.expect(t, "GET", "/relay-admin/audit", 200, "")["items"].([]any)[0].(map[string]any)
	if audit["action"] != "session.close" || audit["claimedBy"] != "admin@example.com" {
		t.Fatalf("Relay 的审计：%v", audit)
	}
	out := e.logs.String()
	for _, want := range []string{"action=session.close", "target=" + rid + ".3", "result=ok", "relayClosed=false"} {
		if !strings.Contains(out, want) {
			t.Errorf("连接日志里没有 %s:\n%s", want, out)
		}
	}

	// 断开：那台 Agent 不理会。要等到 Relay 有结果（5 秒多一点）才应答，不是超时的错误。
	began := time.Now()
	m = e.expect(t, "POST", "/relay-admin/sessions/"+rid+".4/close", 200, "")
	if took := time.Since(began); m["relayClosed"] != true || took < 5*time.Second || took > 7*time.Second {
		t.Fatalf("不照做时：%v，用了 %v", m, took)
	}
	if out := e.logs.String(); !strings.Contains(out, "target="+rid+".4") || !strings.Contains(out, "relayClosed=true") {
		t.Errorf("连带关闭中转没有写进连接日志:\n%s", out)
	}

	// 不存在的会话：404，也记。
	e.expect(t, "POST", "/relay-admin/sessions/ffffffffffffffff.1/close", 404, "NOT_FOUND")
	if out := e.logs.String(); !strings.Contains(out, "target=ffffffffffffffff.1") || !strings.Contains(out, "result=NOT_FOUND") {
		t.Errorf("失败的断开没有记:\n%s", out)
	}
	if n := strings.Count(e.logs.String(), "action=session.close"); n != 3 {
		t.Errorf("3 次断开记了 %d 条", n)
	}

	// 编号整段是 . 或 .. 的不转交；别的方法也不转交。
	before := len(e.up.requests())
	e.expect(t, "POST", "/relay-admin/sessions/%2E%2E/close", 400, "BAD_REQUEST")
	e.expect(t, "POST", "/relay-admin/sessions/%2E/close", 400, "BAD_REQUEST")
	for _, c := range [][2]string{{"DELETE", "/relay-admin/sessions/" + rid + ".4"}, {"POST", "/relay-admin/sessions"},
		{"GET", "/relay-admin/sessions/" + rid + ".4/close"}, {"GET", "/relay-admin/sessions/" + rid + ".4"}} {
		if code, _, _ := e.do(t, c[0], c[1], ""); code >= 200 && code < 300 {
			t.Errorf("%s %s 不该成功：%d", c[0], c[1], code)
		}
	}
	if after := len(e.up.requests()); after != before {
		t.Fatalf("不该转交的请求被转交了 %d 个", after-before)
	}

	// 没有登录：401，不到管理端口。
	e.loggedIn = false
	e.expect(t, "GET", "/relay-admin/sessions", 401, "UNAUTHORIZED")
	e.expect(t, "POST", "/relay-admin/sessions/"+rid+".4/close", 401, "UNAUTHORIZED")
	if after := len(e.up.requests()); after != before {
		t.Fatal("没有登录的请求到了管理端口")
	}
}
