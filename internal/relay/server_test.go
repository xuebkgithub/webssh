package relay

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func start(t *testing.T, cfg Config) (*Server, string) {
	t.Helper()
	cfg.Token = "tok-0123456789abcdef"
	s := New(cfg, quiet)
	hs := httptest.NewServer(s.Handler())
	t.Cleanup(hs.Close)
	return s, hs.URL
}

func hdr(token, proto, node string) http.Header {
	h := http.Header{}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	if proto != "" {
		h.Set(HeaderProto, proto)
	}
	if node != "" {
		h.Set(HeaderNode, node)
	}
	return h
}

const tok = "tok-0123456789abcdef"

func get(t *testing.T, url string, h http.Header) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header = h
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body
}

func ws(t *testing.T, url string, h http.Header) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http"), &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatalf("%s: %v", url, err)
	}
	t.Cleanup(func() { c.CloseNow() })
	return c
}

func readJSON(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, data, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal(data, &m)
	return m
}

func TestGuard(t *testing.T) {
	_, url := start(t, Config{})
	if code, _ := get(t, url+"/healthz", nil); code != 200 {
		t.Fatalf("healthz = %d", code)
	}
	for _, c := range []struct {
		h    http.Header
		code int
		want string
	}{
		{hdr("", "1", ""), 401, "UNAUTHORIZED"},
		{hdr("wrong", "1", ""), 401, "UNAUTHORIZED"},
		{hdr(tok, "", ""), 426, "PROTO_UNSUPPORTED"},
		{hdr(tok, "99", ""), 426, "PROTO_UNSUPPORTED"},
	} {
		code, body := get(t, url+"/v1/nodes", c.h)
		if code != c.code || body["code"] != c.want {
			t.Errorf("%v → %d %v，期望 %d %s", c.h, code, body, c.code, c.want)
		}
	}
	// 令牌放在 URL 里不被接受。
	if code, _ := get(t, url+"/v1/nodes?token="+tok, hdr("", "1", "")); code != 401 {
		t.Errorf("URL 里的令牌被接受了: %d", code)
	}
	if code, body := get(t, url+"/v1/connect?node=nobody", hdr(tok, "1", "")); code != 404 || body["code"] != "NODE_OFFLINE" {
		t.Errorf("离线节点: %d %v", code, body)
	}
}

// 走一遍配对：节点登记 → 发起端连接 → 节点拨入 → 两边互通。
func pair(t *testing.T, url, nodeID string, control *websocket.Conn) (initiator, exit *websocket.Conn) {
	t.Helper()
	type res struct{ c *websocket.Conn }
	ch := make(chan res, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http")+"/v1/connect?node="+nodeID, &websocket.DialOptions{HTTPHeader: hdr(tok, "1", "")})
		if err != nil {
			ch <- res{}
			return
		}
		ch <- res{c}
	}()
	var m map[string]any
	for m = readJSON(t, control); m["t"] != "incoming"; m = readJSON(t, control) {
	}
	exit = ws(t, url+"/v1/accept?conn="+m["conn"].(string), hdr(tok, "1", nodeID))
	r := <-ch
	if r.c == nil {
		t.Fatal("发起端连接失败")
	}
	t.Cleanup(func() { r.c.CloseNow() })
	return r.c, exit
}

func TestPairingAndLimits(t *testing.T) {
	s, url := start(t, Config{MaxConnections: 1})
	control := ws(t, url+"/v1/control", hdr(tok, "1", "home-nas"))
	if m := readJSON(t, control); m["t"] != "hello" {
		t.Fatalf("首条消息应是 hello: %v", m)
	}
	if _, body := get(t, url+"/v1/nodes", hdr(tok, "1", "")); len(body["nodes"].([]any)) != 1 {
		t.Fatalf("节点列表: %v", body)
	}

	a, b := pair(t, url, "home-nas", control)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Write(ctx, websocket.MessageBinary, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	if _, data, err := b.Read(ctx); err != nil || string(data) != "ping" {
		t.Fatalf("转发: %q %v", data, err)
	}
	if err := b.Write(ctx, websocket.MessageBinary, []byte("pong")); err != nil {
		t.Fatal(err)
	}
	if _, data, err := a.Read(ctx); err != nil || string(data) != "pong" {
		t.Fatalf("反向转发: %q %v", data, err)
	}

	// 已到上限：新的连接在升级前被拒绝。
	if code, body := get(t, url+"/v1/connect?node=home-nas", hdr(tok, "1", "")); code != 429 || body["code"] != "RELAY_BUSY" {
		t.Fatalf("超限: %d %v", code, body)
	}
	// 一端断开，另一端随之断开，名额释放。
	a.CloseNow()
	if _, _, err := b.Read(ctx); err == nil {
		t.Fatal("对端断开后本端应断开")
	}
	for i := 0; s.active.Load() != 0; i++ {
		if i > 100 {
			t.Fatal("名额没有释放")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// 别的节点不能冒领配对。
	if code, _ := get(t, url+"/v1/accept?conn=nope", hdr(tok, "1", "home-nas")); code != 404 {
		t.Fatalf("不存在的配对: %d", code)
	}
}

// 同一个节点再次登记：新的顶掉旧的。
func TestNodeReplace(t *testing.T) {
	_, url := start(t, Config{})
	old := ws(t, url+"/v1/control", hdr(tok, "1", "home-nas"))
	readJSON(t, old)
	fresh := ws(t, url+"/v1/control", hdr(tok, "1", "home-nas"))
	readJSON(t, fresh)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := old.Read(ctx); err == nil {
		t.Fatal("旧的控制连接应被关闭")
	}
	if _, body := get(t, url+"/v1/nodes", hdr(tok, "1", "")); len(body["nodes"].([]any)) != 1 {
		t.Fatalf("节点列表: %v", body)
	}
}

// 同一个来源地址占用的连接数有单独的上限，不能把全部名额占满。
func TestPerSourceLimit(t *testing.T) {
	_, url := start(t, Config{MaxConnections: 8, MaxPerSource: 1})
	control := ws(t, url+"/v1/control", hdr(tok, "1", "home-nas"))
	if m := readJSON(t, control); m["t"] != "hello" {
		t.Fatalf("首条消息应是 hello: %v", m)
	}
	a, _ := pair(t, url, "home-nas", control)
	code, body := get(t, url+"/v1/connect?node=home-nas", hdr(tok, "1", ""))
	if code != 429 || body["code"] != "RELAY_BUSY" || !strings.Contains(body["message"].(string), "来源") {
		t.Fatalf("同一来源超限: %d %v", code, body)
	}
	// 断开后名额释放。
	a.CloseNow()
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, _ = get(t, url+"/v1/connect?node=home-nas", hdr(tok, "1", ""))
		if code != 429 || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if code == 429 {
		t.Fatal("连接断开后名额应释放")
	}
}

// 更换令牌立即生效；运行情况里能看到在线节点和它的来源。
func TestSetTokenAndStats(t *testing.T) {
	s, url := start(t, Config{})
	control := ws(t, url+"/v1/control", hdr("tok-0123456789abcdef", "1", "node-a"))
	readJSON(t, control)
	st := s.Stats()
	if len(st.Nodes) != 1 || st.Nodes[0].ID != "node-a" || st.Nodes[0].IP == "" || st.MaxConnections != 64 || st.MaxPerSource != 16 {
		t.Fatalf("运行情况不对: %+v", st)
	}
	s.SetToken("new-0123456789abcdef")
	if code, _ := get(t, url+"/v1/nodes", hdr("tok-0123456789abcdef", "1", "")); code != http.StatusUnauthorized {
		t.Fatalf("旧令牌应失效: %d", code)
	}
	if code, out := get(t, url+"/v1/nodes", hdr("new-0123456789abcdef", "1", "")); code != http.StatusOK || len(out["nodes"].([]any)) != 1 {
		t.Fatalf("新令牌应可用，已上线的节点应保留: %d %v", code, out)
	}
}
