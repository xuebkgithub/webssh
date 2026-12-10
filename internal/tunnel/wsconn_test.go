package tunnel

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// wsPair 返回一条包好的连接（被测的一头）和它对面的原始 WebSocket。
func wsPair(t *testing.T) (net.Conn, *websocket.Conn) {
	t.Helper()
	peerCh := make(chan *websocket.Conn, 1)
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			return
		}
		c.SetReadLimit(8 << 20)
		peerCh <- c
		<-done // 处理函数返回会把连接收走
	}))
	t.Cleanup(func() { close(done); srv.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadLimit(1 << 20)
	nc := wsNetConn(c)
	peer := <-peerCh
	t.Cleanup(func() { _ = nc.Close(); _ = peer.CloseNow() })
	return nc, peer
}

func tctx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// 二进制帧就是字节流：一帧可以分几次读完，几帧可以接着读。
func TestWSConnReadsFramesAsStream(t *testing.T) {
	nc, peer := wsPair(t)
	payload := make([]byte, 300<<10)
	_, _ = rand.Read(payload)
	go func() {
		for off := 0; off < len(payload); off += 100 << 10 {
			_ = peer.Write(context.Background(), websocket.MessageBinary, payload[off:off+100<<10])
		}
	}()
	_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	got := make([]byte, len(payload))
	// 用 7 字节的小缓冲开头，逼出"一帧没读完"的情况。
	if _, err := io.ReadFull(nc, got[:7]); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(nc, got[7:]); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("读到的内容和发的不一样")
	}
}

// 每次 Write 是一个二进制帧。
func TestWSConnWritesBinaryFrames(t *testing.T) {
	nc, peer := wsPair(t)
	payload := make([]byte, 200<<10)
	_, _ = rand.Read(payload)
	go func() { _, _ = nc.Write(payload) }()
	typ, data, err := peer.Read(tctx(t))
	if err != nil || typ != websocket.MessageBinary || !bytes.Equal(data, payload) {
		t.Fatalf("对端收到：%v %d 字节 %v", typ, len(data), err)
	}
}

// 『与旧版本兼容』：收到文本帧不断线，字节流不受打扰；登记了回调的话交给它。
func TestWSConnTextFrames(t *testing.T) {
	nc, peer := wsPair(t)
	tc, ok := nc.(textConn)
	if !ok {
		t.Fatal("到 Relay 的连接应当能收发文本帧")
	}
	ctx := tctx(t)
	// 没有登记回调：丢弃。
	_ = peer.Write(ctx, websocket.MessageText, []byte(`{"t":"future-thing"}`))
	_ = peer.Write(ctx, websocket.MessageBinary, []byte("abc"))
	_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 16)
	if n, err := nc.Read(buf); err != nil || string(buf[:n]) != "abc" {
		t.Fatalf("文本帧之后的数据：%q %v", buf[:n], err)
	}
	// 登记之后交给回调，夹在中间的二进制帧照常。
	got := make(chan string, 4)
	tc.OnText(func(b []byte) { got <- string(b) })
	_ = peer.Write(ctx, websocket.MessageText, []byte("one"))
	_ = peer.Write(ctx, websocket.MessageBinary, []byte("def"))
	_ = peer.Write(ctx, websocket.MessageText, []byte("two"))
	if n, err := nc.Read(buf); err != nil || string(buf[:n]) != "def" {
		t.Fatalf("夹在文本帧中间的数据：%q %v", buf[:n], err)
	}
	for _, want := range []string{"one", "two"} {
		select {
		case s := <-got:
			if s != want {
				t.Fatalf("回调收到 %q，应为 %q", s, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("回调没有收到 %q", want)
		}
	}
	// 没人在读字节流的时候，文本帧也要到得了（隧道空闲时 Relay 发来的请求）。
	_ = peer.Write(ctx, websocket.MessageText, []byte("idle"))
	select {
	case s := <-got:
		if s != "idle" {
			t.Fatalf("收到 %q", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("没有人读字节流时文本帧没有送到")
	}
	// 发文本帧。
	if err := tc.SendText(ctx, []byte(`{"t":"sessions"}`)); err != nil {
		t.Fatal(err)
	}
	if typ, data, err := peer.Read(ctx); err != nil || typ != websocket.MessageText || string(data) != `{"t":"sessions"}` {
		t.Fatalf("对端收到：%v %q %v", typ, data, err)
	}
}

// 读的截止时间到了返回超时错误，之后连接还能用（握手时设了截止时间，握完要清掉）。
func TestWSConnReadDeadline(t *testing.T) {
	nc, peer := wsPair(t)
	_ = nc.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	began := time.Now()
	_, err := nc.Read(make([]byte, 8))
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() || !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(began) > 2*time.Second {
		t.Fatalf("应是超时错误：%v（%v）", err, time.Since(began))
	}
	_ = nc.SetDeadline(time.Time{})
	_ = peer.Write(tctx(t), websocket.MessageBinary, []byte("later"))
	buf := make([]byte, 8)
	if n, err := nc.Read(buf); err != nil || string(buf[:n]) != "later" {
		t.Fatalf("超时之后清掉截止时间再读：%q %v", buf[:n], err)
	}
	// 已经在等的 Read，截止时间改到过去时立即返回。
	errCh := make(chan error, 1)
	go func() { _, err := nc.Read(buf); errCh <- err }()
	time.Sleep(50 * time.Millisecond)
	_ = nc.SetReadDeadline(time.Now().Add(-time.Second))
	select {
	case err := <-errCh:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("应是超时错误：%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("改了截止时间，等着的 Read 没有返回")
	}
}

// 对端关闭：Read 返回错误（正常关闭是 EOF），不卡住。
func TestWSConnPeerClose(t *testing.T) {
	nc, peer := wsPair(t)
	go func() { _ = peer.Close(websocket.StatusNormalClosure, "") }()
	_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := nc.Read(make([]byte, 8)); !errors.Is(err, io.EOF) {
		t.Fatalf("对端正常关闭应是 EOF：%v", err)
	}
	nc2, peer2 := wsPair(t)
	_ = peer2.CloseNow()
	_ = nc2.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := nc2.Read(make([]byte, 8)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("对端直接断开应是错误而不是等到超时：%v", err)
	}
}

// Close 立即断开：等着的 Read 返回，之后的读写都是错误，对端也看到断开。
func TestWSConnClose(t *testing.T) {
	nc, peer := wsPair(t)
	errCh := make(chan error, 1)
	go func() { _, err := nc.Read(make([]byte, 8)); errCh <- err }()
	time.Sleep(50 * time.Millisecond)
	began := time.Now()
	if err := nc.Close(); err != nil {
		t.Logf("Close: %v", err)
	}
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("关闭之后 Read 应返回错误")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("关闭之后等着的 Read 没有返回")
	}
	if time.Since(began) > time.Second {
		t.Fatalf("Close 应当立即断开，用了 %v", time.Since(began))
	}
	if _, err := nc.Write([]byte("x")); err == nil {
		t.Fatal("关闭之后 Write 应返回错误")
	}
	if _, err := nc.Read(make([]byte, 1)); err == nil {
		t.Fatal("关闭之后 Read 应返回错误")
	}
	if err := nc.(textConn).SendText(context.Background(), []byte("x")); err == nil {
		t.Fatal("关闭之后 SendText 应返回错误")
	}
	if _, _, err := peer.Read(tctx(t)); err == nil {
		t.Fatal("对端应当看到连接断开")
	}
	_ = nc.Close() // 再关一次不出事
}

// 读、写、发文本帧同时进行（竞态检测下跑）。
func TestWSConnConcurrentUse(t *testing.T) {
	nc, peer := wsPair(t)
	tc := nc.(textConn)
	var texts sync.WaitGroup
	texts.Add(20)
	tc.OnText(func([]byte) { texts.Done() })
	ctx := tctx(t)
	go func() { // 对端：把收到的二进制帧原样发回，文本帧数一数
		for {
			typ, data, err := peer.Read(context.Background())
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				_ = peer.Write(context.Background(), typ, data)
			}
		}
	}()
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_, _ = nc.Write(bytes.Repeat([]byte{byte(i)}, 1000))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = tc.SendText(ctx, []byte("report"))
			_ = peer.Write(ctx, websocket.MessageText, []byte("close"))
		}
	}()
	go func() {
		defer wg.Done()
		_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(nc, make([]byte, 50*1000)); err != nil {
			t.Errorf("读回数据：%v", err)
		}
	}()
	wg.Wait()
	texts.Wait()
}

// 写的截止时间已经过了：返回超时错误，连接不受影响，清掉之后还能写。
func TestWSConnWriteDeadline(t *testing.T) {
	nc, peer := wsPair(t)
	_ = nc.SetWriteDeadline(time.Now().Add(-time.Second))
	if _, err := nc.Write([]byte("late")); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("应是超时错误：%v", err)
	}
	_ = nc.SetWriteDeadline(time.Time{})
	if _, err := nc.Write([]byte("ok")); err != nil {
		t.Fatalf("清掉截止时间之后应当能写：%v", err)
	}
	if typ, data, err := peer.Read(tctx(t)); err != nil || typ != websocket.MessageBinary || string(data) != "ok" {
		t.Fatalf("对端收到：%v %q %v", typ, data, err)
	}
}

// 读的截止时间已经过了：即使有数据等着，也返回超时。
func TestWSConnExpiredReadDeadlineWins(t *testing.T) {
	nc, peer := wsPair(t)
	_ = peer.Write(tctx(t), websocket.MessageBinary, []byte("waiting"))
	time.Sleep(100 * time.Millisecond) // 让这一帧到读协程手里
	_ = nc.SetReadDeadline(time.Now().Add(-time.Second))
	for i := 0; i < 20; i++ {
		if _, err := nc.Read(make([]byte, 16)); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("第 %d 次：应是超时错误，得到 %v", i+1, err)
		}
	}
	_ = nc.SetReadDeadline(time.Time{})
	buf := make([]byte, 16)
	if n, err := nc.Read(buf); err != nil || string(buf[:n]) != "waiting" {
		t.Fatalf("清掉之后数据还在：%q %v", buf[:n], err)
	}
}

// 超过读上限的帧：连接断开，Read 返回错误（到 Relay 的连接上一帧不会超过 1 MiB）。
func TestWSConnOversizedFrame(t *testing.T) {
	nc, peer := wsPair(t)
	go func() { _ = peer.Write(context.Background(), websocket.MessageBinary, make([]byte, 2<<20)) }()
	_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(nc, make([]byte, 2<<20)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("超过上限的帧应当让连接出错：%v", err)
	}
}
