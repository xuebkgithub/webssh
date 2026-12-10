package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

func reportJSON(t *testing.T, total int, items ...map[string]any) []byte {
	t.Helper()
	if items == nil {
		items = []map[string]any{}
	}
	b, err := json.Marshal(map[string]any{"t": "sessions", "v": 1, "total": total, "items": items})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSessionReportParse(t *testing.T) {
	total, items, ok := parseSessionReport(reportJSON(t, 2,
		map[string]any{"id": 1, "kind": "ssh", "target": "10.0.0.5:22", "name": "生产库", "since": 1765350000},
		map[string]any{"id": 2, "kind": "tcp", "target": "10.0.0.6:5432", "name": "数据库", "since": 1765350010}))
	if !ok || total != 2 || len(items) != 2 {
		t.Fatalf("ok=%v total=%d items=%d", ok, total, len(items))
	}
	if it := items[0]; it.ID != 1 || it.Kind != "ssh" || it.Target != "10.0.0.5:22" || it.Name != "生产库" || it.Since.Unix() != 1765350000 {
		t.Fatalf("第一项不对：%+v", it)
	}
}

func TestSessionReportRejected(t *testing.T) {
	big := reportJSON(t, 1, map[string]any{"id": 1, "kind": "ssh", "name": strings.Repeat("a", 70<<10)})
	cases := map[string][]byte{
		"过大的帧":       big,
		"不是 JSON":    []byte("not json"),
		"t 不对":       []byte(`{"t":"future-thing","v":1,"total":0,"items":[]}`),
		"v 不对":       []byte(`{"t":"sessions","v":2,"total":0,"items":[]}`),
		"不是对象":       []byte(`[1,2,3]`),
		"items 不是数组": []byte(`{"t":"sessions","v":1,"total":1,"items":"x"}`),
	}
	for name, data := range cases {
		if _, _, ok := parseSessionReport(data); ok {
			t.Errorf("%s：应当被忽略", name)
		}
	}
}

func TestSessionReportCleansStrings(t *testing.T) {
	name := "甲\n乙\u202e" + strings.Repeat("字", 300)
	target := "host\x00\t" + strings.Repeat("x", 400)
	_, items, ok := parseSessionReport(reportJSON(t, 1, map[string]any{"id": 1, "kind": "ssh", "target": target, "name": name}))
	if !ok || len(items) != 1 {
		t.Fatalf("ok=%v items=%d", ok, len(items))
	}
	got := items[0]
	if n := utf8.RuneCountInString(got.Name); n > 128 {
		t.Errorf("name 有 %d 个字符", n)
	}
	if n := utf8.RuneCountInString(got.Target); n > 255 {
		t.Errorf("target 有 %d 个字符", n)
	}
	if strings.ContainsAny(got.Name, "\n\u202e") || strings.ContainsAny(got.Target, "\x00\t") {
		t.Errorf("控制字符或改变书写方向的字符没有去掉：%q %q", got.Name, got.Target)
	}
	if !strings.HasPrefix(got.Name, "甲乙字") || !strings.HasPrefix(got.Target, "hostx") {
		t.Errorf("正常的字符被改动了：%q %q", got.Name, got.Target)
	}
}

func TestSessionReportDropsBadIDs(t *testing.T) {
	_, items, ok := parseSessionReport(reportJSON(t, 5,
		map[string]any{"id": 7, "kind": "ssh", "name": "先来的"},
		map[string]any{"id": 7, "kind": "ssh", "name": "重复的"},
		map[string]any{"id": 0, "kind": "ssh"},
		map[string]any{"id": -3, "kind": "ssh"},
		map[string]any{"id": 4294967296, "kind": "ssh"},
		map[string]any{"id": 1.5, "kind": "ssh"},
		map[string]any{"id": "8", "kind": "ssh"},
		map[string]any{"id": 4294967295, "kind": "ssh"}))
	if !ok {
		t.Fatal("整帧不该被忽略")
	}
	if len(items) != 2 || items[0].ID != 7 || items[0].Name != "先来的" || items[1].ID != 4294967295 {
		t.Fatalf("留下的项不对：%+v", items)
	}
}

func TestSessionReportKinds(t *testing.T) {
	var in []map[string]any
	kinds := []string{"ssh", "shell", "attach", "files", "tcp", "udp", "quantum", "", "SSH"}
	for i, k := range kinds {
		in = append(in, map[string]any{"id": i + 1, "kind": k})
	}
	_, items, ok := parseSessionReport(reportJSON(t, len(in), in...))
	if !ok || len(items) != len(kinds) {
		t.Fatalf("ok=%v items=%d", ok, len(items))
	}
	want := []string{"ssh", "shell", "attach", "files", "tcp", "udp", "other", "other", "other"}
	for i, it := range items {
		if it.Kind != want[i] {
			t.Errorf("%q 记成了 %q，应为 %q", kinds[i], it.Kind, want[i])
		}
	}
}

func TestSessionReportLimitsItemsAndTotal(t *testing.T) {
	var in []map[string]any
	for i := 1; i <= 250; i++ {
		in = append(in, map[string]any{"id": i, "kind": "tcp"})
	}
	total, items, ok := parseSessionReport(reportJSON(t, 250, in...))
	if !ok || total != 250 || len(items) != 200 || items[199].ID != 200 {
		t.Fatalf("ok=%v total=%d items=%d", ok, total, len(items))
	}
	// total 比列表还小、是负数、大得离谱：不照单全收。
	if total, _, _ := parseSessionReport(reportJSON(t, 0, in[:3]...)); total != 3 {
		t.Errorf("total 比列表小时应取列表的长度，得到 %d", total)
	}
	if total, _, _ := parseSessionReport(reportJSON(t, -5)); total != 0 {
		t.Errorf("负的 total 应为 0，得到 %d", total)
	}
	if total, _, _ := parseSessionReport(reportJSON(t, 1<<40)); total != sessionTotalMax {
		t.Errorf("过大的 total 应截到 %d，得到 %d", sessionTotalMax, total)
	}
}

// ---- Relay 记录上报 ----

func sendText(t *testing.T, c *websocket.Conn, data []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatal(err)
	}
}

// tunnelPair 建一个用户、一个在线节点和一条已配对的中转。
func tunnelPair(t *testing.T, s *Server, url, email, nodeID string) (a, b *websocket.Conn) {
	t.Helper()
	token := addUser(t, s, email)
	return pairAs(t, url, token, nodeID, online(t, url, token, nodeID))
}

// 『Relay 记录上报』：记下最近一帧。
func TestSessionsRecorded(t *testing.T) {
	s, url := start(t, Config{})
	a, _ := tunnelPair(t, s, url, "alice@example.com", "n-aaaa1111")
	eventually(t, "中转已配对", func() bool { r := s.Relays(); return len(r) == 1 && r[0].State == "active" })
	if r := s.Relays()[0]; r.Sessions != nil {
		t.Fatalf("没有报过的中转 sessions 应为空，得到 %d", *r.Sessions)
	}
	if got := s.Sessions(); len(got) != 0 {
		t.Fatalf("还没有上报：%+v", got)
	}

	sendText(t, a, reportJSON(t, 2,
		map[string]any{"id": 3, "kind": "ssh", "target": "10.0.0.5:22", "name": "生产库", "since": 1765350000},
		map[string]any{"id": 4, "kind": "tcp", "target": "10.0.0.6:5432", "name": "数据库", "since": 1765350010}))
	eventually(t, "记下第一帧", func() bool { return len(s.Sessions()) == 2 })
	sendText(t, a, reportJSON(t, 1,
		map[string]any{"id": 3, "kind": "ssh", "target": "10.0.0.5:22", "name": "生产库", "since": 1765350000}))
	eventually(t, "后一帧替换前一帧", func() bool { return len(s.Sessions()) == 1 })

	rel := s.Relays()[0]
	if rel.Sessions == nil || *rel.Sessions != 1 {
		t.Fatalf("中转的会话数：%v", rel.Sessions)
	}
	got := s.Sessions()[0]
	if got.ID != rel.ID+".3" || got.Relay != rel.ID || got.User != "alice@example.com" || got.Node != "n-aaaa1111" ||
		got.Source == "" || got.Kind != "ssh" || got.Target != "10.0.0.5:22" || got.Name != "生产库" || got.Since.Unix() != 1765350000 {
		t.Fatalf("会话：%+v（中转 %+v）", got, rel)
	}
}

// 『Relay 记录上报』：出口节点一端的帧不算，也不转给发起端。
func TestSessionsFromExitIgnored(t *testing.T) {
	s, url := start(t, Config{})
	a, b := tunnelPair(t, s, url, "alice@example.com", "n-aaaa1111")
	sendText(t, b, reportJSON(t, 1, map[string]any{"id": 1, "kind": "ssh"}))
	// 随后的一个二进制帧照常到达：发起端收到的第一样东西就是它，不是那一帧文本。
	send(t, b, a, 10)
	if r := s.Relays(); len(r) != 1 || r[0].Sessions != nil || len(s.Sessions()) != 0 {
		t.Fatalf("出口节点一端的上报被记下了：%+v", r)
	}
}

// 『Relay 记录上报』：中转结束后丢弃。
func TestSessionsDroppedWithRelay(t *testing.T) {
	s, url := start(t, Config{})
	a, _ := tunnelPair(t, s, url, "alice@example.com", "n-aaaa1111")
	sendText(t, a, reportJSON(t, 3, map[string]any{"id": 1}, map[string]any{"id": 2}, map[string]any{"id": 3}))
	eventually(t, "记下 3 项", func() bool { return len(s.Sessions()) == 3 })
	_ = a.CloseNow()
	eventually(t, "中转结束后没有会话", func() bool { return len(s.Sessions()) == 0 && len(s.Relays()) == 0 })
}

// 『Relay 记录上报』：不落盘、不进日志、不计流量、不算"有数据"、不转发。
func TestSessionsNotPersistedOrCounted(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	var mu sync.Mutex
	log := slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := New(Config{Token: tok, StatsPath: filepath.Join(dir, "stats.json"), AuditPath: filepath.Join(dir, "admin-audit.log")}, log)
	hs := httptest.NewServer(s.Handler())
	defer hs.Close()
	a, b := tunnelPair(t, s, hs.URL, "alice@example.com", "n-aaaa1111")
	eventually(t, "中转已配对", func() bool { r := s.Relays(); return len(r) == 1 && r[0].State == "active" })
	before := s.Relays()[0].LastActive

	time.Sleep(20 * time.Millisecond)
	sendText(t, a, reportJSON(t, 1, map[string]any{"id": 1, "kind": "ssh", "target": "10.9.8.7:22", "name": "生产库-机密"}))
	eventually(t, "记下上报", func() bool { return len(s.Sessions()) == 1 })
	rel := s.Relays()[0]
	if rel.BytesUp != 0 || rel.BytesDown != 0 {
		t.Fatalf("文本帧计入了流量：%+v", rel)
	}
	if !rel.LastActive.Equal(before) {
		t.Fatalf("文本帧更新了最近有数据的时间：%v → %v", before, rel.LastActive)
	}
	// 对端收到的第一样东西是后面这个二进制帧。
	send(t, a, b, 7)

	_ = a.CloseNow()
	eventually(t, "中转结束", func() bool { return len(s.Relays()) == 0 })
	if err := s.FlushStats(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	out := buf.String()
	mu.Unlock()
	stats, _ := os.ReadFile(filepath.Join(dir, "stats.json"))
	audit, _ := os.ReadFile(filepath.Join(dir, "admin-audit.log"))
	if len(stats) == 0 {
		t.Fatal("统计文件没有写出来，检查不了")
	}
	for what, text := range map[string]string{"日志": out, "stats.json": string(stats), "admin-audit.log": string(audit)} {
		if strings.Contains(text, "生产库-机密") || strings.Contains(text, "10.9.8.7") {
			t.Errorf("%s 里有上报的名称或目标:\n%s", what, text)
		}
	}
	if !strings.Contains(out, "bytes_to_node=7") {
		t.Errorf("连接结束的日志里上行应是 7 字节（只算二进制帧）:\n%s", out)
	}
}

// 『上报内容的限制』：不合规的帧只被忽略，中转不断、原来的记录不变。
func TestSessionsBadFramesIgnored(t *testing.T) {
	s, url := start(t, Config{})
	a, b := tunnelPair(t, s, url, "alice@example.com", "n-aaaa1111")
	sendText(t, a, reportJSON(t, 1, map[string]any{"id": 1, "kind": "ssh", "name": "原来的"}))
	eventually(t, "记下 1 项", func() bool { return len(s.Sessions()) == 1 })

	sendText(t, a, reportJSON(t, 1, map[string]any{"id": 9, "kind": "ssh", "name": strings.Repeat("a", 70<<10)}))
	sendText(t, a, []byte("not json"))
	sendText(t, a, []byte(`{"t":"future-thing"}`))
	send(t, a, b, 5) // 中转还通着，文本帧也都处理完了
	if got := s.Sessions(); len(got) != 1 || got[0].Name != "原来的" {
		t.Fatalf("不合规的帧改动了记录：%+v", got)
	}
}

// 『上报内容的限制』：发得太快的部分被忽略，中转不断。
func TestSessionsRateLimited(t *testing.T) {
	s, url := start(t, Config{})
	a, b := tunnelPair(t, s, url, "alice@example.com", "n-aaaa1111")
	for i := 1; i <= 50; i++ {
		sendText(t, a, reportJSON(t, 1, map[string]any{"id": i, "kind": "tcp"}))
	}
	send(t, a, b, 5)
	got := s.Sessions()
	if len(got) != 1 {
		t.Fatalf("应当留着一帧：%+v", got)
	}
	// 50 帧在远不到 1 秒里发完：每秒最多收 5 帧，跨一次秒界也到不了第 50 帧。
	if strings.HasSuffix(got[0].ID, ".50") {
		t.Fatalf("第 50 帧没有被限速忽略：%+v", got[0])
	}
}

func TestSessionRateWindow(t *testing.T) {
	rec := &relayRec{}
	t0 := time.Unix(1765350000, 0)
	accepted := 0
	for i := 1; i <= 8; i++ {
		if rec.report(reportJSON(t, 1, map[string]any{"id": i}), t0.Add(time.Duration(i)*time.Millisecond)) {
			accepted++
		}
	}
	if accepted != 5 {
		t.Fatalf("同一秒里收了 %d 帧，应为 5", accepted)
	}
	if !rec.report(reportJSON(t, 1, map[string]any{"id": 99}), t0.Add(1100*time.Millisecond)) {
		t.Fatal("过了一秒应当又能收")
	}
	if _, items := rec.sessionSnapshot(); len(items) != 1 || items[0].ID != 99 {
		t.Fatalf("记下的不是最后收的一帧：%+v", items)
	}
}

// ---- Relay 请 Agent 断开会话 ----

// readFrame 读一帧，返回类型和内容。
func readFrame(t *testing.T, c *websocket.Conn) (websocket.MessageType, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typ, data, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return typ, data
}

type closeResult struct{ found, relayClosed bool }

func closeAsync(s *Server, id string) chan closeResult {
	ch := make(chan closeResult, 1)
	go func() {
		found, relayClosed := s.CloseSession(id)
		ch <- closeResult{found, relayClosed}
	}()
	return ch
}

func waitResult(t *testing.T, ch chan closeResult) closeResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("断开会话一直没有结果")
		return closeResult{}
	}
}

// reported 建一条报了给定编号的中转，返回它的两端和编号。
func reported(t *testing.T, s *Server, url, email, nodeID string, ids ...int) (a, b *websocket.Conn, relayID string) {
	t.Helper()
	a, b = tunnelPair(t, s, url, email, nodeID)
	var items []map[string]any
	for _, id := range ids {
		items = append(items, map[string]any{"id": id, "kind": "ssh"})
	}
	sendText(t, a, reportJSON(t, len(ids), items...))
	eventually(t, "记下上报", func() bool {
		for _, r := range s.Relays() {
			if r.User == email && r.Sessions != nil && *r.Sessions == len(ids) {
				relayID = r.ID
				return true
			}
		}
		return false
	})
	return a, b, relayID
}

// 『Relay 请 Agent 断开会话』：Agent 照做。
func TestCloseSessionComplied(t *testing.T) {
	s, url := start(t, Config{})
	a, b, rid := reported(t, s, url, "alice@example.com", "n-aaaa1111", 3, 4)
	ch := closeAsync(s, rid+".3")

	typ, data := readFrame(t, a)
	var m map[string]any
	if json.Unmarshal(data, &m) != nil || typ != websocket.MessageText || m["t"] != "close-session" || m["id"] != float64(3) || len(m) != 2 {
		t.Fatalf("发起端收到的不是断开的请求：%v %s", typ, data)
	}
	select {
	case r := <-ch:
		t.Fatalf("Agent 还没有照做就有了结果：%+v", r)
	case <-time.After(100 * time.Millisecond):
	}
	sendText(t, a, reportJSON(t, 1, map[string]any{"id": 4, "kind": "ssh"}))
	if r := waitResult(t, ch); !r.found || r.relayClosed {
		t.Fatalf("结果应是断开成功、没有关闭中转：%+v", r)
	}
	send(t, a, b, 10) // 中转照常转发
	if got := s.Sessions(); len(got) != 1 || got[0].ID != rid+".4" {
		t.Fatalf("剩下的会话：%+v", got)
	}
}

// 『Relay 请 Agent 断开会话』：Agent 没有照做，到时关闭整条中转；之后可以重连。
func TestCloseSessionEscalates(t *testing.T) {
	s, url := start(t, Config{})
	s.sessionCloseWait = 300 * time.Millisecond
	token := addUser(t, s, "alice@example.com")
	ac := online(t, url, token, "n-aaaa1111")
	a, b := pairAs(t, url, token, "n-aaaa1111", ac)
	sendText(t, a, reportJSON(t, 1, map[string]any{"id": 3, "kind": "ssh"}))
	eventually(t, "记下上报", func() bool { return len(s.Sessions()) == 1 })
	rid := s.Relays()[0].ID

	began := time.Now()
	ch := closeAsync(s, rid+".3")
	// 这台 Agent 不理会请求，还把同一份列表又报了一遍：不算照做。
	readFrame(t, a)
	sendText(t, a, reportJSON(t, 1, map[string]any{"id": 3, "kind": "ssh"}))
	r := waitResult(t, ch)
	if took := time.Since(began); !r.found || !r.relayClosed || took < 300*time.Millisecond {
		t.Fatalf("结果应是关闭了整条中转，并且等满了期限：%+v，用了 %v", r, took)
	}
	if !closedWithin(a, 2*time.Second) || !closedWithin(b, 2*time.Second) {
		t.Fatal("中转的两端没有被断开")
	}
	eventually(t, "中转从列表里消失", func() bool { return len(s.Relays()) == 0 })
	// 用户的状态没有变：可以重新配对。
	a2, b2 := pairAs(t, url, token, "n-aaaa1111", ac)
	send(t, a2, b2, 10)
}

// 等待期间中转自己结束了：算断开成功，不算 Relay 关的。
func TestCloseSessionRelayEndsWhileWaiting(t *testing.T) {
	s, url := start(t, Config{})
	a, _, rid := reported(t, s, url, "alice@example.com", "n-aaaa1111", 3)
	ch := closeAsync(s, rid+".3")
	readFrame(t, a)
	_ = a.CloseNow()
	if r := waitResult(t, ch); !r.found || r.relayClosed {
		t.Fatalf("结果：%+v", r)
	}
}

// 并发地断开同一个会话：只发一帧，两个请求得到同一个结果。
func TestCloseSessionConcurrent(t *testing.T) {
	s, url := start(t, Config{})
	a, b, rid := reported(t, s, url, "alice@example.com", "n-aaaa1111", 3)
	ch1 := closeAsync(s, rid+".3")
	readFrame(t, a)
	ch2 := closeAsync(s, rid+".3")
	time.Sleep(100 * time.Millisecond)
	sendText(t, a, reportJSON(t, 0))
	if r1, r2 := waitResult(t, ch1), waitResult(t, ch2); r1 != r2 || !r1.found || r1.relayClosed {
		t.Fatalf("两个请求的结果：%+v %+v", r1, r2)
	}
	// 发起端此后收到的第一帧是对端的数据，不是第二个断开的请求。
	send(t, b, a, 10)
}

// 不存在的、写法不对的编号：找不到，不向任何连接发东西。
func TestCloseSessionNotFound(t *testing.T) {
	s, url := start(t, Config{})
	a, b, rid := reported(t, s, url, "alice@example.com", "n-aaaa1111", 3)
	for _, id := range []string{rid + ".4", "ffffffffffffffff.1", "not-an-id", rid, rid + ".", rid + ".0", rid + ".-1", rid + ".3x", rid + ".03",
		rid + ".4294967296", "." + "3", rid + ".3.3", ""} {
		if found, _ := s.CloseSession(id); found {
			t.Errorf("%q 不该找得到", id)
		}
	}
	send(t, b, a, 10) // 发起端没有收到任何文本帧
	if len(s.Sessions()) != 1 {
		t.Fatal("会话不该受影响")
	}
}

// 『与旧版本兼容』：没有报过会话的连接上，Relay 一个文本帧也不发。
func TestNoTextFrameToSilentAgent(t *testing.T) {
	s, url := start(t, Config{})
	s.sessionCloseWait = 100 * time.Millisecond
	a, b := tunnelPair(t, s, url, "alice@example.com", "n-aaaa1111")
	eventually(t, "中转已配对", func() bool { r := s.Relays(); return len(r) == 1 && r[0].State == "active" })
	rid := s.Relays()[0].ID
	for n := 1; n <= 3; n++ {
		if found, _ := s.CloseSession(sessionID(rid, uint32(n))); found {
			t.Fatal("没有报过的中转上不该有会话可断")
		}
	}
	// 两端各自收到的下一帧都是对方的二进制数据。
	for _, pair := range [][2]*websocket.Conn{{a, b}, {b, a}} {
		sendBinary(t, pair[0], []byte("data"))
		if typ, data := readFrame(t, pair[1]); typ != websocket.MessageBinary || string(data) != "data" {
			t.Fatalf("收到了别的帧：%v %q", typ, data)
		}
	}
	if len(s.Relays()) != 1 {
		t.Fatal("中转不该被关闭")
	}
}

func sendBinary(t *testing.T, c *websocket.Conn, data []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageBinary, data); err != nil {
		t.Fatal(err)
	}
}

// 审查发现：since 是对方自报的数，离谱的值（年份超出 JSON 能写的范围）会让会话列表整个编不出来。
func TestSessionReportClampsSince(t *testing.T) {
	now := time.Now()
	_, items, ok := parseSessionReport(reportJSON(t, 4,
		map[string]any{"id": 1, "since": 253402300800},         // 10000 年
		map[string]any{"id": 2, "since": -62135596801},         // 公元 1 年之前
		map[string]any{"id": 3, "since": now.Unix() + 7*86400}, // 一周之后
		map[string]any{"id": 4, "since": now.Unix() - 3600}))
	if !ok || len(items) != 4 {
		t.Fatalf("ok=%v items=%d", ok, len(items))
	}
	for _, it := range items[:3] {
		if d := it.Since.Sub(now); d < -time.Minute || d > time.Minute {
			t.Errorf("会话 %d 的开始时间应当改成收到的时刻，得到 %v", it.ID, it.Since)
		}
	}
	if items[3].Since.Unix() != now.Unix()-3600 {
		t.Errorf("正常的开始时间不该动：%v", items[3].Since)
	}
	if _, err := json.Marshal(SessionStat{Since: items[0].Since}); err != nil {
		t.Fatalf("编不成 JSON：%v", err)
	}
}

func TestAdminSessionsSurvivesWildSince(t *testing.T) {
	s, relayURL, adminURL := adminStart(t, Config{})
	a, _ := tunnelPair(t, s, relayURL, "alice@example.com", "n-aaaa1111")
	sendText(t, a, reportJSON(t, 1, map[string]any{"id": 1, "kind": "ssh", "since": 253402300800}))
	eventually(t, "记下上报", func() bool { return len(s.Sessions()) == 1 })
	if m := aget(t, adminURL+"/admin/v1/sessions"); asInt(m["total"]) != 1 || len(items(m)) != 1 {
		t.Fatalf("会话列表：%v", m)
	}
}

// 审查发现：请求写不出去（对方不读、连接坏了）时，等待不该在 5 秒之外再加上写超时；
// 这条中转随即被关，结果要如实说是关了整条中转。
func TestCloseSessionSendFails(t *testing.T) {
	s, url := start(t, Config{})
	s.sessionCloseWait = 2 * time.Second
	_, _, rid := reported(t, s, url, "alice@example.com", "n-aaaa1111", 3)
	s.mu.Lock()
	rec := s.relays[rid]
	s.mu.Unlock()
	rec.sess.setSender(func([]byte) error {
		time.Sleep(300 * time.Millisecond)
		return context.DeadlineExceeded
	})
	began := time.Now()
	found, relayClosed := s.CloseSession(rid + ".3")
	if took := time.Since(began); !found || !relayClosed || took > 1500*time.Millisecond {
		t.Fatalf("found=%v relayClosed=%v 用了 %v", found, relayClosed, took)
	}
	eventually(t, "中转被关闭", func() bool { return len(s.Relays()) == 0 })
}

// 写得慢但写出去了：等待从发请求之前算起，总共不超过期限。
func TestCloseSessionWaitIncludesSend(t *testing.T) {
	s, url := start(t, Config{})
	s.sessionCloseWait = 600 * time.Millisecond
	_, _, rid := reported(t, s, url, "alice@example.com", "n-aaaa1111", 3)
	s.mu.Lock()
	rec := s.relays[rid]
	s.mu.Unlock()
	rec.sess.setSender(func([]byte) error { time.Sleep(400 * time.Millisecond); return nil })
	began := time.Now()
	found, relayClosed := s.CloseSession(rid + ".3")
	if took := time.Since(began); !found || !relayClosed || took < 600*time.Millisecond || took > 900*time.Millisecond {
		t.Fatalf("found=%v relayClosed=%v 用了 %v（期限 600 毫秒）", found, relayClosed, took)
	}
}

// 审查发现：清洗要去掉所有不可见的格式字符和行、段分隔符，不只是改变书写方向的那几个。
func TestCleanReportedInvisible(t *testing.T) {
	in := "a\u2028b\u2029c\u200bd\u200de\ufefff\u00adg\U000E0041h\u0085i"
	if got := cleanReported(in, 100); got != "abcdefghi" {
		t.Fatalf("清洗之后：%q", got)
	}
}

// 审查发现：有人在等会话断开的时候，反映结果的那一帧不能被限速丢掉。
func TestReportNotRateLimitedWhileClosing(t *testing.T) {
	rec := &relayRec{}
	t0 := time.Unix(1765350000, 0)
	rec.report(reportJSON(t, 1, map[string]any{"id": 9}), t0)
	rec.sess.setSender(func([]byte) error { return nil })
	w, _, _, ok := rec.sess.beginClose(9)
	if !ok {
		t.Fatal("应当能开始等待")
	}
	for i := 0; i < 10; i++ { // 把这一秒的额度用完
		rec.report(reportJSON(t, 1, map[string]any{"id": 9}), t0.Add(time.Duration(i)*time.Millisecond))
	}
	if !rec.report(reportJSON(t, 0), t0.Add(50*time.Millisecond)) {
		t.Fatal("有人在等的时候，这一帧应当被收下")
	}
	select {
	case <-w.done:
	default:
		t.Fatal("等待的人应当得到结果")
	}
}

// 审查发现：编不成 JSON 的应答不该是一个空的 200。
func TestAdminJSONEncodeFailure(t *testing.T) {
	rec := httptest.NewRecorder()
	adminJSON(rec, map[string]any{"bad": make(chan int)})
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "INTERNAL") {
		t.Fatalf("应答：%d %q", rec.Code, rec.Body.String())
	}
}
