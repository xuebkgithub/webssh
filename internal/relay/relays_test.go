package relay

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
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

// send 从 from 发 n 字节，等 to 收到。
func send(t *testing.T, from, to *websocket.Conn, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := from.Write(ctx, websocket.MessageBinary, make([]byte, n)); err != nil {
		t.Fatal(err)
	}
	if _, data, err := to.Read(ctx); err != nil || len(data) != n {
		t.Fatalf("对端收到 %d 字节，%v", len(data), err)
	}
}

// eventually 在 3 秒内反复检查，直到条件成立。
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !ok(); {
		if time.Now().After(deadline) {
			t.Fatalf("等不到：%s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func echoUpstream(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	return ln.Addr().String()
}

// 『中转的流量计数』：配对连接两个方向分开计，状态从 pairing 到 active。
func TestRelayCountsTunnel(t *testing.T) {
	s, url := start(t, Config{})
	alice := addUser(t, s, "alice@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	before := time.Now().Add(-time.Second)

	// 节点还没拨入：pairing。
	a := ws(t, url+"/v1/connect?node=n-aaaa1111", hdr(alice, "1", ""))
	var m map[string]any
	for m = readJSON(t, ac); m["t"] != "incoming"; m = readJSON(t, ac) {
	}
	conn := m["conn"].(string)
	rs := s.Relays()
	if len(rs) != 1 || rs[0].State != "pairing" || rs[0].Kind != "tunnel" || rs[0].User != "alice@example.com" ||
		rs[0].Node != "n-aaaa1111" || rs[0].Source == "" || rs[0].Since.Before(before) {
		t.Fatalf("等待配对时的中转: %+v", rs)
	}
	// 公开的 id 不是配对用的连接 ID，拿它拨不进来。
	if rs[0].ID == conn || len(rs[0].ID) != 16 || strings.Contains(conn, rs[0].ID) {
		t.Fatalf("中转的 id %q 和连接 ID 有关", rs[0].ID)
	}
	if code, body := get(t, url+"/v1/accept?conn="+rs[0].ID, hdr(alice, "1", "n-aaaa1111")); code != 404 || body["code"] != "CONN_GONE" {
		t.Fatalf("用中转的 id 拨入: %d %v", code, body)
	}

	b := ws(t, url+"/v1/accept?conn="+conn, hdr(alice, "1", "n-aaaa1111"))
	send(t, a, b, 1000)
	send(t, b, a, 300)
	eventually(t, "计数到位", func() bool {
		rs = s.Relays()
		return len(rs) == 1 && rs[0].BytesUp == 1000 && rs[0].BytesDown == 300 && rs[0].State == "active"
	})
	if rs[0].LastActive.Before(rs[0].Since) {
		t.Fatalf("lastActive 早于 since: %+v", rs[0])
	}
	// 文本帧不转发，也不计。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Write(ctx, websocket.MessageText, []byte("不该转发")); err != nil {
		t.Fatal(err)
	}
	send(t, a, b, 10)
	eventually(t, "文本帧不计入", func() bool { r := s.Relays(); return len(r) == 1 && r[0].BytesUp == 1010 })

	// 结束后不再列出。
	_ = a.CloseNow()
	eventually(t, "结束的中转从列表里消失", func() bool { return len(s.Relays()) == 0 })
}

// 盲管道也是一条中转。
func TestRelayCountsVaultPipe(t *testing.T) {
	s, url := start(t, Config{VaultUpstream: "tcp://" + echoUpstream(t)})
	alice := addUser(t, s, "alice@example.com")
	c := ws(t, url+"/v1/vault/pipe", hdr(alice, "1", ""))
	send(t, c, c, 500) // 上游原样回
	var rs []RelayStat
	eventually(t, "盲管道的计数", func() bool {
		rs = s.Relays()
		return len(rs) == 1 && rs[0].BytesUp == 500 && rs[0].BytesDown == 500
	})
	if rs[0].Kind != "vault" || rs[0].Node != "" || rs[0].State != "active" || rs[0].User != "alice@example.com" {
		t.Fatalf("盲管道的中转: %+v", rs[0])
	}
	_ = c.CloseNow()
	eventually(t, "盲管道结束后消失", func() bool { return len(s.Relays()) == 0 })
}

// 『关闭一条中转』
func TestCloseRelay(t *testing.T) {
	s, url := start(t, Config{})
	alice := addUser(t, s, "alice@example.com")
	ac := online(t, url, alice, "n-aaaa1111")
	a1, b1 := pairAs(t, url, alice, "n-aaaa1111", ac)
	a2, b2 := pairAs(t, url, alice, "n-aaaa1111", ac)
	send(t, a1, b1, 111)
	send(t, a2, b2, 222)
	var first string
	eventually(t, "两条中转都在", func() bool {
		for _, r := range s.Relays() {
			if r.BytesUp == 111 {
				first = r.ID
			}
		}
		return first != "" && len(s.Relays()) == 2
	})

	if s.CloseRelay("ffffffffffffffff") {
		t.Fatal("不存在的中转不该关得掉")
	}
	if !s.CloseRelay(first) {
		t.Fatal("关闭失败")
	}
	done := make(chan bool, 2)
	go func() { done <- closedWithin(a1, 2*time.Second) }()
	go func() { done <- closedWithin(b1, 2*time.Second) }()
	for i := 0; i < 2; i++ {
		if !<-done {
			t.Fatal("被关闭的中转两端应在 2 秒内断开")
		}
	}
	// 另一条照常转发，控制连接不断，用户状态不变。
	send(t, a2, b2, 5)
	send(t, b2, a2, 5)
	if s.CloseRelay(first) {
		t.Fatal("已经关掉的中转不该再关得掉")
	}
	// 关闭之后可以立即重新连接。
	a3, b3 := pairAs(t, url, alice, "n-aaaa1111", ac)
	send(t, a3, b3, 7)
	if len(s.ListUsers()) != 1 || s.ListUsers()[0].Disabled {
		t.Fatal("关闭中转不该改变用户的状态")
	}
}

// 『每用户的累计统计』
func TestUserTraffic(t *testing.T) {
	s, url := start(t, Config{})
	alice, bob := addUser(t, s, "alice@example.com"), addUser(t, s, "bob@example.com")
	if tr := s.Traffic("alice@example.com"); tr.BytesUp != 0 || tr.BytesDown != 0 || !tr.FirstSeen.IsZero() {
		t.Fatalf("还没有连接时: %+v", tr)
	}
	t0 := time.Now().Add(-time.Second)
	ac := online(t, url, alice, "n-aaaa1111")
	a, b := pairAs(t, url, alice, "n-aaaa1111", ac)
	send(t, a, b, 1000)
	// 进行中的也算。
	eventually(t, "进行中的中转计入累计", func() bool { return s.Traffic("alice@example.com").BytesUp == 1000 })
	send(t, b, a, 300)
	_ = a.CloseNow()
	eventually(t, "中转结束", func() bool { return len(s.Relays()) == 0 })
	tr := s.Traffic("alice@example.com")
	if tr.BytesUp != 1000 || tr.BytesDown != 300 || tr.FirstSeen.Before(t0) || tr.LastSeen.Before(tr.FirstSeen) {
		t.Fatalf("中转结束后的累计: %+v", tr)
	}
	// 第二条接着累计。
	a, b = pairAs(t, url, alice, "n-aaaa1111", ac)
	send(t, a, b, 50)
	eventually(t, "第二条计入", func() bool { return s.Traffic("alice@example.com").BytesUp == 1050 })

	// 各算各的：Bob 和共享令牌一组不受影响。
	online(t, url, bob, "n-bbbb2222")
	if tr := s.Traffic("bob@example.com"); tr.BytesUp != 0 || tr.FirstSeen.IsZero() {
		t.Fatalf("Bob: %+v", tr)
	}
	sc := online(t, url, tok, "n-cccc3333")
	sa, sb := pair(t, url, "n-cccc3333", sc)
	send(t, sa, sb, 77)
	eventually(t, "共享令牌一组的流量", func() bool { return s.Traffic("").BytesUp == 77 })
	if all := s.TotalTraffic(); all.BytesUp != 1050+77 || all.BytesDown != 300 {
		t.Fatalf("全体的流量: %+v", all)
	}

	// 删除用户时删除统计；同一个邮箱重建后从 0 开始。
	if err := s.RemoveUser("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Alice 的连接都断开", func() bool { return len(s.Relays()) == 1 })
	addUser(t, s, "alice@example.com")
	if tr := s.Traffic("alice@example.com"); tr.BytesUp != 0 || tr.BytesDown != 0 || !tr.FirstSeen.IsZero() {
		t.Fatalf("重建之后: %+v", tr)
	}
}

// 反向代理方式的保险库请求不进中转列表，字节数计入累计。
func TestVaultHTTPTraffic(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write(make([]byte, 700))
	}))
	defer up.Close()
	s, url := start(t, Config{VaultUpstream: up.URL})
	alice := addUser(t, s, "alice@example.com")
	req, _ := http.NewRequest(http.MethodPost, url+"/v1/vault/http/api/ciphers", strings.NewReader(strings.Repeat("x", 400)))
	req.Header = vaultHdr(alice)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if len(s.Relays()) != 0 {
		t.Fatalf("反向代理的请求不该出现在中转列表里: %+v", s.Relays())
	}
	eventually(t, "反向代理的字节数计入累计", func() bool {
		tr := s.Traffic("alice@example.com")
		return tr.BytesUp == 400 && tr.BytesDown == 700
	})
}

// 统计落盘：权限、重启后接着累计、没有变化时不写、损坏不影响启动、写不了时照常转发。
func TestStatsPersist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stats.json")
	users, _ := LoadUsers(filepath.Join(dir, "users.json"))
	newS := func() (*Server, string) {
		s := New(Config{Token: tok, Users: users, StatsPath: path}, quiet)
		hs := httptest.NewServer(s.Handler())
		t.Cleanup(hs.Close)
		return s, hs.URL
	}
	s, url := newS()
	alice := addUser(t, s, "alice@example.com")
	// 什么都没发生时不写文件。
	if err := s.FlushStats(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("没有变化时不该写统计文件")
	}
	ac := online(t, url, alice, "n-aaaa1111")
	a, b := pairAs(t, url, alice, "n-aaaa1111", ac)
	send(t, a, b, 1000)
	// 进行中的中转在落盘时也写进文件，但不重复加进内存。
	if err := s.FlushStats(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("stats.json: %v %v", fi, err)
	}
	if tr := s.Traffic("alice@example.com"); tr.BytesUp != 1000 {
		t.Fatalf("落盘之后内存里的累计不该变: %+v", tr)
	}
	first := s.Traffic("alice@example.com").FirstSeen
	// 没有新的变化：文件不重写。
	_ = a.CloseNow()
	eventually(t, "中转结束", func() bool { return len(s.Relays()) == 0 })
	if err := s.FlushStats(); err != nil {
		t.Fatal(err)
	}
	// 每次写都是换一个新文件进来，所以"没有重写"就是"还是同一个文件"，不靠修改时间的粒度。
	before, _ := os.Stat(path)
	if err := s.FlushStats(); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.Stat(path); !os.SameFile(before, after) {
		t.Fatal("没有变化时统计文件被重写了")
	}

	// 重启：接着累计，首次出现的时间不变。
	s2, url2 := newS()
	if tr := s2.Traffic("alice@example.com"); tr.BytesUp != 1000 || !tr.FirstSeen.Equal(first) {
		t.Fatalf("重启后的累计: %+v（首次 %v）", tr, first)
	}
	ac = online(t, url2, alice, "n-aaaa1111")
	a, b = pairAs(t, url2, alice, "n-aaaa1111", ac)
	send(t, a, b, 200)
	eventually(t, "重启后接着累计", func() bool { return s2.Traffic("alice@example.com").BytesUp == 1200 })

	// 写不了：报错，但内存里的累计还在，转发照常。
	if os.Getuid() != 0 {
		_ = os.Chmod(dir, 0o500)
		if err := s2.FlushStats(); err == nil {
			t.Error("目录不可写时 FlushStats 应返回错误")
		}
		_ = os.Chmod(dir, 0o700)
		send(t, a, b, 1)
		eventually(t, "写不了盘时照常计数", func() bool { return s2.Traffic("alice@example.com").BytesUp == 1201 })
	}

	// 损坏的统计文件：照常启动，从 0 开始。
	_ = os.WriteFile(path, []byte("{坏的"), 0o600)
	s3, url3 := newS()
	if tr := s3.Traffic("alice@example.com"); tr.BytesUp != 0 {
		t.Fatalf("统计文件损坏时应从 0 开始: %+v", tr)
	}
	if code, _ := get(t, url3+"/v1/nodes", hdr(alice, "1", "")); code != 200 {
		t.Fatalf("统计文件损坏时 Relay 应照常工作: %d", code)
	}
}

// 删除用户时统计立刻从文件里去掉：之后 Relay 就算崩溃，重建同一个邮箱也不会继承旧流量。
// 启动时，文件里用户表没有的邮箱的统计被丢掉。
func TestStatsRemovedDurably(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stats.json")
	users, _ := LoadUsers(filepath.Join(dir, "users.json"))
	s := New(Config{Token: tok, Users: users, StatsPath: path}, quiet)
	addUser(t, s, "alice@example.com")
	addUser(t, s, "bob@example.com")
	s.addTraffic(principal{scope: "alice@example.com"}, 1000, 0)
	s.addTraffic(principal{scope: "bob@example.com"}, 5, 0)
	s.addTraffic(principal{}, 7, 0)
	if err := s.FlushStats(); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveUser("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	// 不再调 FlushStats，模拟删除之后马上崩溃。
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "alice@example.com") {
		t.Fatalf("删除用户后统计文件里还有他:\n%s", raw)
	}
	addUser(t, s, "alice@example.com")
	s2 := New(Config{Token: tok, Users: users, StatsPath: path}, quiet)
	if tr := s2.Traffic("alice@example.com"); tr.BytesUp != 0 {
		t.Fatalf("重建的用户继承了旧流量: %+v", tr)
	}
	if s2.Traffic("bob@example.com").BytesUp != 5 || s2.Traffic("").BytesUp != 7 {
		t.Fatalf("别人的统计不该受影响: %+v %+v", s2.Traffic("bob@example.com"), s2.Traffic(""))
	}

	// 文件里有用户表没有的邮箱（例如手工改过）：启动时丢掉，不算进全体的流量。
	_ = os.WriteFile(path, []byte(`{"version":1,"users":{"ghost@example.com":{"bytesUp":999,"bytesDown":1},"bob@example.com":{"bytesUp":5,"bytesDown":0},"":{"bytesUp":7,"bytesDown":0}}}`), 0o600)
	s3 := New(Config{Token: tok, Users: users, StatsPath: path}, quiet)
	if all := s3.TotalTraffic(); all.BytesUp != 12 || s3.Traffic("ghost@example.com").BytesUp != 0 {
		t.Fatalf("孤儿统计没有丢掉: 全体 %+v", all)
	}
}

// RunStats：到时间写、结束时再写；写不了只警告一次，恢复后能再写；统计文件损坏时有警告。
func TestRunStats(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "data")
	_ = os.Mkdir(sub, 0o700)
	path := filepath.Join(sub, "stats.json")
	var buf bytes.Buffer
	var mu sync.Mutex
	log := slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil))
	logged := func(what string) int {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(buf.String(), what)
	}
	s := New(Config{Token: tok, StatsPath: path}, log)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.RunStats(ctx, 20*time.Millisecond) }()

	s.addTraffic(principal{}, 100, 0)
	eventually(t, "到时间写一次", func() bool { b, _ := os.ReadFile(path); return strings.Contains(string(b), `"bytesUp": 100`) })

	if os.Getuid() != 0 {
		_ = os.Chmod(sub, 0o500)
		s.addTraffic(principal{}, 1, 0)
		eventually(t, "写不了时记警告", func() bool { return logged("流量统计写不进文件") == 1 })
		time.Sleep(120 * time.Millisecond) // 又过了好几个周期
		if n := logged("流量统计写不进文件"); n != 1 {
			t.Errorf("写不了时警告了 %d 次，应只有 1 次", n)
		}
		if s.Traffic("").BytesUp != 101 {
			t.Errorf("写不了盘时内存里的累计: %+v", s.Traffic(""))
		}
		_ = os.Chmod(sub, 0o700)
		eventually(t, "恢复后写进去", func() bool { b, _ := os.ReadFile(path); return strings.Contains(string(b), `"bytesUp": 101`) })
	}

	// 结束时再写一次：这一笔不等下一个周期。
	s2 := New(Config{Token: tok, StatsPath: path}, log)
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan struct{})
	cancel()
	<-done
	go func() { defer close(done2); s2.RunStats(ctx2, time.Hour) }()
	s2.addTraffic(principal{}, 1000, 0)
	cancel2()
	<-done2
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), `"bytesUp": 1101`) {
		t.Fatalf("结束时没有写:\n%s", b)
	}

	// 损坏的统计文件：照常启动，记一条警告。
	_ = os.WriteFile(path, []byte("{坏的"), 0o600)
	s3 := New(Config{Token: tok, StatsPath: path}, log)
	if s3.Traffic("").BytesUp != 0 || logged("流量统计文件读不了") != 1 {
		t.Fatalf("统计文件损坏时应从 0 开始并记一条警告（记了 %d 条）", logged("流量统计文件读不了"))
	}
}

// 反向代理：上游连不上时，没有转发出去的请求体不计入流量。
func TestVaultHTTPUnforwardedNotCounted(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	s, url := start(t, Config{VaultUpstream: deadURL})
	alice := addUser(t, s, "alice@example.com")
	req, _ := http.NewRequest(http.MethodPost, url+"/v1/vault/http/api/ciphers", strings.NewReader(strings.Repeat("x", 4000)))
	req.Header = vaultHdr(alice)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("上游连不上: %d", resp.StatusCode)
	}
	time.Sleep(50 * time.Millisecond)
	if tr := s.Traffic("alice@example.com"); tr.BytesUp != 0 {
		t.Fatalf("没有转发出去的请求体被计入了上行: %+v", tr)
	}
}
