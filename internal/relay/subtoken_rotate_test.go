package relay

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// 子令牌在控制连接上的自动轮换。

type rotEnv struct {
	s     *Server
	url   string
	subs  *Subtokens
	shift *atomic.Int64
	user  string
}

func newRotEnv(t *testing.T, every time.Duration) *rotEnv {
	t.Helper()
	var shift atomic.Int64
	subs, _ := LoadSubtokens("")
	subs.now = func() time.Time { return time.Now().Add(time.Duration(shift.Load())) }
	s, url := start(t, Config{Subtokens: subs})
	s.rotateEvery = every
	return &rotEnv{s: s, url: url, subs: subs, shift: &shift, user: addUser(t, s, "alice@example.com")}
}

// issue 直接在表里签发（可以指定有效期），返回编号和令牌。
func (e *rotEnv) issue(t *testing.T, ttl time.Duration) (string, string) {
	t.Helper()
	st, tok, err := e.subs.Issue("alice@example.com", "n-client01", nil, ttl, "")
	if err != nil {
		t.Fatal(err)
	}
	return st.ID, tok
}

// readTokenMsg 在 d 之内读 token 消息；读不到返回 nil（连接不再可用）。
func readTokenMsg(c *websocket.Conn, d time.Duration) map[string]any {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return nil
		}
		m := map[string]any{}
		if json.Unmarshal(data, &m) == nil && m["t"] == "token" {
			return m
		}
	}
}

func (e *rotEnv) usable(t *testing.T, token string) bool {
	t.Helper()
	code, _ := get(t, e.url+"/v1/nodes", hdr(token, "1", ""))
	return code == 200
}

func TestRotateOnControl(t *testing.T) {
	e := newRotEnv(t, 0)
	id, t1 := e.issue(t, 24*time.Hour)
	c := online(t, e.url, t1, "n-client01")
	m := readTokenMsg(c, 3*time.Second)
	if m == nil || m["id"] != id || m["token"] == "" || m["token"] == nil {
		t.Fatalf("应收到 token 消息: %v", m)
	}
	exp, err := time.Parse(time.RFC3339, m["expires"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Until(exp); d < 29*24*time.Hour+22*time.Hour || d > 30*24*time.Hour {
		t.Fatalf("expires 距现在 %v", d)
	}
	if !e.usable(t, m["token"].(string)) {
		t.Fatal("新令牌应可用")
	}
}

func TestNoRotateWhenFresh(t *testing.T) {
	e := newRotEnv(t, 0)
	_, t1 := e.issue(t, 29*24*time.Hour)
	c := online(t, e.url, t1, "n-client01")
	if m := readTokenMsg(c, 500*time.Millisecond); m != nil {
		t.Fatalf("不该轮换: %v", m)
	}
}

func TestRotateOldDiesAfterNewUsed(t *testing.T) {
	e := newRotEnv(t, 0)
	_, t1 := e.issue(t, 24*time.Hour)
	c := online(t, e.url, t1, "n-client01")
	m := readTokenMsg(c, 3*time.Second)
	if m == nil {
		t.Fatal("没收到新令牌")
	}
	t2 := m["token"].(string)
	if !e.usable(t, t1) {
		t.Fatal("新令牌没用过之前旧令牌仍可用")
	}
	if !e.usable(t, t2) {
		t.Fatal("新令牌应可用")
	}
	code, body := get(t, e.url+"/v1/nodes", hdr(t1, "1", ""))
	if code != 401 || body["code"] != "SUBTOKEN_EXPIRED" {
		t.Fatalf("新令牌用过后旧令牌 = %d %v", code, body)
	}
}

func TestRotateResendOnOldToken(t *testing.T) {
	e := newRotEnv(t, 0)
	id, t1 := e.issue(t, 24*time.Hour)
	c := online(t, e.url, t1, "n-client01")
	m := readTokenMsg(c, 3*time.Second)
	if m == nil {
		t.Fatal("没收到 T2")
	}
	t2 := m["token"].(string)
	_ = c.CloseNow()
	before := e.subs.items[id].PrevUntil
	// 客户端没存下 T2，用 T1 重连。
	c2 := online(t, e.url, t1, "n-client01")
	m2 := readTokenMsg(c2, 3*time.Second)
	if m2 == nil {
		t.Fatal("用旧令牌重连应收到 T3")
	}
	t3 := m2["token"].(string)
	if t3 == t2 || t3 == t1 {
		t.Fatal("T3 应是新的令牌")
	}
	// 先查 T1 的失效时间：T3 一旦被用，T1 就会提前作废。
	if got := e.subs.items[id].PrevUntil; !got.Equal(before) {
		t.Fatalf("T1 的失效时间变了: %v → %v", before, got)
	}
	if !e.usable(t, t3) {
		t.Fatal("T3 应可用")
	}
	// T2 不可用（被 T3 取代，未被用过）。
	if code, _ := get(t, e.url+"/v1/nodes", hdr(t2, "1", "")); code == 200 {
		t.Fatal("T2 应已作废")
	}
}

func TestRotatePeriodic(t *testing.T) {
	e := newRotEnv(t, 50*time.Millisecond)
	id, t1 := e.issue(t, 29*24*time.Hour)
	c := online(t, e.url, t1, "n-client01")
	if m := readTokenMsg(c, 300*time.Millisecond); m != nil {
		t.Fatalf("还新，不该轮换: %v", m)
	}
	_ = id
	c2 := online(t, e.url, t1, "n-client01") // 顶替 c，从头计
	e.shift.Store(int64(8 * 24 * time.Hour))
	m := readTokenMsg(c2, 3*time.Second)
	if m == nil || m["token"] == nil {
		t.Fatal("连接期间到期后应收到 token 消息")
	}
}

func TestRotateDoesNotTouchUserToken(t *testing.T) {
	e := newRotEnv(t, 50*time.Millisecond)
	c := online(t, e.url, e.user, "n-user0001")
	if m := readTokenMsg(c, 300*time.Millisecond); m != nil {
		t.Fatalf("用户令牌不该有 token 消息: %v", m)
	}
	// 共享令牌同理。
	c2 := online(t, e.url, tok, "n-shared01")
	if m := readTokenMsg(c2, 300*time.Millisecond); m != nil {
		t.Fatalf("共享令牌不该有 token 消息: %v", m)
	}
	if !e.usable(t, e.user) {
		t.Fatal("用户令牌应不变")
	}
}

// 回归：停用用户用新令牌访问被拒绝，不能让旧令牌因此作废。
func TestSubtokenFirstUseNotCommittedWhenRejected(t *testing.T) {
	e := newRotEnv(t, 0)
	id, t1 := e.issue(t, 24*time.Hour)
	nw, _, _, err := e.subs.RotateIfDue(id)
	if err != nil || nw == "" {
		t.Fatal(err)
	}
	if err := e.s.users.SetDisabled("alice@example.com", true); err != nil {
		t.Fatal(err)
	}
	code, body := get(t, e.url+"/v1/nodes", hdr(nw, "1", ""))
	if code != 403 || body["code"] != "USER_DISABLED" {
		t.Fatalf("%d %v", code, body)
	}
	if _, via, ok, err := e.subs.Peek(t1); !ok || !via || err != nil {
		t.Fatalf("旧令牌应仍在重叠期: %v %v %v", via, ok, err)
	}
	if !e.subs.items[id].Pending {
		t.Fatal("新令牌不该被标为已用")
	}
}
