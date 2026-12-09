package webapi

import (
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/peerwire"
	"github.com/xuebkgithub/webssh/internal/session"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

// floodTerm 是测试用的终端：往 out 里送什么就输出什么。
type floodTerm struct {
	out  chan []byte
	done chan struct{}
}

func (f *floodTerm) Read(p []byte) (int, error) {
	select {
	case b := <-f.out:
		return copy(p, b), nil
	case <-f.done:
		return 0, io.EOF
	}
}
func (f *floodTerm) Write(p []byte) (int, error) { return len(p), nil }
func (f *floodTerm) Resize(int, int) error       { return nil }
func (f *floodTerm) Wait() (int, error)          { <-f.done; return 0, nil }
func (f *floodTerm) Close() {
	select {
	case <-f.done:
	default:
		close(f.done)
	}
}

// 打开者的接入因为读得太慢被会话踢掉之后、这次接入收尾之前，它还登记着，但已经不是会话的
// 订阅者。这时数"除打开者之外还有几个附着"不能把它再减一次：本机的浏览器还附着着，
// 打开者关标签（IfUnused）不该结束会话。并发审查 2026-12-09 发现并复现。
func TestIfUnusedIgnoresKickedBridge(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = cfg.Update(func(c *config.Config) error { c.RemoteShell = true; return nil })
	s := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer s.Close()

	term := &floodTerm{out: make(chan []byte), done: make(chan struct{})}
	sess := s.sessions.Add(term, session.Meta{Kind: "local", Path: pathLocal, Opener: "n-opener", Cols: 80, Rows: 24})
	id := sess.ID()

	// 本机浏览器：一直读、一直确认。
	local, _, _, err := sess.AttachAs("local-tab")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		var n int64
		for ev := range local.C {
			n += int64(len(ev.Data))
			local.Ack(n)
		}
	}()

	// 打开者的接入：读完 hello 之后不再读（链路卡住）。
	c1, c2 := net.Pipe()
	defer func() { _ = c1.Close() }()
	served := make(chan struct{})
	go func() {
		defer close(served)
		s.servePeer(c2, sess, sess.Info(), tunnel.AttachRequest{ID: id, From: "n-opener"})
	}()
	if _, _, err := peerwire.Read(c1); err != nil {
		t.Fatal(err)
	}

	// 输出到把打开者的队列灌满、被踢掉为止。
	deadline := time.Now().Add(10 * time.Second)
	for sess.Info().Attached == 2 {
		if time.Now().After(deadline) {
			t.Fatal("打开者的桥没有被踢掉")
		}
		term.out <- []byte("x")
	}
	if n := s.attachedExcept(sess, func(b *peerBridge) bool { return b.from == "n-opener" }); n != 1 {
		t.Fatalf("除打开者之外的附着数应为 1（本机浏览器），实际 %d", n)
	}
	if err := s.peerEnd(id, "n-opener", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.sessions.Get(id); err != nil {
		t.Fatalf("本机浏览器还附着着，IfUnused 不该结束会话: %v", err)
	}
}

// 说不准一个会话是不是某台 Agent 打开的时候（主进程刚启动、上一次运行留下的会话还在接回来，
// 或者正在退出），要答"说不准"而不是"不是"：答"不是"的话，接入的开关关着时对方得到的是
// "没有允许"，它会当作不必再试，打开者的终端就永久断了。代码审查 2026-12-09 发现。
func TestPeerOpenedNotReady(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	term := &floodTerm{out: make(chan []byte), done: make(chan struct{})}
	sess := s.sessions.Add(term, session.Meta{Kind: "local", Path: pathLocal, Opener: "n-opener", Cols: 80, Rows: 24})

	check := func(what, id, from string, wantOpened, wantReady bool) {
		t.Helper()
		if opened, ready := s.peerOpened(id, from); opened != wantOpened || ready != wantReady {
			t.Fatalf("%s: opened=%v ready=%v，应为 %v %v", what, opened, ready, wantOpened, wantReady)
		}
	}
	check("打开者", sess.ID(), "n-opener", true, true)
	check("别的 Agent", sess.ID(), "n-other", false, true)
	check("不合规的标识", sess.ID(), "bad id", false, true)
	// 刚启动：找不到的会话可能只是还没接回来。
	check("刚启动时找不到会话", "0000000000000000", "n-opener", false, false)
	s.born = time.Now().Add(-2 * peerAdoptWait)
	check("启动已久，会话确实没有", "0000000000000000", "n-opener", false, true)
	// 正在退出：会话表马上清空，会话本身还在会话进程里。
	s.Close()
	check("正在退出", sess.ID(), "n-opener", false, false)
}
