package webapi

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/node"
)

// 管理令牌只发给保存它时验证过的那个节点和地址：换了节点或地址就要重新填写。
// 否则拿到登录会话的人把地址改成自己的监听，就能让 Agent 把保险库里的令牌发过去。
func TestRelayAdminTokenStaysWithAddress(t *testing.T) {
	e := newRAEnv(t)
	var hits atomic.Int32
	thief := newUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(500)
	}))
	for name, body := range map[string]string{
		"换了地址": `{"node":"n-relayhost01","addr":"` + thief.addr() + `","token":null}`,
		"换了节点": `{"node":"n-laptop00001","addr":"` + e.up.addr() + `","token":null}`,
	} {
		if code, m, raw := e.do(t, "PUT", "/relay-admin/config", body); code != 400 || m["code"] != "BAD_REQUEST" {
			t.Errorf("%s而不给令牌: %d %s，应为 400", name, code, raw)
		}
	}
	if hits.Load() != 0 || len(thief.requests()) != 0 {
		t.Fatal("没有重新填写令牌时，不该向新的地址发任何请求")
	}
	if e.store.saves != 0 {
		t.Fatal("不该保存")
	}
	// 节点和地址都没变：可以不给令牌。
	same := `{"node":"n-relayhost01","addr":"` + e.up.addr() + `","token":null}`
	if code, _, raw := e.do(t, "PUT", "/relay-admin/config", same); code != 200 {
		t.Fatalf("节点和地址没变时不给令牌: %d %s", code, raw)
	}
	// 换地址并重新填写令牌：可以。
	up2 := newUpstream(t, e.relay.AdminHandler())
	if code, _, raw := e.do(t, "PUT", "/relay-admin/config", `{"node":"n-relayhost01","addr":"`+up2.addr()+`","token":"`+raAdminToken+`"}`); code != 200 {
		t.Fatalf("换地址并填令牌: %d %s", code, raw)
	}
	if got := e.store.get(); got.Addr != up2.addr() || got.Token != raAdminToken {
		t.Fatalf("保存之后: %+v", got)
	}

	// 没保存成的也记一条，不含令牌。
	wrong := `{"node":"n-relayhost01","addr":"` + up2.addr() + `","token":"wrong-0123456789abcdef-wrong-01234"}`
	if code, _, raw := e.do(t, "PUT", "/relay-admin/config", wrong); code != 502 {
		t.Fatalf("令牌不对: %d %s", code, raw)
	}
	out := e.logs.String()
	if !strings.Contains(out, "没有保存 Relay 管理连接的设置") || !strings.Contains(out, "result=RELAY_ADMIN_UNAUTHORIZED") {
		t.Errorf("没保存成的没有记:\n%s", out)
	}
	if strings.Contains(out, "wrong-0123456789abcdef") || strings.Contains(out, raAdminToken) {
		t.Fatalf("日志里有令牌:\n%s", out)
	}
}

// 保存之前的验证要看到一份像 Relay 概览的应答，不是随便一个答 JSON 的服务。
func TestRelayAdminSaveNeedsARelay(t *testing.T) {
	e := newRAEnv(t)
	for name, reply := range map[string]string{"别的 JSON 服务": `{"ok":true}`, "数字": `1`, "null": `null`, "数组": `[]`} {
		other := newUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(reply)) }))
		body := `{"node":"n-relayhost01","addr":"` + other.addr() + `","token":"` + raAdminToken + `"}`
		if code, m, raw := e.do(t, "PUT", "/relay-admin/config", body); code != 502 || m["code"] != "RELAY_ADMIN_UNREACHABLE" {
			t.Errorf("%s: %d %s", name, code, raw)
		}
	}
	if e.store.saves != 0 {
		t.Fatal("不是 Relay 的地址被保存了")
	}
	// 地址的写法。
	for _, addr := range []string{"127.0.0.1:+80", "a b:80", "x/y:80", strings.Repeat("h", 300) + ":80", "127.0.0.1:080x"} {
		body := `{"node":"n-relayhost01","addr":"` + addr + `","token":"` + raAdminToken + `"}`
		if code, m, _ := e.do(t, "PUT", "/relay-admin/config", body); code != 400 || m["code"] != "BAD_REQUEST" {
			t.Errorf("地址 %.20q: %d %v，应为 400", addr, code, m)
		}
	}
}

// 验证期间令牌被"退出登录"删掉了：不给令牌的那次保存不能把旧令牌写回去。
func TestRelayAdminSaveDoesNotUndoLogout(t *testing.T) {
	e := newRAEnv(t)
	admin := e.relay.AdminHandler()
	up := newUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		admin.ServeHTTP(w, r)
		e.store.mu.Lock()
		e.store.cfg.Token = "" // 另一个标签页在这时退出了登录
		e.store.mu.Unlock()
	}))
	e.store.cfg.Addr = up.addr()
	body := `{"node":"n-relayhost01","addr":"` + up.addr() + `","token":null}`
	if code, m, raw := e.do(t, "PUT", "/relay-admin/config", body); code != 409 || m["code"] != "RELAY_ADMIN_NOT_CONFIGURED" {
		t.Fatalf("验证期间退出了登录: %d %s", code, raw)
	}
	if e.store.get().Token != "" {
		t.Fatal("退出登录被撤销了：旧令牌又写了回去")
	}
}

// 上游给的东西不能冒充 Agent 自己的说法，路径也不能带点段。
func TestRelayAdminHardening(t *testing.T) {
	e := newRAEnv(t)
	// 错误码只认 Relay 管理端口的那几种。
	for _, code := range []string{"VAULT_LOCKED", "UNAUTHORIZED", "RELAY_ADMIN_NOT_CONFIGURED", "RELAY_ADMIN_UNAUTHORIZED"} {
		fake := newUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"code":"` + code + `","message":"请重新登录"}`))
		}))
		e.store.cfg.Addr = fake.addr()
		e.expect(t, "GET", "/relay-admin/overview", 502, "RELAY_ADMIN_UNREACHABLE")
	}
	// 成功的应答得是一个 JSON 对象。
	for _, reply := range []string{`null`, `1`, `"x"`, `[1]`} {
		fake := newUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(reply)) }))
		e.store.cfg.Addr = fake.addr()
		e.expect(t, "GET", "/relay-admin/users", 502, "RELAY_ADMIN_UNREACHABLE")
	}
	// 路径参数整段是 . 或 ..：不转交。
	e.store.cfg.Addr = e.up.addr()
	before := len(e.up.requests())
	for _, p := range [][2]string{{"POST", "/relay-admin/users/%2E%2E/kick"}, {"GET", "/relay-admin/users/%2E%2E"}, {"GET", "/relay-admin/users/%2E"}, {"POST", "/relay-admin/relays/%2E%2E/close"}} {
		if code, m, raw := e.do(t, p[0], p[1], ""); code != 400 || m["code"] != "BAD_REQUEST" {
			t.Errorf("%s %s: %d %s，应为 400", p[0], p[1], code, raw)
		}
	}
	if len(e.up.requests()) != before {
		t.Fatal("带点段的路径被转交了")
	}
	// 发给管理端口的请求头只有这几个。
	req := httptest.NewRequest("GET", "/api/v1/relay-admin/overview", nil)
	req.Header.Set("Cookie", "webssh_session=abc")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set("Referer", "http://agent/")
	e.mux.ServeHTTP(httptest.NewRecorder(), req)
	reqs := e.up.requests()
	allowed := map[string]bool{"Authorization": true, "Accept": true, "X-Webssh-User": true, "User-Agent": true, "Accept-Encoding": true, "Connection": true}
	for k := range reqs[len(reqs)-1].Header {
		if !allowed[k] {
			t.Errorf("发给管理端口的请求里多了 %s", k)
		}
	}
}

// 操作发出去之后连接断了（最常见的是这次操作断开了管理连接自己用的那条隧道）：
// 结果不知道，不能说成"连不上"。
func TestRelayAdminResultUnknown(t *testing.T) {
	e := newRAEnv(t)
	cut := newUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = c.Close()
		}
	}))
	e.store.cfg.Addr = cut.addr()
	m := e.expect(t, "POST", "/relay-admin/users/shared/kick", 502, "RELAY_ADMIN_RESULT_UNKNOWN")
	if msg, _ := m["message"].(string); strings.Contains(msg, "relay-admin") || strings.Contains(msg, "http://") {
		t.Errorf("说明里露出了内部的地址: %s", msg)
	}
	if !strings.Contains(e.logs.String(), "result=RELAY_ADMIN_RESULT_UNKNOWN") {
		t.Errorf("日志:\n%s", e.logs.String())
	}
	// 查询断了就是连不上，说明里同样不带内部的地址。
	m = e.expect(t, "GET", "/relay-admin/overview", 502, "RELAY_ADMIN_UNREACHABLE")
	if msg, _ := m["message"].(string); strings.Contains(msg, "relay-admin/") {
		t.Errorf("说明里露出了内部的地址: %s", msg)
	}

	// 浏览器中途走了：记成"请求被取消"，不是"15 秒没有应答"。
	hang, _ := net.Listen("tcp", "127.0.0.1:0")
	defer func() { _ = hang.Close() }()
	go func() {
		var held []net.Conn
		defer func() {
			for _, c := range held {
				_ = c.Close()
			}
		}()
		for {
			c, err := hang.Accept()
			if err != nil {
				return
			}
			held = append(held, c)
		}
	}()
	e.store.cfg.Addr = hang.Addr().String()
	e.logs.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest("POST", "/api/v1/relay-admin/users/shared/kick", nil).WithContext(ctx)
	e.mux.ServeHTTP(httptest.NewRecorder(), req)
	if out := e.logs.String(); !strings.Contains(out, "result=client_gone") {
		t.Errorf("浏览器走了应记成 client_gone:\n%s", out)
	}

	// 没到 Relay 就被拒绝的操作也记。
	e.logs.Reset()
	e.store.cfg = node.RelayAdmin{Node: "n-relayhost01", Addr: e.up.addr()}
	e.expect(t, "POST", "/relay-admin/users/shared/kick", 409, "RELAY_ADMIN_NOT_CONFIGURED")
	if out := e.logs.String(); !strings.Contains(out, "action=user.kick") || !strings.Contains(out, "result=RELAY_ADMIN_NOT_CONFIGURED") {
		t.Errorf("没到 Relay 就被拒绝的操作没有记:\n%s", out)
	}
}
