package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/sshx"
	"github.com/xuebkgithub/webssh/internal/sshx/sshtest"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

type harness struct {
	t    *testing.T
	api  *Server
	ts   *httptest.Server
	http *http.Client
}

func newHarness(t *testing.T) *harness { return newHarnessWithLogs(t, nil) }

// newHarnessWithLogs 和 newHarness 一样，日志写进 logs（为 nil 时丢弃）。
func newHarnessWithLogs(t *testing.T, logs *logx.Store) *harness {
	t.Helper()
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if logs != nil {
		log = logs.Logger()
	}
	api := New(cfg, nil, log)
	api.Version = "test"
	api.Logs = logs
	ts := httptest.NewServer(api.Handler())
	t.Cleanup(func() { ts.Close(); api.Close() })
	jar, _ := cookiejar.New(nil)
	return &harness{t: t, api: api, ts: ts, http: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
}

// do 发请求并解析 JSON 响应。headers 可覆盖默认请求头。
func (h *harness) do(method, path string, body any, headers ...string) (int, map[string]any) {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, h.ts.URL+"/api/v1"+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Origin", h.ts.URL)
	for i := 0; i+1 < len(headers); i += 2 {
		if headers[i] == "Host" {
			req.Host = headers[i+1]
		} else if headers[i+1] == "" {
			req.Header.Del(headers[i])
		} else {
			req.Header.Set(headers[i], headers[i+1])
		}
	}
	resp, err := h.http.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (h *harness) must(method, path string, body any) map[string]any {
	h.t.Helper()
	status, out := h.do(method, path, body)
	if status/100 != 2 {
		h.t.Fatalf("%s %s => %d %v", method, path, status, out)
	}
	return out
}

func (h *harness) expect(method, path string, body any, status int, code string) map[string]any {
	h.t.Helper()
	got, out := h.do(method, path, body)
	if got != status || out["code"] != code {
		h.t.Fatalf("%s %s => %d %v，期望 %d %s", method, path, got, out, status, code)
	}
	return out
}

func (h *harness) cookieHeader() http.Header {
	u, _ := url.Parse(h.ts.URL)
	hd := http.Header{"Origin": {h.ts.URL}}
	for _, c := range h.http.Jar.Cookies(u) {
		hd.Add("Cookie", c.Name+"="+c.Value)
	}
	return hd
}

func (h *harness) stream(id string) *websocket.Conn {
	h.t.Helper()
	c, _, err := websocket.Dial(context.Background(), strings.Replace(h.ts.URL, "http", "ws", 1)+"/api/v1/sessions/"+id+"/stream",
		&websocket.DialOptions{HTTPHeader: h.cookieHeader()})
	if err != nil {
		h.t.Fatalf("附着失败: %v", err)
	}
	return c
}

// readUntil 读终端输出直到包含 want；返回期间收到的全部输出和 JSON 消息。
func readUntil(t *testing.T, c *websocket.Conn, want string) (string, []map[string]any) {
	t.Helper()
	return readUntilWithin(t, c, want, 5*time.Second)
}

func readUntilWithin(t *testing.T, c *websocket.Conn, want string, limit time.Duration) (string, []map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	var out strings.Builder
	var msgs []map[string]any
	for !strings.Contains(out.String(), want) {
		typ, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("等待 %q 时连接结束: %v（已收到 %q，消息 %v）", want, err, out.String(), msgs)
		}
		if typ == websocket.MessageBinary {
			if data[0] != 0x00 {
				t.Fatalf("输出帧首字节应为 0x00")
			}
			out.Write(data[1:])
		} else {
			var m map[string]any
			json.Unmarshal(data, &m)
			msgs = append(msgs, m)
		}
	}
	return out.String(), msgs
}

func send(t *testing.T, c *websocket.Conn, text string) {
	t.Helper()
	if err := c.Write(context.Background(), websocket.MessageBinary, append([]byte{0x01}, text...)); err != nil {
		t.Fatal(err)
	}
}

func TestEndToEnd(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 主密码"
	email := vaulttest.Register(t, base, password)
	sshd := sshtest.Start(t, "host-pw", nil)
	host, port, _ := strings.Cut(sshd.Addr, ":")
	h := newHarness(t)

	// 未配置、未登录。
	st := h.must("GET", "/status", nil)
	if st["configured"] != false || st["authenticated"] != false {
		t.Fatalf("%v", st)
	}
	h.expect("GET", "/assets", nil, 401, "UNAUTHORIZED")
	h.expect("POST", "/setup", map[string]any{"serverUrl": "ftp://x", "email": email}, 400, "BAD_REQUEST")
	h.expect("POST", "/setup", map[string]any{"serverUrl": "http://127.0.0.1:1", "email": email}, 503, "VAULT_UNREACHABLE")
	h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
	// 配置完成后，未登录不能再改。
	h.expect("POST", "/setup", map[string]any{"serverUrl": base, "email": email}, 401, "UNAUTHORIZED")

	// A09：错误主密码，等待时间逐次变长。
	first := h.expect("POST", "/login", map[string]any{"password": "wrong"}, 401, "LOGIN_FAILED")
	h.expect("POST", "/login", map[string]any{"password": password}, 429, "LOGIN_THROTTLED")
	time.Sleep(1100 * time.Millisecond)
	second := h.expect("POST", "/login", map[string]any{"password": "wrong"}, 401, "LOGIN_FAILED")
	if first["retryAfter"].(float64) != 1 || second["retryAfter"].(float64) != 2 {
		t.Fatalf("退避时间应为 1 秒、2 秒，得到 %v、%v", first["retryAfter"], second["retryAfter"])
	}
	time.Sleep(2100 * time.Millisecond)
	h.must("POST", "/login", map[string]any{"password": password})
	st = h.must("GET", "/status", nil)
	if st["unlocked"] != true || st["online"] != true || st["authenticated"] != true || st["email"] != email {
		t.Fatalf("%v", st)
	}

	// 资产与分组。
	folder := h.must("POST", "/folders", map[string]any{"name": "测试组"})
	h.expect("POST", "/assets", map[string]any{"name": "", "host": host}, 400, "BAD_REQUEST")
	p := 0
	for _, c := range port {
		p = p*10 + int(c-'0')
	}
	created := h.must("POST", "/assets", map[string]any{"name": "测试机", "host": host, "port": p,
		"username": "u", "password": "host-pw", "folderId": folder["id"]})
	id := created["id"].(string)
	raw, _ := json.Marshal(created)
	if strings.Contains(string(raw), "host-pw") || created["hasPassword"] != true {
		t.Fatalf("响应里不应有密码明文: %s", raw)
	}
	list := h.must("GET", "/assets", nil)
	if len(list["assets"].([]any)) != 1 {
		t.Fatalf("%v", list)
	}

	// A03：首次连接返回指纹；指纹不符不放行；确认后连接并写入保险库。
	fp := ssh.FingerprintSHA256(sshd.HostKey.PublicKey())
	unknown := h.expect("POST", "/sessions", map[string]any{"assetId": id, "cols": 80, "rows": 24}, 409, "HOST_KEY_UNKNOWN")
	if unknown["fingerprint"] != fp || unknown["path"] != "direct" {
		t.Fatalf("%v", unknown)
	}
	h.expect("POST", "/sessions", map[string]any{"assetId": id, "acceptHostKey": "SHA256:nope"}, 409, "HOST_KEY_UNKNOWN")
	if sshd.AuthAttempts.Load() != 0 {
		t.Fatal("确认指纹前不应发送凭据")
	}
	res := h.must("POST", "/sessions", map[string]any{"assetId": id, "cols": 80, "rows": 24, "acceptHostKey": fp})
	sid := res["session"].(map[string]any)["id"].(string)
	list = h.must("GET", "/assets", nil)
	if got := list["assets"].([]any)[0].(map[string]any)["hostKey"]; got != sshx.FormatHostKey(sshd.HostKey.PublicKey()) {
		t.Fatalf("主机公钥没有写入保险库: %v", got)
	}

	// A01：终端可用，窗口尺寸变化生效。
	ws := h.stream(sid)
	send(t, ws, "hello\n")
	_, msgs := readUntil(t, ws, "echo:hello")
	if len(msgs) == 0 || msgs[0]["t"] != "status" || msgs[0]["path"] != "direct" {
		t.Fatalf("应先收到 status: %v", msgs)
	}
	ws.Write(context.Background(), websocket.MessageText, []byte(`{"t":"resize","cols":120,"rows":40}`))
	readUntil(t, ws, "size:120x40")

	// A06：断开后重新附着，重放之前的输出，会话还活着。
	ws.CloseNow()
	ws = h.stream(sid)
	replayed, _ := readUntil(t, ws, "size:120x40")
	if !strings.Contains(replayed, "echo:hello") {
		t.Fatalf("重放内容不完整: %q", replayed)
	}
	send(t, ws, "again\n")
	readUntil(t, ws, "echo:again")

	// 连接情况：数据流里定时有 stats 帧，带累计字节数、速率和到主机的往返时间；会话列表里也有。
	var stats map[string]any
	deadline := time.Now().Add(10 * time.Second)
	for stats == nil || stats["rttMs"] == nil {
		if time.Now().After(deadline) {
			t.Fatalf("没有等到带往返时间的 stats 帧，最后一帧: %v", stats)
		}
		rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		typ, data, err := ws.Read(rctx)
		cancel()
		if err != nil {
			t.Fatalf("等 stats 帧时连接结束: %v", err)
		}
		var m map[string]any
		if typ == websocket.MessageText && json.Unmarshal(data, &m) == nil && m["t"] == "stats" {
			stats = m
		}
	}
	if in, out := stats["bytesIn"].(float64), stats["bytesOut"].(float64); in != float64(len("hello\nagain\n")) || out <= 0 {
		t.Fatalf("累计字节数不对: %v", stats)
	}
	if stats["rttMs"].(float64) <= 0 || stats["tunnelMs"] != nil || stats["via"] != "" || stats["reconnects"] != float64(0) || stats["since"] == nil {
		t.Fatalf("直连会话的 stats 帧不对: %v", stats)
	}
	if _, ok := stats["down"].(float64); !ok {
		t.Fatalf("stats 帧里应当有速率: %v", stats)
	}
	listed := h.must("GET", "/sessions", nil)["sessions"].([]any)[0].(map[string]any)
	if listed["rttMs"] == nil || listed["bytesIn"] != stats["bytesIn"] {
		t.Fatalf("会话列表里的连接情况不对: %v", listed)
	}

	// A13 的一半：保险库锁定（模拟自动锁定）后，已开的终端继续可用，新连接要求主密码。
	h.api.v().Lock()
	send(t, ws, "after-lock\n")
	readUntil(t, ws, "echo:after-lock")
	h.expect("POST", "/sessions", map[string]any{"assetId": id}, 423, "VAULT_LOCKED")
	h.expect("GET", "/assets", nil, 423, "VAULT_LOCKED")
	h.must("POST", "/login", map[string]any{"password": password})

	// 远端退出：收到 exit 和退出码。
	send(t, ws, "exit\n")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sawExit := false
	for {
		typ, data, err := ws.Read(ctx)
		if err != nil {
			break
		}
		var m map[string]any
		if typ == websocket.MessageText && json.Unmarshal(data, &m) == nil && m["t"] == "exit" {
			sawExit = m["code"].(float64) == 7
		}
	}
	if !sawExit {
		t.Fatal("没有收到退出码为 7 的 exit 消息")
	}

	// A04：保险库里的 host_key 被改成别的值，停止连接，不发送凭据。
	other, _ := sshtest.NewKey(t)
	h.must("PATCH", "/assets/"+id, map[string]any{"hostKey": sshx.FormatHostKey(other.PublicKey())})
	before := sshd.AuthAttempts.Load()
	h.expect("POST", "/sessions", map[string]any{"assetId": id}, 409, "HOST_KEY_MISMATCH")
	if sshd.AuthAttempts.Load() != before {
		t.Fatal("公钥不一致时不应发送凭据")
	}

	// A05：密码错误，明确报错，只试一轮。
	h.must("PATCH", "/assets/"+id, map[string]any{"hostKey": sshx.FormatHostKey(sshd.HostKey.PublicKey()), "password": "bad"})
	h.expect("POST", "/sessions", map[string]any{"assetId": id}, 502, "AUTH_FAILED")

	// 改地址后已信任的公钥作废。
	upd := h.must("PATCH", "/assets/"+id, map[string]any{"host": "192.0.2.9"})
	if upd["hostKey"] != "" {
		t.Fatalf("改地址后公钥应清空: %v", upd["hostKey"])
	}

	// 设置。
	h.expect("PUT", "/settings", map[string]any{"autoLockMinutes": -1}, 400, "BAD_REQUEST")
	set := h.must("PUT", "/settings", map[string]any{"autoLockMinutes": 5, "sessionKeepMinutes": 10})
	if set["autoLockMinutes"].(float64) != 5 || set["lan"] != false {
		t.Fatalf("%v", set)
	}

	// 删除资产；显式锁定后所有浏览器会话失效。
	h.must("DELETE", "/assets/"+id, nil)
	h.must("DELETE", "/folders/"+folder["id"].(string), nil)
	h.must("POST", "/lock", nil)
	h.expect("GET", "/sessions", nil, 401, "UNAUTHORIZED")
}

// A11：恶意网页的跨站请求和 DNS 重绑定被拒绝。
func TestRequestGuards(t *testing.T) {
	h := newHarness(t)
	check := func(name string, wantStatus int, wantCode string, method, path string, body any, headers ...string) {
		t.Helper()
		status, out := h.do(method, path, body, headers...)
		if status != wantStatus || (wantCode != "" && out["code"] != wantCode) {
			t.Errorf("%s: 得到 %d %v，期望 %d %s", name, status, out, wantStatus, wantCode)
		}
	}
	login := map[string]any{"password": "x"}
	check("正常请求", 200, "", "GET", "/status", nil)
	check("伪造 Origin", 403, "FORBIDDEN_ORIGIN", "POST", "/login", login, "Origin", "http://evil.example")
	check("Origin 为 null", 403, "FORBIDDEN_ORIGIN", "POST", "/login", login, "Origin", "null")
	check("跨站 GET", 403, "FORBIDDEN_ORIGIN", "GET", "/status", nil, "Origin", "", "Sec-Fetch-Site", "cross-site")
	check("DNS 重绑定的 Host", 403, "FORBIDDEN_HOST", "GET", "/status", nil, "Host", "evil.example:8722")
	check("局域网开关关闭时用局域网 IP 访问", 403, "FORBIDDEN_HOST", "GET", "/status", nil, "Host", "192.168.1.5:8722")
	check("表单提交", 415, "BAD_REQUEST", "POST", "/login", login, "Content-Type", "text/plain")
	check("不存在的接口", 404, "NOT_FOUND", "GET", "/nope", nil)

	// 打开局域网开关后接受 IP 字面量，域名仍然拒绝。
	h.api.cfg.Update(func(c *config.Config) error { c.LAN = true; return nil })
	check("局域网 IP", 200, "", "GET", "/status", nil, "Host", "192.168.1.5:8722", "Origin", "http://192.168.1.5:8722")
	check("局域网开关打开后的域名", 403, "FORBIDDEN_HOST", "GET", "/status", nil, "Host", "evil.example:8722")

	// WebSocket 必须带一致的 Origin。
	_, resp, err := websocket.Dial(context.Background(), strings.Replace(h.ts.URL, "http", "ws", 1)+"/api/v1/sessions/x/stream",
		&websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"http://evil.example"}}})
	if err == nil || resp == nil || resp.StatusCode != 403 {
		t.Errorf("跨站 WebSocket 应被拒绝: %v", err)
	}
}

// ---- 控制端与旁观端 ----

func (h *harness) streamAs(id, client string) *websocket.Conn {
	h.t.Helper()
	u := strings.Replace(h.ts.URL, "http", "ws", 1) + "/api/v1/sessions/" + id + "/stream"
	if client != "" {
		u += "?client=" + url.QueryEscape(client)
	}
	c, _, err := websocket.Dial(context.Background(), u, &websocket.DialOptions{HTTPHeader: h.cookieHeader()})
	if err != nil {
		h.t.Fatalf("附着失败: %v", err)
	}
	return c
}

// readMsg 读到下一条类型为 typ 的 JSON 消息为止，中间的输出和其他消息丢掉。
func readMsg(t *testing.T, c *websocket.Conn, typ string) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		kind, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("等待 %q 消息时连接结束: %v", typ, err)
		}
		if kind != websocket.MessageText {
			continue
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["t"] == typ {
			return m
		}
	}
}

func sendText(t *testing.T, c *websocket.Conn, text string) {
	t.Helper()
	if err := c.Write(context.Background(), websocket.MessageText, []byte(text)); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) controlled(sid string) any {
	h.t.Helper()
	for _, s := range h.must("GET", "/sessions", nil)["sessions"].([]any) {
		if m := s.(map[string]any); m["id"] == sid {
			return m["controlled"]
		}
	}
	h.t.Fatalf("会话列表里没有 %s", sid)
	return nil
}

// TestStreamControl：一个会话同一时刻只有一个控制端，旁观端的输入和尺寸不生效，可以接管。
// 规则本身在 internal/session 里有单元测试，这里核对数据流的接线。
func TestStreamControl(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 主密码"
	email := vaulttest.Register(t, base, password)
	sshd := sshtest.Start(t, "host-pw", nil)
	host, port, _ := strings.Cut(sshd.Addr, ":")
	p, _ := strconv.Atoi(port)
	h := newHarness(t)
	h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
	h.must("POST", "/login", map[string]any{"password": password})
	asset := h.must("POST", "/assets", map[string]any{"name": "控制权", "host": host, "port": p, "username": "u", "password": "host-pw"})
	fp := ssh.FingerprintSHA256(sshd.HostKey.PublicKey())
	res := h.must("POST", "/sessions", map[string]any{"assetId": asset["id"], "cols": 120, "rows": 30, "acceptHostKey": fp})
	sid := res["session"].(map[string]any)["id"].(string)
	if h.controlled(sid) != false {
		t.Fatal("没有连接附着时不该有控制端")
	}

	// 第一个附着的是控制端，第二个是旁观端，并得知终端的尺寸。
	a := h.streamAs(sid, "tab-a")
	defer func() { _ = a.CloseNow() }()
	if st := readMsg(t, a, "status"); st["control"] != true {
		t.Fatalf("第一个附着的应是控制端: %v", st)
	}
	sendText(t, a, `{"t":"resize","cols":100,"rows":40}`)
	readUntil(t, a, "size:100x40")
	b := h.streamAs(sid, "tab-b")
	defer func() { _ = b.CloseNow() }()
	st := readMsg(t, b, "status")
	if st["control"] != false || st["controlled"] != true || st["cols"] != float64(100) || st["rows"] != float64(40) {
		t.Fatalf("第二个附着的应是旁观端，并带终端尺寸: %v", st)
	}
	if h.controlled(sid) != true {
		t.Fatal("会话列表应显示有控制端")
	}

	// 旁观端的输入和尺寸不生效；控制端的生效，旁观端看得到输出和新尺寸。
	send(t, b, "viewer\n")
	sendText(t, b, `{"t":"resize","cols":80,"rows":24}`)
	send(t, a, "one\n")
	out, _ := readUntil(t, a, "echo:one")
	if strings.Contains(out, "viewer") || strings.Contains(out, "size:80x24") {
		t.Fatalf("旁观端的输入或尺寸作用到了终端: %q", out)
	}
	readUntil(t, b, "echo:one")
	sendText(t, a, `{"t":"resize","cols":90,"rows":20}`)
	if sz := readMsg(t, b, "size"); sz["cols"] != float64(90) || sz["rows"] != float64(20) {
		t.Fatalf("旁观端应收到新尺寸: %v", sz)
	}

	// 接管：双方各收到一条 control，输入换了一边。
	sendText(t, b, `{"t":"take"}`)
	if c := readMsg(t, b, "control"); c["you"] != true || c["held"] != true {
		t.Fatalf("%v", c)
	}
	if c := readMsg(t, a, "control"); c["you"] != false || c["held"] != true {
		t.Fatalf("%v", c)
	}
	send(t, a, "stale\n")
	send(t, b, "two\n")
	out, _ = readUntil(t, b, "echo:two")
	if strings.Contains(out, "stale") {
		t.Fatalf("原控制端的输入不该再生效: %q", out)
	}

	// 控制端断开：没有控制端，旁观端得到通知；它接管后恢复。
	_ = b.CloseNow()
	if c := readMsg(t, a, "control"); c["you"] != false || c["held"] != false {
		t.Fatalf("%v", c)
	}
	if h.controlled(sid) != false {
		t.Fatal("控制端断开后会话列表应显示没有控制端")
	}
	sendText(t, a, `{"t":"take"}`)
	if c := readMsg(t, a, "control"); c["you"] != true {
		t.Fatalf("%v", c)
	}

	// 同一个标签页重新附着，沿用控制权；别的标签页不行。
	a2 := h.streamAs(sid, "tab-a")
	defer func() { _ = a2.CloseNow() }()
	if st := readMsg(t, a2, "status"); st["control"] != true {
		t.Fatalf("同一个标签页重新附着应是控制端: %v", st)
	}
	c := h.streamAs(sid, "tab-c")
	defer func() { _ = c.CloseNow() }()
	if st := readMsg(t, c, "status"); st["control"] != false {
		t.Fatalf("别的标签页应是旁观端: %v", st)
	}
	h.must("DELETE", "/sessions/"+sid, nil)
}
