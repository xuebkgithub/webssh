package session

import (
	"bytes"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

// fakeTerm 是可控的终端：测试往 out 写入模拟远端输出，in 记录键盘输入。
type fakeTerm struct {
	pr      *io.PipeReader
	pw      *io.PipeWriter
	mu      sync.Mutex
	in      bytes.Buffer
	sizes   [][2]int
	reads   int
	closed  chan struct{}
	once    sync.Once
	exit    int
	exitErr error
}

func newFake() *fakeTerm {
	pr, pw := io.Pipe()
	return &fakeTerm{pr: pr, pw: pw, closed: make(chan struct{})}
}
func (f *fakeTerm) Read(p []byte) (int, error) {
	n, err := f.pr.Read(p)
	f.mu.Lock()
	f.reads += n
	f.mu.Unlock()
	return n, err
}
func (f *fakeTerm) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.in.Write(p)
}
func (f *fakeTerm) Resize(c, r int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sizes = append(f.sizes, [2]int{c, r})
	return nil
}
func (f *fakeTerm) Wait() (int, error) { return f.exit, f.exitErr }
func (f *fakeTerm) Close() {
	f.once.Do(func() { close(f.closed); f.pw.Close() })
}
func (f *fakeTerm) consumed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func newMgr() *Manager {
	return NewManager(func() time.Duration { return time.Hour })
}

func collect(t *testing.T, sub *Subscriber, n int) []byte {
	t.Helper()
	var out []byte
	deadline := time.After(3 * time.Second)
	for len(out) < n {
		select {
		case ev := <-sub.C:
			if ev.Data == nil {
				t.Fatalf("意外的事件 %+v", ev)
			}
			out = append(out, ev.Data...)
		case <-deadline:
			t.Fatalf("只收到 %d/%d 字节", len(out), n)
		}
	}
	return out
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 300; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}

func TestAttachReplayAndLive(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{Cols: 80, Rows: 24})

	f.pw.Write([]byte("before-attach "))
	waitFor(t, func() bool { return f.consumed() == 14 })

	sub, replay, truncated, err := s.Attach()
	if err != nil || string(replay) != "before-attach " || truncated {
		t.Fatalf("重放不对: %q %v %v", replay, truncated, err)
	}
	f.pw.Write([]byte("live"))
	if got := collect(t, sub, 4); string(got) != "live" {
		t.Fatalf("%q", got)
	}

	// 第二个浏览器同时附着，输入都生效。
	sub2, replay2, _, _ := s.Attach()
	if string(replay2) != "before-attach live" {
		t.Fatalf("%q", replay2)
	}
	f.pw.Write([]byte("X"))
	collect(t, sub, 1)
	collect(t, sub2, 1)
	s.Write([]byte("ls\r"))
	if f.in.String() != "ls\r" {
		t.Fatal("输入没有送达")
	}
	if s.Info().Attached != 2 {
		t.Fatal("附着数不对")
	}
	sub.Detach()
	sub2.Detach()
	if s.Info().Attached != 0 {
		t.Fatal("分离后附着数应为 0")
	}
}

func TestRingTruncation(t *testing.T) {
	m := newMgr()
	m.RingSize = 16
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{})
	f.pw.Write([]byte("0123456789"))
	f.pw.Write([]byte("abcdefghij"))
	waitFor(t, func() bool { return f.consumed() == 20 })
	_, replay, truncated, _ := s.Attach()
	if string(replay) != "456789abcdefghij" || !truncated {
		t.Fatalf("环形缓冲不对: %q truncated=%v", replay, truncated)
	}
}

// 未确认的输出超过上限时停止读取终端；确认后继续。无人附着时不阻塞。
func TestFlowControl(t *testing.T) {
	m := newMgr()
	m.RingSize = 1 << 20
	m.FlowWindow = 100
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{})

	// 无人附着：全部读走。
	chunk := bytes.Repeat([]byte("a"), 50)
	for i := 0; i < 10; i++ {
		f.pw.Write(chunk)
	}
	waitFor(t, func() bool { return f.consumed() == 500 })

	sub, replay, _, _ := s.Attach()
	if len(replay) != 500 {
		t.Fatal(len(replay))
	}
	// 重放的 500 字节还没确认，已经超过上限：后续输出不应被读取。
	done := make(chan struct{})
	go func() {
		for i := 0; i < 10; i++ {
			f.pw.Write(chunk)
		}
		close(done)
	}()
	time.Sleep(150 * time.Millisecond)
	if got := f.consumed(); got > 550 {
		t.Fatalf("超过上限后仍在读取: %d", got)
	}
	// 浏览器逐步确认，读取随之推进，最终全部读完。
	go func() {
		var acked int64
		for ev := range sub.C {
			if ev.Data != nil {
				acked += int64(len(ev.Data))
				sub.Ack(500 + acked)
			}
		}
	}()
	sub.Ack(500)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("确认后没有恢复读取，已读 %d", f.consumed())
	}
}

// 处理太慢的订阅者被断开，不拖住会话，也不让内存无限增长。
func TestSlowSubscriberKicked(t *testing.T) {
	m := newMgr()
	m.FlowWindow = 1 << 30
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{})
	slow, _, _, _ := s.Attach()
	fast, _, _, _ := s.Attach()
	// 每写一次都等快订阅者收到再写下一次。否则在核数少的机器上，
	// 快订阅者可能一直轮不到运行，队列同样被填满，跟着被断开。
	got := make(chan struct{})
	go func() {
		for range fast.C {
			got <- struct{}{}
		}
	}()
	for i := 0; i < subscriberQueue+10; i++ {
		f.pw.Write([]byte("x"))
		select {
		case <-got:
		case <-time.After(3 * time.Second):
			t.Fatalf("快订阅者没有收到第 %d 次输出", i+1)
		}
	}
	waitFor(t, func() bool { return s.Info().Attached == 1 })
	kicked := false
	for len(slow.C) > 0 {
		if ev := <-slow.C; ev.Kicked {
			kicked = true
		}
	}
	if !kicked {
		t.Fatal("慢订阅者应收到断开通知")
	}
}

func TestExitAndResize(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := newFake()
	f.exit = 3
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	sub, _, _, _ := s.Attach()

	// 尺寸变了：直接改。尺寸没变：先少一列再改回，触发重绘。
	s.Resize(100, 30)
	s.Resize(100, 30)
	if len(f.sizes) != 3 || f.sizes[0] != [2]int{100, 30} || f.sizes[1] != [2]int{99, 30} || f.sizes[2] != [2]int{100, 30} {
		t.Fatalf("尺寸序列不对: %v", f.sizes)
	}
	if s.Resize(0, 0) == nil {
		t.Fatal("无效尺寸应被拒绝")
	}

	f.pw.Close()
	select {
	case ev := <-sub.C:
		if ev.Exit == nil || ev.Exit.ExitCode != 3 || !ev.Exit.Exited {
			t.Fatalf("%+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("没有收到退出事件")
	}
	if err := s.Write([]byte("x")); !errors.Is(err, ErrGone) {
		t.Fatal("结束后的输入应被拒绝")
	}
	// 结束后仍可附着查看最后的输出，并立即得到退出事件。
	late, _, _, err := s.Attach()
	if err != nil {
		t.Fatal(err)
	}
	if ev := <-late.C; ev.Exit == nil {
		t.Fatal("后附着的应立即收到退出事件")
	}
}

func TestReap(t *testing.T) {
	keep := 10 * time.Minute
	m := NewManager(func() time.Duration { return keep })
	defer m.Shutdown()
	idle := m.Add(newFake(), Meta{})
	attached := m.Add(newFake(), Meta{})
	sub, _, _, _ := attached.Attach()
	ended := newFake()
	endedS := m.Add(ended, Meta{})
	ended.pw.Close()
	waitFor(t, func() bool { return endedS.Info().Exited })

	m.Reap(time.Now().Add(5 * time.Minute))
	if _, err := m.Get(idle.ID()); err != nil {
		t.Fatal("未到保留时长不应回收")
	}
	if _, err := m.Get(endedS.ID()); !errors.Is(err, ErrGone) {
		t.Fatal("已结束的会话应在一分钟后回收")
	}
	m.Reap(time.Now().Add(11 * time.Minute))
	if _, err := m.Get(idle.ID()); !errors.Is(err, ErrGone) {
		t.Fatal("超过保留时长应回收")
	}
	if _, err := m.Get(attached.ID()); err != nil {
		t.Fatal("有人附着的会话不应回收")
	}
	sub.Detach()
	if m.Close(attached.ID()) != nil || m.Close(attached.ID()) == nil {
		t.Fatal("Close 行为不对")
	}
	if _, _, _, err := attached.Attach(); !errors.Is(err, ErrGone) {
		t.Fatal("关闭后不应再附着")
	}
}

// 会话进程和主进程之间断线后按偏移续传：不重复，也不多丢。
func TestAttachFrom(t *testing.T) {
	m := newMgr()
	m.RingSize = 16
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{})
	f.pw.Write([]byte("0123456789"))
	waitFor(t, func() bool { return f.consumed() == 10 })

	sub, replay, base, err := s.AttachFrom(4)
	if err != nil || string(replay) != "456789" || base != 4 {
		t.Fatalf("从中间续传不对: %q base=%d %v", replay, base, err)
	}
	f.pw.Write([]byte("ab"))
	if got := collect(t, sub, 2); string(got) != "ab" {
		t.Fatalf("%q", got)
	}
	sub.Detach()

	// 对方已经收到全部内容：没有可重放的。偏移比实际还大时按实际算。
	for _, off := range []int64{12, 99} {
		sub, replay, base, _ = s.AttachFrom(off)
		if len(replay) != 0 || base != 12 {
			t.Fatalf("偏移 %d: %q base=%d", off, replay, base)
		}
		sub.Detach()
	}

	// 要的那一段已被覆盖：base 大于请求的偏移，调用方由此知道中间丢了。
	f.pw.Write([]byte("cdefghijkl"))
	waitFor(t, func() bool { return f.consumed() == 22 })
	sub, replay, base, _ = s.AttachFrom(2)
	if string(replay) != "6789abcdefghijkl" || base != 6 || s.Total() != 22 {
		t.Fatalf("覆盖后续传不对: %q base=%d total=%d", replay, base, s.Total())
	}
	sub.Detach()
}

// detachTerm 是由别的进程持有的终端：主进程退出时只断开，不结束它。
type detachTerm struct {
	*fakeTerm
	detached chan struct{}
}

func (d *detachTerm) Detach() { close(d.detached) }

func TestShutdownDetaches(t *testing.T) {
	m := newMgr()
	d := &detachTerm{fakeTerm: newFake(), detached: make(chan struct{})}
	defer d.fakeTerm.Close()
	m.Add(d, Meta{})
	plain := newFake()
	m.Add(plain, Meta{})
	m.Shutdown()
	select {
	case <-d.detached:
	case <-time.After(time.Second):
		t.Fatal("没有调用 Detach")
	}
	select {
	case <-d.closed:
		t.Fatal("由别的进程持有的终端被结束了")
	default:
	}
	select {
	case <-plain.closed:
	case <-time.After(time.Second):
		t.Fatal("普通终端没有被结束")
	}
}
