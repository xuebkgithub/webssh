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

	// 第二个浏览器同时附着。Session.Write 不看角色；按角色放行的是 Subscriber.Write。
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

// 另一台 Agent 打开的本机终端和别的会话走同一条回收路径：打开者不再回来、本机也没人附着，
// 超过保留时长就回收；还有人附着就不回收。
func TestReapOpenedByPeer(t *testing.T) {
	keep := 30 * time.Minute
	m := NewManager(func() time.Duration { return keep })
	defer m.Shutdown()
	abandoned := m.Add(newFake(), Meta{Kind: "local", Path: "local", Opener: "n-aaaaaaaaaaaa"})
	inUse := m.Add(newFake(), Meta{Kind: "local", Path: "local", Opener: "n-aaaaaaaaaaaa"})
	sub, _, _, _ := inUse.Attach()
	defer sub.Detach()
	if got := abandoned.Info().Opener; got != "n-aaaaaaaaaaaa" {
		t.Fatalf("会话信息应带着打开者: %q", got)
	}
	m.Reap(time.Now().Add(29 * time.Minute))
	if _, err := m.Get(abandoned.ID()); err != nil {
		t.Fatal("未到保留时长不应回收")
	}
	m.Reap(time.Now().Add(31 * time.Minute))
	if _, err := m.Get(abandoned.ID()); !errors.Is(err, ErrGone) {
		t.Fatal("打开者不再回来、无人附着，超过保留时长应回收")
	}
	if _, err := m.Get(inUse.ID()); err != nil {
		t.Fatal("还有人附着的不应回收")
	}
}

// AttachedExcept 数的是此刻还在会话里的订阅者：已经分离或被踢掉的不算，也不会被多减一次。
func TestAttachedExcept(t *testing.T) {
	m := NewManager(func() time.Duration { return time.Minute })
	defer m.Shutdown()
	s := m.Add(newFake(), Meta{})
	a, _, _, _ := s.Attach()
	b, _, _, _ := s.Attach()
	only := func(want *Subscriber) func(*Subscriber) bool {
		return func(sub *Subscriber) bool { return sub == want }
	}
	if n := s.AttachedExcept(only(b)); n != 1 {
		t.Fatalf("两个附着，不算其中一个，应为 1，实际 %d", n)
	}
	if n := s.AttachedExcept(func(*Subscriber) bool { return false }); n != 2 {
		t.Fatalf("都算应为 2，实际 %d", n)
	}
	b.Detach()
	if n := s.AttachedExcept(only(b)); n != 1 {
		t.Fatalf("已经分离的不该被再减一次，应为 1，实际 %d", n)
	}
	a.Detach()
	if n := s.AttachedExcept(only(b)); n != 0 {
		t.Fatalf("没有附着应为 0，实际 %d", n)
	}
}

func TestReap(t *testing.T) {
	keep := 10 * time.Minute
	m := NewManager(func() time.Duration { return keep })
	defer m.Shutdown()
	idle := m.Add(newFake(), Meta{})
	busy := m.Add(newFake(), Meta{})
	working := true
	m.Busy = func(id string) bool { return working && id == busy.ID() }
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
	if _, err := m.Get(busy.ID()); err != nil {
		t.Fatal("还有任务在跑的会话不应回收")
	}
	// 忙完以后重新计时：再过一个保留时长才回收。
	working = false
	m.Reap(time.Now().Add(16 * time.Minute))
	if _, err := m.Get(busy.ID()); err != nil {
		t.Fatal("忙完以后应该重新计时")
	}
	m.Reap(time.Now().Add(22 * time.Minute))
	if _, err := m.Get(busy.ID()); !errors.Is(err, ErrGone) {
		t.Fatal("忙完又过了保留时长应回收")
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

// ---- 控制端与旁观端 ----

func nextEvent(t *testing.T, sub *Subscriber) Event {
	t.Helper()
	select {
	case ev := <-sub.C:
		return ev
	case <-time.After(3 * time.Second):
		t.Fatal("没有等到事件")
		return Event{}
	}
}

func noEvent(t *testing.T, sub *Subscriber) {
	t.Helper()
	select {
	case ev := <-sub.C:
		t.Fatalf("不该有事件: %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
}

func (f *fakeTerm) input() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.in.String()
}

func (f *fakeTerm) lastSize() [2]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sizes) == 0 {
		return [2]int{}
	}
	return f.sizes[len(f.sizes)-1]
}

func attachAs(t *testing.T, s *Session, client string) *Subscriber {
	t.Helper()
	sub, _, _, err := s.AttachAs(client)
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

func TestFirstAttachControls(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	s := m.Add(newFake(), Meta{Cols: 120, Rows: 30})
	if s.Info().Controlled {
		t.Fatal("没人附着时不该有控制端")
	}
	a := attachAs(t, s, "")
	if !a.Controls() || !s.Info().Controlled {
		t.Fatal("第一个附着的应是控制端")
	}
	b := attachAs(t, s, "")
	if b.Controls() {
		t.Fatal("第二个附着的应是旁观端")
	}
	if !a.Controls() {
		t.Fatal("有人旁观不该影响控制端")
	}
	noEvent(t, a)
	noEvent(t, b)
}

func TestOnlyControllerInputReachesTerminal(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	a := attachAs(t, s, "")
	b := attachAs(t, s, "")
	if err := b.Write([]byte("echo viewer\r")); err != nil {
		t.Fatalf("旁观端的输入应被丢弃而不是报错: %v", err)
	}
	if got := f.input(); got != "" {
		t.Fatalf("旁观端的输入到了终端: %q", got)
	}
	if err := a.Write([]byte("ls\r")); err != nil {
		t.Fatal(err)
	}
	if got := f.input(); got != "ls\r" {
		t.Fatalf("控制端的输入没有送达: %q", got)
	}
	// 旁观端照常收到输出。
	_, _ = f.pw.Write([]byte("out"))
	collect(t, a, 3)
	collect(t, b, 3)
}

func TestOnlyControllerResizes(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{Cols: 120, Rows: 30})
	a := attachAs(t, s, "")
	b := attachAs(t, s, "")
	if err := b.Resize(80, 24); err != nil {
		t.Fatalf("旁观端的尺寸应被忽略而不是报错: %v", err)
	}
	if got := f.lastSize(); got != ([2]int{}) {
		t.Fatalf("旁观端改了终端尺寸: %v", got)
	}
	if i := s.Info(); i.Cols != 120 || i.Rows != 30 {
		t.Fatalf("会话记的尺寸变了: %dx%d", i.Cols, i.Rows)
	}
	if err := a.Resize(100, 40); err != nil {
		t.Fatal(err)
	}
	if got := f.lastSize(); got != ([2]int{100, 40}) {
		t.Fatalf("控制端的尺寸没有生效: %v", got)
	}
	ev := nextEvent(t, b)
	if ev.Size == nil || ev.Size.Cols != 100 || ev.Size.Rows != 40 {
		t.Fatalf("旁观端应收到新尺寸: %+v", ev)
	}
	noEvent(t, a)
}

func wantControl(t *testing.T, sub *Subscriber, you, held bool) {
	t.Helper()
	ev := nextEvent(t, sub)
	if ev.Control == nil || ev.Control.You != you || ev.Control.Held != held {
		t.Fatalf("应收到角色变化 you=%v held=%v，实际 %+v（%+v）", you, held, ev, ev.Control)
	}
}

func TestTakeControl(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	a := attachAs(t, s, "")
	b := attachAs(t, s, "")
	c := attachAs(t, s, "")

	if !b.Take() {
		t.Fatal("旁观端接管应该有变化")
	}
	if !b.Controls() || a.Controls() {
		t.Fatal("接管后角色不对")
	}
	wantControl(t, b, true, true)
	wantControl(t, a, false, true)
	// 第三个本来就是旁观端，会话也一直有控制端：它没有什么变化。
	noEvent(t, c)

	// 输入换了一边。
	_ = a.Write([]byte("a"))
	_ = b.Write([]byte("b"))
	if got := f.input(); got != "b" {
		t.Fatalf("接管后只有新的控制端的输入该到达终端: %q", got)
	}
	// 原控制端没有被断开，照常收到输出。
	_, _ = f.pw.Write([]byte("x"))
	collect(t, a, 1)
}

func TestTakeByControllerIsNoop(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	s := m.Add(newFake(), Meta{Cols: 80, Rows: 24})
	a := attachAs(t, s, "")
	b := attachAs(t, s, "")
	if a.Take() {
		t.Fatal("控制端自己接管不该有变化")
	}
	noEvent(t, a)
	noEvent(t, b)
}

func TestControllerLeaves(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	a := attachAs(t, s, "")
	b := attachAs(t, s, "")
	c := attachAs(t, s, "")

	a.Detach()
	if s.Info().Controlled {
		t.Fatal("控制端离开后不该还有控制端")
	}
	if b.Controls() || c.Controls() {
		t.Fatal("不该自动指定新的控制端")
	}
	wantControl(t, b, false, false)
	wantControl(t, c, false, false)
	_ = b.Write([]byte("nobody"))
	if got := f.input(); got != "" {
		t.Fatalf("没有控制端时谁的输入都不该到达终端: %q", got)
	}

	// 第一个接管的成为控制端，另一个旁观端得知又有控制端了。
	if !c.Take() {
		t.Fatal("没有控制端时接管应该有变化")
	}
	wantControl(t, c, true, true)
	wantControl(t, b, false, true)
}

func TestNextAttachControlsWhenVacant(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	s := m.Add(newFake(), Meta{Cols: 80, Rows: 24})
	a := attachAs(t, s, "")
	b := attachAs(t, s, "")
	a.Detach()
	wantControl(t, b, false, false)

	c := attachAs(t, s, "")
	if !c.Controls() || b.Controls() {
		t.Fatal("没有控制端时，下一个附着的应是控制端")
	}
	wantControl(t, b, false, true)
	// 新附着的从附着结果里知道自己的角色，不另发事件。
	noEvent(t, c)
}

func TestDetachedViewerDoesNotAffectControl(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	s := m.Add(newFake(), Meta{Cols: 80, Rows: 24})
	a := attachAs(t, s, "")
	b := attachAs(t, s, "")
	b.Detach()
	if !a.Controls() {
		t.Fatal("旁观端离开不该影响控制端")
	}
	noEvent(t, a)
	if b.Take() || b.Controls() {
		t.Fatal("已经分离的订阅者不能接管")
	}
}

func TestKickedControllerLeaves(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	a := attachAs(t, s, "") // 控制端，从不读取
	b := attachAs(t, s, "")
	// b 一直在读并确认，所以流量控制不会停住；a 的队列会被塞满而被断开。
	go func() {
		var n int64
		for ev := range b.C {
			if ev.Data != nil {
				n += int64(len(ev.Data))
				b.Ack(n)
			}
			if ev.Kicked || (ev.Control != nil && !ev.Control.Held) {
				return
			}
		}
	}()
	chunk := bytes.Repeat([]byte("x"), 16)
	for i := 0; i < subscriberQueue+50; i++ {
		_, _ = f.pw.Write(chunk)
	}
	waitFor(t, func() bool { return !s.Info().Controlled })
	if a.Controls() {
		t.Fatal("被断开的订阅者不该还是控制端")
	}
}

func TestSameClientInheritsControl(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	old := attachAs(t, s, "tab-1")
	viewer := attachAs(t, s, "tab-2")
	if viewer.Controls() {
		t.Fatal("不同标签页不能靠标识拿到控制权")
	}

	// 同一个标签页断线后重新附着，旧的那条连接还没被发现已断。
	again := attachAs(t, s, "tab-1")
	if !again.Controls() || old.Controls() {
		t.Fatal("同一个标签页重新附着应接过控制权")
	}
	wantControl(t, old, false, true)
	noEvent(t, again)
	noEvent(t, viewer)
	_ = again.Write([]byte("k"))
	_ = old.Write([]byte("stale"))
	if got := f.input(); got != "k" {
		t.Fatalf("只有新连接的输入该到达终端: %q", got)
	}
}

func TestEmptyClientNeverInherits(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	s := m.Add(newFake(), Meta{Cols: 80, Rows: 24})
	a := attachAs(t, s, "")
	b := attachAs(t, s, "")
	if b.Controls() || !a.Controls() {
		t.Fatal("没带标识的连接不该互相接过控制权")
	}
}

func TestSameClientAsViewerStaysViewer(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	s := m.Add(newFake(), Meta{Cols: 80, Rows: 24})
	a := attachAs(t, s, "tab-1")
	attachAs(t, s, "tab-2")
	again := attachAs(t, s, "tab-2")
	if again.Controls() || !a.Controls() {
		t.Fatal("旁观端的标签页重新附着仍是旁观端")
	}
}

func TestClientIrrelevantWhenVacant(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	s := m.Add(newFake(), Meta{Cols: 80, Rows: 24})
	a := attachAs(t, s, "tab-1")
	a.Detach()
	b := attachAs(t, s, "tab-9")
	if !b.Controls() {
		t.Fatal("没有控制端时，附着的就是控制端，和标识无关")
	}
}

// 接管的一方自己的队列是满的：通知它"你是控制端了"时它被断开，等于刚接管就离开。
// 其余订阅者最后得知的必须是"没有控制端"，Take 也要如实返回没有接管成。
func TestTakeByStuckSubscriber(t *testing.T) {
	for round := 0; round < 20; round++ {
		m := newMgr()
		f := newFake()
		s := m.Add(f, Meta{Cols: 80, Rows: 24})
		a := attachAs(t, s, "")
		x := attachAs(t, s, "") // 从不读取
		b := attachAs(t, s, "")
		// a、b 边读边确认，记下各自最后一条角色变化；x 的队列被塞满，但还没有溢出。
		// 读到什么时候为止由下面明说（settled），不靠"一阵子没有新事件"来猜：机器慢的时候，
		// 从它们读完到接管之间隔多久说不准，固定的空闲时限会让读的一方在接管之前就收工，
		// 报上来的是"什么都没看到"。
		last := make(chan *ControlState, 2)
		settled := make(chan struct{})
		for _, sub := range []*Subscriber{a, b} {
			go func() {
				var seen *ControlState
				var n int64
				handle := func(ev Event) {
					if ev.Data != nil {
						n += int64(len(ev.Data))
						sub.Ack(n)
					}
					if ev.Control != nil {
						seen = ev.Control
					}
				}
				for {
					select {
					case ev := <-sub.C:
						handle(ev)
					case <-settled:
						// 接管已经做完，它引起的事件都已经在队列里：读空就是最后的状态。
						for {
							select {
							case ev := <-sub.C:
								handle(ev)
							default:
								last <- seen
								return
							}
						}
					}
				}
			}()
		}
		for i := 0; i < subscriberQueue; i++ {
			_, _ = f.pw.Write([]byte("x"))
		}
		waitFor(t, func() bool { return len(x.C) == subscriberQueue })
		// a、b 要已经把这些输出读完：它们的队列和 x 的一样长，读的一方还没被调度到的话也是满的，
		// 那样接管时的通知它们同样收不下，会和 x 一起被断开，这个测试要看的就不是它了。
		waitFor(t, func() bool { return len(a.C) == 0 && len(b.C) == 0 })

		if x.Take() {
			t.Fatalf("第 %d 轮：接管的一方当场被断开，不该算接管成功", round)
		}
		if s.Info().Controlled || x.Controls() {
			t.Fatalf("第 %d 轮：不该有控制端", round)
		}
		close(settled)
		for i := 0; i < 2; i++ {
			if c := <-last; c == nil || c.You || c.Held {
				t.Fatalf("第 %d 轮：其余订阅者最后应得知没有控制端，实际 %+v", round, c)
			}
		}
		m.Shutdown()
	}
}

// 控制端改尺寸的同时被接管：旁观端不该收到已经不是控制端的那一方广播的尺寸。
func TestResizeBroadcastsCurrentSize(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	s := m.Add(newFake(), Meta{Cols: 80, Rows: 24})
	a := attachAs(t, s, "")
	b := attachAs(t, s, "")
	if err := a.Resize(100, 40); err != nil {
		t.Fatal(err)
	}
	ev := nextEvent(t, b)
	if ev.Size == nil || *ev.Size != (Size{Cols: 100, Rows: 40}) {
		t.Fatalf("%+v", ev)
	}
	// 尺寸不合理：不调整，也不广播。
	if err := a.Resize(1, 0); err == nil {
		t.Fatal("不合理的尺寸应报错")
	}
	noEvent(t, b)
}

// ---- 绝对偏移 ----

// originTerm 是带起点的终端：它的第 0 个字节在整个会话的输出里是第 origin 个
// （主进程重启后接回的会话，前面那些输出不在这个进程里）。
type originTerm struct {
	*fakeTerm
	origin int64
}

func (o *originTerm) Origin() int64 { return o.origin }

func TestAttachAsFromWithoutOrigin(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	_, _ = f.pw.Write([]byte("0123456789"))
	waitFor(t, func() bool { return s.Total() == 10 })

	sub, replay, base, err := s.AttachAsFrom("", 4)
	if err != nil || base != 4 || string(replay) != "456789" {
		t.Fatalf("%q base=%d %v", replay, base, err)
	}
	if !sub.Controls() {
		t.Fatal("没有控制端时附着的应是控制端")
	}
	// 偏移超过当前位置：从当前位置开始，没有重放。
	_, replay, base, _ = s.AttachAsFrom("", 99)
	if base != 10 || len(replay) != 0 {
		t.Fatalf("%q base=%d", replay, base)
	}
}

func TestAttachAsFromWithOrigin(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := &originTerm{fakeTerm: newFake(), origin: 1000}
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	_, _ = f.pw.Write([]byte("0123456789"))
	waitFor(t, func() bool { return s.Total() == 10 })

	// 绝对偏移 1004 是这个进程里的第 4 个字节。
	_, replay, base, err := s.AttachAsFrom("", 1004)
	if err != nil || base != 1004 || string(replay) != "456789" {
		t.Fatalf("%q base=%d %v", replay, base, err)
	}
	// 早于起点：那些输出不在这里了，从起点开始，base 大于请求的偏移。
	_, replay, base, _ = s.AttachAsFrom("", 500)
	if base != 1000 || string(replay) != "0123456789" {
		t.Fatalf("%q base=%d", replay, base)
	}
	// 从头附着（偏移 0）也一样。
	_, replay, base, _ = s.AttachAsFrom("", 0)
	if base != 1000 || string(replay) != "0123456789" {
		t.Fatalf("%q base=%d", replay, base)
	}
}

func TestAttachAsFromBehindRing(t *testing.T) {
	m := newMgr()
	m.RingSize = 8
	defer m.Shutdown()
	f := &originTerm{fakeTerm: newFake(), origin: 100}
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	_, _ = f.pw.Write([]byte("0123456789ab"))
	waitFor(t, func() bool { return s.Total() == 12 })
	// 缓冲只留得住最后 8 个字节：绝对偏移 104 起。要求 102 的拿到的是 104 起的。
	_, replay, base, _ := s.AttachAsFrom("", 102)
	if base != 104 || string(replay) != "456789ab" {
		t.Fatalf("%q base=%d", replay, base)
	}
}

func TestAttachAsFromKeepsClientRule(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	s := m.Add(newFake(), Meta{Cols: 80, Rows: 24})
	old, _, _, _ := s.AttachAsFrom("peer-1", 0)
	again, _, _, _ := s.AttachAsFrom("peer-1", 0)
	if !again.Controls() || old.Controls() {
		t.Fatal("同一个标识重新附着应接过控制权")
	}
}

// ---- 上游的控制权 ----
// 接入另一台 Agent 上的会话时，本机在对方那里是不是控制端（上游），和本机的几个浏览器之间
// 谁是控制端（本机），是两件事。能输入的条件是两边都是。

// takerTerm 记下被要求向上游接管了几次。
type takerTerm struct {
	*fakeTerm
	takes int
}

func (k *takerTerm) TakeControl() {
	k.mu.Lock()
	k.takes++
	k.mu.Unlock()
}
func (k *takerTerm) taken() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.takes
}

func TestUpstreamViewerBlocksInput(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := &takerTerm{fakeTerm: newFake()}
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	s.SetUpstream(ControlState{You: false, Held: true})
	a := attachAs(t, s, "")
	if a.Controls() {
		t.Fatal("本机在对方那里是旁观端时，本机的浏览器都不是控制端")
	}
	if st := a.State(); st.You || !st.Held {
		t.Fatalf("应显示为别处在控制: %+v", st)
	}
	if !s.Info().Controlled {
		t.Fatal("会话在对方那里有控制端")
	}
	_ = a.Write([]byte("x"))
	_ = a.Resize(100, 40)
	if f.input() != "" || f.lastSize() != ([2]int{}) {
		t.Fatal("旁观时输入和尺寸都不该送往上游")
	}
}

func TestUpstreamGrantAndRevoke(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := &takerTerm{fakeTerm: newFake()}
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	s.SetUpstream(ControlState{You: false, Held: true})
	a := attachAs(t, s, "") // 本机的控制端
	b := attachAs(t, s, "") // 本机的旁观端
	noEvent(t, a)
	noEvent(t, b)

	// 上游把控制权给了本机：本机的控制端能输入了，本机的旁观端没有变化。
	s.SetUpstream(ControlState{You: true, Held: true})
	wantControl(t, a, true, true)
	noEvent(t, b)
	_ = a.Write([]byte("k"))
	_ = b.Write([]byte("no"))
	if f.input() != "k" {
		t.Fatalf("%q", f.input())
	}

	// 上游的控制权被别处接管。
	s.SetUpstream(ControlState{You: false, Held: true})
	wantControl(t, a, false, true)
	noEvent(t, b)

	// 上游没有控制端了。
	s.SetUpstream(ControlState{You: false, Held: false})
	wantControl(t, a, false, false)
	wantControl(t, b, false, false)
	if s.Info().Controlled {
		t.Fatal("上游没有控制端")
	}
	// 相同的状态再来一次：不重复通知。
	s.SetUpstream(ControlState{You: false, Held: false})
	noEvent(t, a)
	noEvent(t, b)
}

func TestTakeAsksUpstream(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := &takerTerm{fakeTerm: newFake()}
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	s.SetUpstream(ControlState{You: false, Held: true})
	a := attachAs(t, s, "")
	b := attachAs(t, s, "")

	// 本机的控制端接管：本机这一层没有变化，但要向上游要控制权。
	if !a.Take() {
		t.Fatal("向上游要控制权也算有变化")
	}
	if f.taken() != 1 {
		t.Fatalf("应向上游接管一次，实际 %d 次", f.taken())
	}
	noEvent(t, a)

	// 本机的旁观端接管：本机这一层换人，同样向上游要。上游还没给，所以谁都不是控制端。
	if !b.Take() || f.taken() != 2 {
		t.Fatalf("takes=%d", f.taken())
	}
	if a.Controls() || b.Controls() {
		t.Fatal("上游还没给控制权")
	}
	s.SetUpstream(ControlState{You: true, Held: true})
	wantControl(t, b, true, true)
	if a.Controls() {
		t.Fatal("本机这一层的控制端已经换成 b")
	}

	// 上游已经是本机：再接管只是本机换人，不再向上游要。
	if !a.Take() || f.taken() != 2 {
		t.Fatalf("takes=%d", f.taken())
	}
	wantControl(t, a, true, true)
	wantControl(t, b, false, true)
}

func TestUpstreamHeldByUsButNoLocalController(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := &takerTerm{fakeTerm: newFake()}
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	s.SetUpstream(ControlState{You: true, Held: true})
	a := attachAs(t, s, "")
	b := attachAs(t, s, "")
	a.Detach()
	// 本机在上游是控制端，但本机没有哪个浏览器是控制端：对 b 来说现在没有人能输入。
	wantControl(t, b, false, false)
}

func TestUpstreamSize(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := &takerTerm{fakeTerm: newFake()}
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	s.SetUpstream(ControlState{You: false, Held: true})
	a := attachAs(t, s, "")
	s.SetUpstreamSize(132, 43)
	ev := nextEvent(t, a)
	if ev.Size == nil || *ev.Size != (Size{Cols: 132, Rows: 43}) {
		t.Fatalf("%+v", ev)
	}
	if i := s.Info(); i.Cols != 132 || i.Rows != 43 {
		t.Fatalf("%dx%d", i.Cols, i.Rows)
	}
	if f.lastSize() != ([2]int{}) {
		t.Fatal("上游告知的尺寸不该再发回上游")
	}
	// 尺寸没变、或者不合理：不通知。
	s.SetUpstreamSize(132, 43)
	s.SetUpstreamSize(0, 0)
	noEvent(t, a)
}

// ---- 输出中间有一段丢了 ----
// 主进程和会话进程之间断开得太久，会话进程的缓冲已经越过了主进程收到的位置：中间那段
// 输出再也拿不到。丢掉的字节仍然占着偏移，缓冲里它之前的内容也不能再重放。

func TestSkipKeepsOffsetsAndDropsOldReplay(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	_, _ = f.pw.Write([]byte("0123456789"))
	waitFor(t, func() bool { return s.Total() == 10 })
	a := attachAs(t, s, "")
	a.Ack(10)

	s.Skip(100)
	if s.Total() != 110 {
		t.Fatalf("丢掉的字节仍然占着偏移: %d", s.Total())
	}
	_, _ = f.pw.Write([]byte("abc"))
	collect(t, a, 3)

	// 从缺口之前的位置附着：缺口之前的内容不再重放，从缺口之后开始，base 说明了这一点。
	_, replay, base, _ := s.AttachAsFrom("", 4)
	if base != 110 || string(replay) != "abc" {
		t.Fatalf("%q base=%d", replay, base)
	}
	// 从缺口之后的位置附着：照常。
	_, replay, base, _ = s.AttachAsFrom("", 111)
	if base != 111 || string(replay) != "bc" {
		t.Fatalf("%q base=%d", replay, base)
	}
}

func TestSkipDoesNotStallFlowControl(t *testing.T) {
	m := newMgr()
	m.FlowWindow = 64
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	a := attachAs(t, s, "")
	// 丢掉的那段比流量控制的窗口大得多：它没有人能确认，不该因此停住读取。
	s.Skip(10000)
	_, _ = f.pw.Write([]byte("after"))
	if got := collect(t, a, 5); string(got) != "after" {
		t.Fatalf("%q", got)
	}
	a.Ack(5)
	done := make(chan struct{})
	go func() {
		_, _ = f.pw.Write([]byte("more"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("跳过一段之后读取停住了")
	}
	collect(t, a, 4)
}

func TestSkipWrapsRingCorrectly(t *testing.T) {
	m := newMgr()
	m.RingSize = 8
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	_, _ = f.pw.Write([]byte("0123456789ab"))
	waitFor(t, func() bool { return s.Total() == 12 })
	s.Skip(5) // 偏移到 17
	_, _ = f.pw.Write([]byte("xy"))
	waitFor(t, func() bool { return s.Total() == 19 })
	_, replay, base, _ := s.AttachAsFrom("", 0)
	if base != 17 || string(replay) != "xy" {
		t.Fatalf("缺口之后还没写满一圈: %q base=%d", replay, base)
	}
	_, _ = f.pw.Write([]byte("ABCDEFGHIJ")) // 再写 10 个，绕过一圈
	waitFor(t, func() bool { return s.Total() == 29 })
	_, replay, base, _ = s.AttachAsFrom("", 0)
	if base != 21 || string(replay) != "CDEFGHIJ" {
		t.Fatalf("绕过一圈之后: %q base=%d", replay, base)
	}
}

// CloseWith：带原因的关闭。附着的一方在退出事件里看到这个原因；普通的 Close 不带。
func TestCloseWithReason(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	exitOf := func(sub *Subscriber) *Info {
		t.Helper()
		for {
			select {
			case ev := <-sub.C:
				if ev.Exit != nil {
					return ev.Exit
				}
			case <-time.After(2 * time.Second):
				t.Fatal("没有收到退出事件")
			}
		}
	}
	s := m.Add(newFake(), Meta{Cols: 80, Rows: 24})
	sub, _, _, _ := s.Attach()
	if err := m.CloseWith(s.ID(), "Relay 管理员断开了这个会话"); err != nil {
		t.Fatal(err)
	}
	// ExitFinal：这不是断线，界面不该自动重新连接。
	if info := exitOf(sub); !info.Exited || info.ExitError != "Relay 管理员断开了这个会话" || !info.ExitFinal {
		t.Fatalf("退出事件里的原因：%+v", info)
	}
	if _, err := m.Get(s.ID()); !errors.Is(err, ErrGone) {
		t.Fatalf("关闭之后不该还在：%v", err)
	}
	if err := m.CloseWith(s.ID(), "再来一次"); !errors.Is(err, ErrGone) {
		t.Fatalf("不存在的会话：%v", err)
	}

	s2 := m.Add(newFake(), Meta{Cols: 80, Rows: 24})
	sub2, _, _, _ := s2.Attach()
	if err := m.Close(s2.ID()); err != nil {
		t.Fatal(err)
	}
	if info := exitOf(sub2); info.ExitError != "" || info.ExitFinal {
		t.Fatalf("用户自己关的不该带原因：%+v", info)
	}
}

// WillClose：先记下原因，终端随后自己结束（比如对端先一步收掉了它）时，附着的一方看到的
// 也是这个原因，不是一个没头没尾的退出码。
func TestWillCloseReasonSurvivesEarlyExit(t *testing.T) {
	m := newMgr()
	defer m.Shutdown()
	f := newFake()
	s := m.Add(f, Meta{Cols: 80, Rows: 24})
	sub, _, _, _ := s.Attach()
	s.WillClose("Relay 管理员断开了这个会话")
	_ = f.pw.Close() // 终端自己结束，早于 CloseWith
	var info *Info
	for info == nil {
		select {
		case ev := <-sub.C:
			info = ev.Exit
		case <-time.After(2 * time.Second):
			t.Fatal("没有收到退出事件")
		}
	}
	if info.ExitError != "Relay 管理员断开了这个会话" || !info.ExitFinal {
		t.Fatalf("退出事件里的原因：%+v", info)
	}
	if err := m.CloseWith(s.ID(), "Relay 管理员断开了这个会话"); err != nil {
		t.Fatal(err)
	}
}
