package hold

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/peerwire"
)

// peerFake 扮演提供会话的一方：每次拨号得到一条内存里的连接，测试拿着另一头。
type peerFake struct {
	mu     sync.Mutex
	froms  []int64       // 每次拨号带的偏移
	conns  chan net.Conn // 测试这一头
	fail   error         // 不为 nil 时拨号直接失败
	ctl    []peerwire.Control
	sizes  []peerwire.Size
	notice []string
}

func newPeerFake() *peerFake { return &peerFake{conns: make(chan net.Conn, 8)} }

func (f *peerFake) dial(ctx context.Context, from int64) (net.Conn, error) {
	f.mu.Lock()
	f.froms = append(f.froms, from)
	err := f.fail
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	a, b := net.Pipe()
	f.conns <- b
	return a, nil
}

func (f *peerFake) events() peerEvents {
	return peerEvents{
		control: func(you, held bool) {
			f.mu.Lock()
			f.ctl = append(f.ctl, peerwire.Control{You: you, Held: held})
			f.mu.Unlock()
		},
		size: func(cols, rows int) {
			f.mu.Lock()
			f.sizes = append(f.sizes, peerwire.Size{Cols: cols, Rows: rows})
			f.mu.Unlock()
		},
		notice: func(text string) {
			f.mu.Lock()
			f.notice = append(f.notice, text)
			f.mu.Unlock()
		},
	}
}

func (f *peerFake) next(t *testing.T) net.Conn {
	t.Helper()
	select {
	case c := <-f.conns:
		return c
	case <-time.After(3 * time.Second):
		t.Fatal("没有等到拨号")
		return nil
	}
}

func (f *peerFake) lastFrom() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.froms[len(f.froms)-1]
}

func (f *peerFake) notices() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.notice...)
}

// hello 以提供的一方的身份发第一帧。
func hello(t *testing.T, c net.Conn, h peerwire.Hello) {
	t.Helper()
	if err := peerwire.WriteJSON(c, peerwire.TypeHello, h); err != nil {
		t.Fatal(err)
	}
}

// readOut 从终端读出至少 n 个字节。
func readOut(t *testing.T, term *peerTerm, n int) string {
	t.Helper()
	got := make(chan string, 1)
	go func() {
		var out []byte
		buf := make([]byte, 4096)
		for len(out) < n {
			k, err := term.Read(buf)
			out = append(out, buf[:k]...)
			if err != nil {
				break
			}
		}
		got <- string(out)
	}()
	select {
	case s := <-got:
		return s
	case <-time.After(3 * time.Second):
		t.Fatalf("没有读到 %d 个字节", n)
		return ""
	}
}

// expect 读对方发来的帧，跳过确认，直到类型为 typ 的一帧。
func expect(t *testing.T, c net.Conn, typ peerwire.Type) []byte {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	defer func() { _ = c.SetReadDeadline(time.Time{}) }()
	for {
		got, payload, err := peerwire.Read(c)
		if err != nil {
			t.Fatalf("等待类型 %d 的帧: %v", typ, err)
		}
		if got == typ {
			return payload
		}
	}
}

func waitTrue(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 300; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("没有等到：" + what)
}

func startPeer(t *testing.T, f *peerFake, keep time.Duration, h peerwire.Hello) (*peerTerm, net.Conn) {
	t.Helper()
	type res struct {
		term *peerTerm
		err  error
	}
	done := make(chan res, 1)
	go func() {
		term, err := newPeerTerm(f.dial, f.events(), keep)
		done <- res{term, err}
	}()
	c := f.next(t)
	hello(t, c, h)
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatal(r.err)
		}
		t.Cleanup(r.term.Close)
		return r.term, c
	case <-time.After(3 * time.Second):
		t.Fatal("接入没有完成")
		return nil, nil
	}
}

func TestPeerTermForwards(t *testing.T) {
	f := newPeerFake()
	term, c := startPeer(t, f, time.Minute, peerwire.Hello{Base: 0, Control: false, Controlled: true, Cols: 120, Rows: 30})
	if f.lastFrom() != 0 {
		t.Fatalf("第一次接入应从 0 开始: %d", f.lastFrom())
	}
	f.mu.Lock()
	if len(f.ctl) != 1 || f.ctl[0] != (peerwire.Control{You: false, Held: true}) || len(f.sizes) != 1 || f.sizes[0] != (peerwire.Size{Cols: 120, Rows: 30}) {
		t.Fatalf("hello 里的角色和尺寸应上报: %+v %+v", f.ctl, f.sizes)
	}
	f.mu.Unlock()

	// 输出，以及对它的确认。
	if err := peerwire.Write(c, peerwire.Data, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if got := readOut(t, term, 5); got != "hello" {
		t.Fatalf("%q", got)
	}
	var ack peerwire.Ack
	if err := peerwire.Decode(expect(t, c, peerwire.TypeAck), &ack); err != nil || ack.Offset != 5 {
		t.Fatalf("应确认到绝对偏移 5: %+v %v", ack, err)
	}

	// 键盘输入、尺寸、接管。
	go func() { _, _ = term.Write([]byte("ls\r")) }()
	if got := string(expect(t, c, peerwire.Data)); got != "ls\r" {
		t.Fatalf("%q", got)
	}
	go func() { _ = term.Resize(100, 40) }()
	var sz peerwire.Size
	if err := peerwire.Decode(expect(t, c, peerwire.TypeResize), &sz); err != nil || sz != (peerwire.Size{Cols: 100, Rows: 40}) {
		t.Fatalf("%+v %v", sz, err)
	}
	go term.TakeControl()
	expect(t, c, peerwire.Take)

	// 对方告知的角色、尺寸变化。
	go func() {
		_ = peerwire.WriteJSON(c, peerwire.TypeControl, peerwire.Control{You: true, Held: true})
		_ = peerwire.WriteJSON(c, peerwire.TypeSize, peerwire.Size{Cols: 90, Rows: 20})
	}()
	waitTrue(t, "角色和尺寸变化上报", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.ctl) == 2 && f.ctl[1].You && len(f.sizes) == 2 && f.sizes[1].Cols == 90
	})
}

func TestPeerTermReattachesFromOffset(t *testing.T) {
	f := newPeerFake()
	term, c := startPeer(t, f, time.Minute, peerwire.Hello{Base: 1000})
	_ = peerwire.Write(c, peerwire.Data, []byte("abcde"))
	readOut(t, term, 5)

	// 连接断了：提示"正在重新接上"，带着已收到的绝对偏移重拨。
	_ = c.Close()
	c2 := f.next(t)
	if f.lastFrom() != 1005 {
		t.Fatalf("重新接上应带已收到的偏移 1005，实际 %d", f.lastFrom())
	}
	waitTrue(t, "中断的提示", func() bool {
		n := f.notices()
		return len(n) > 0 && strings.Contains(n[len(n)-1], "正在重新接上")
	})
	// 中断期间的输入被丢弃，不报错也不阻塞。
	if n, err := term.Write([]byte("lost")); err != nil || n != 4 {
		t.Fatalf("%d %v", n, err)
	}

	hello(t, c2, peerwire.Hello{Base: 1005})
	go func() { _ = peerwire.Write(c2, peerwire.Data, []byte("fgh")) }()
	if got := readOut(t, term, 3); got != "fgh" {
		t.Fatalf("接上后应从断开的位置继续，读到 %q", got)
	}
	waitTrue(t, "提示消除", func() bool {
		n := f.notices()
		return len(n) > 0 && n[len(n)-1] == ""
	})
}

func TestPeerTermMarksLostOutput(t *testing.T) {
	f := newPeerFake()
	term, c := startPeer(t, f, time.Minute, peerwire.Hello{Base: 0})
	_ = peerwire.Write(c, peerwire.Data, []byte("abc"))
	readOut(t, term, 3)
	_ = c.Close()
	c2 := f.next(t)
	// 对方的缓冲已经越过了我们的位置：从 500 开始。
	hello(t, c2, peerwire.Hello{Base: 500})
	go func() { _ = peerwire.Write(c2, peerwire.Data, []byte("xyz")) }()
	out := readOut(t, term, len(lostOutputMark)+3)
	if !strings.HasPrefix(out, lostOutputMark) || !strings.HasSuffix(out, "xyz") {
		t.Fatalf("应先插入一行提示再继续: %q", out)
	}
	var ack peerwire.Ack
	_ = peerwire.Decode(expect(t, c2, peerwire.TypeAck), &ack)
	if ack.Offset != 503 {
		t.Fatalf("确认的应是对方的绝对偏移 503: %d", ack.Offset)
	}
}

func TestPeerTermExit(t *testing.T) {
	f := newPeerFake()
	term, c := startPeer(t, f, time.Minute, peerwire.Hello{})
	go func() { _ = peerwire.WriteJSON(c, peerwire.TypeExit, peerwire.Exit{Code: 3}) }()
	buf := make([]byte, 16)
	if _, err := term.Read(buf); err != io.EOF {
		t.Fatalf("会话结束后读应返回 EOF: %v", err)
	}
	if code, err := term.Wait(); code != 3 || err != nil {
		t.Fatalf("%d %v", code, err)
	}
	// 结束了就不再重拨。
	select {
	case <-f.conns:
		t.Fatal("会话结束后不该再拨")
	case <-time.After(150 * time.Millisecond):
	}
}

func TestPeerTermStopsWhenSessionGone(t *testing.T) {
	f := newPeerFake()
	term, c := startPeer(t, f, time.Minute, peerwire.Hello{})
	f.mu.Lock()
	f.fail = &peerFinal{reason: "对方的会话已不存在"}
	f.mu.Unlock()
	_ = c.Close()
	buf := make([]byte, 16)
	if _, err := term.Read(buf); err != io.EOF {
		t.Fatalf("%v", err)
	}
	if _, err := term.Wait(); err == nil || !strings.Contains(err.Error(), "对方的会话已不存在") {
		t.Fatalf("应带上结束的原因: %v", err)
	}
}

func TestPeerTermGoneFrames(t *testing.T) {
	// 被判为太慢：重新接上。
	f := newPeerFake()
	_, c := startPeer(t, f, time.Minute, peerwire.Hello{})
	go func() { _ = peerwire.WriteJSON(c, peerwire.TypeGone, peerwire.Gone{Reason: peerwire.ReasonSlow}) }()
	f.next(t)

	// 对方关掉了开关：结束，带原因。
	f2 := newPeerFake()
	term, c2 := startPeer(t, f2, time.Minute, peerwire.Hello{})
	go func() { _ = peerwire.WriteJSON(c2, peerwire.TypeGone, peerwire.Gone{Reason: peerwire.ReasonDisabled}) }()
	buf := make([]byte, 16)
	if _, err := term.Read(buf); err != io.EOF {
		t.Fatalf("%v", err)
	}
	if _, err := term.Wait(); err == nil || !strings.Contains(err.Error(), "不再允许") {
		t.Fatalf("%v", err)
	}
}

func TestPeerTermGivesUpAfterKeep(t *testing.T) {
	f := newPeerFake()
	term, c := startPeer(t, f, 200*time.Millisecond, peerwire.Hello{})
	f.mu.Lock()
	f.fail = errors.New("连不上")
	f.mu.Unlock()
	_ = c.Close()
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 16)
		_, err := term.Read(buf)
		done <- err
	}()
	select {
	case err := <-done:
		if err != io.EOF {
			t.Fatalf("%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("超过保留时长后应当结束")
	}
	if _, err := term.Wait(); err == nil {
		t.Fatal("应带上结束的原因")
	}
}

func TestPeerTermFirstDialFails(t *testing.T) {
	f := newPeerFake()
	f.fail = &peerFinal{reason: "对方没有允许"}
	if _, err := newPeerTerm(f.dial, f.events(), time.Minute); err == nil || !strings.Contains(err.Error(), "对方没有允许") {
		t.Fatalf("第一次就接不上应直接报错: %v", err)
	}
}

// 对方给的起点比我们要的还靠前：它那边的偏移还没对上（主进程刚接回会话），这一次不能用，
// 否则已经显示过的内容会再来一遍。过一会儿再接。
func TestPeerTermRejectsHelloBehindOffset(t *testing.T) {
	f := newPeerFake()
	term, c := startPeer(t, f, time.Minute, peerwire.Hello{Base: 1000})
	_ = peerwire.Write(c, peerwire.Data, []byte("abcde"))
	readOut(t, term, 5)
	_ = c.Close()
	c2 := f.next(t)
	hello(t, c2, peerwire.Hello{Base: 0})
	// 这一条被放弃，随后重拨，带的还是 1005。
	c3 := f.next(t)
	if f.lastFrom() != 1005 {
		t.Fatalf("重拨应仍带 1005: %d", f.lastFrom())
	}
	hello(t, c3, peerwire.Hello{Base: 1005})
	go func() { _ = peerwire.Write(c3, peerwire.Data, []byte("fgh")) }()
	if got := readOut(t, term, 3); got != "fgh" {
		t.Fatalf("%q", got)
	}
}

// 关闭时正在等对方的第一帧：不能挂着等，更不能之后又把这条连接用起来。
func TestPeerTermCloseWhileWaitingForHello(t *testing.T) {
	f := newPeerFake()
	term, c := startPeer(t, f, time.Minute, peerwire.Hello{})
	_ = c.Close()
	c2 := f.next(t) // 重拨上来了，但我们不发 hello
	term.Close()
	// 我们这一头应当很快读到对方关了连接。
	_ = c2.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := c2.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("关闭后应当立刻断开正在等 hello 的连接: %v", err)
	}
}
