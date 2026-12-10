package webapi

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/forward"
	"github.com/xuebkgithub/webssh/internal/session"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

// quietTerm 是一个什么都不输出、关掉就结束的终端。
type quietTerm struct{ done chan struct{} }

func newQuietTerm() *quietTerm { return &quietTerm{done: make(chan struct{})} }

func (q *quietTerm) Read([]byte) (int, error)    { <-q.done; return 0, errors.New("closed") }
func (q *quietTerm) Write(p []byte) (int, error) { return len(p), nil }
func (q *quietTerm) Resize(int, int) error       { return nil }
func (q *quietTerm) Wait() (int, error)          { <-q.done; return 0, nil }
func (q *quietTerm) Close() {
	select {
	case <-q.done:
	default:
		close(q.done)
	}
}

// 端口转发里每条连接的标签：种类、这条连接要去的地址、转发的名称。
func TestForwardLabel(t *testing.T) {
	spec := forward.Spec{ID: "a1", Name: "数据库", Kind: "tcp", Target: "10.0.0.6:5432", ExitNode: "n-aaaa1111"}
	if l := forwardLabel("tcp", spec, "10.0.0.6:5432"); l.Kind != "tcp" || l.Target != "10.0.0.6:5432" || l.Name != "数据库" || l.End != nil {
		t.Fatalf("TCP 转发：%+v", l)
	}
	// SOCKS5 没有固定的目标：用这一次连接要去的地址。
	socks := forward.Spec{ID: "a2", Name: "代理", Kind: "socks5", ExitNode: "n-aaaa1111"}
	if l := forwardLabel("tcp", socks, "example.com:443"); l.Target != "example.com:443" || l.Name != "代理" {
		t.Fatalf("SOCKS5：%+v", l)
	}
	if l := forwardLabel("udp", spec, "10.0.0.6:53"); l.Kind != "udp" {
		t.Fatalf("UDP：%+v", l)
	}
}

// 会话的载体按会话的描述取标签（主进程重启后、或者拨号时没有记下来的时候用）。
func TestCarrierLabel(t *testing.T) {
	cases := []struct {
		meta             session.Meta
		kind, name, what string
	}{
		{session.Meta{AssetID: "a1", Title: "生产库", Path: "n-aaaa1111", PathName: "办公室"}, "ssh", "生产库", "SSH 资产的终端"},
		{session.Meta{AssetID: "a1", Title: "生产库", Path: "n-aaaa1111", PathName: "办公室", Kind: kindFiles}, "ssh", "生产库", "SSH 资产的文件"},
		{session.Meta{Title: "终端 · 办公室", Path: "n-aaaa1111", PathName: "办公室", Kind: "remote"}, "shell", "办公室", "对端本机的终端"},
		{session.Meta{Title: "vim @ 办公室", Path: "n-aaaa1111", PathName: "办公室", Kind: kindPeer, Peer: "p1"}, "attach", "办公室", "接入对端的会话"},
		{session.Meta{Title: "办公室", Path: "n-aaaa1111", PathName: "办公室", Kind: kindFiles, Node: "n-aaaa1111"}, "files", "办公室", "对端的文件"},
	}
	for _, c := range cases {
		if l := carrierLabel(c.meta); l.Kind != c.kind || l.Name != c.name || l.Target != "" {
			t.Errorf("%s：%+v，应为 %s / %s", c.what, l, c.kind, c.name)
		}
	}
}

// sessionLabel：拨号时记下的优先（它有目标地址），没有记下的按会话的描述；都带着"结束这个会话"。
func TestSessionLabel(t *testing.T) {
	h := newHarness(t)
	s := h.api
	sess := s.sessions.Add(newQuietTerm(), session.Meta{AssetID: "a1", Title: "生产库", Path: "n-aaaa1111"})
	if l := s.sessionLabel(sess.ID()); l.Kind != "ssh" || l.Name != "生产库" || l.Target != "" || l.End == nil {
		t.Fatalf("没有记下时：%+v", l)
	}
	s.rememberLabel(sess.ID(), tunnel.Label{Kind: "ssh", Target: "10.0.0.5:22", Name: "生产库", End: func() { t.Error("记下的 End 不该被带出来") }})
	l := s.sessionLabel(sess.ID())
	if l.Kind != "ssh" || l.Target != "10.0.0.5:22" || l.Name != "生产库" || l.End == nil {
		t.Fatalf("记下之后：%+v", l)
	}
	// 不认识的会话：种类按最常见的续传（SSH），别的都空着，End 调了也不出事。
	if l := s.sessionLabel("no-such-session"); l.Kind != "ssh" || l.Name != "" || l.End == nil {
		t.Fatalf("不认识的会话：%+v", l)
	} else {
		l.End()
	}

	// End 结束的就是这个会话。
	sub, _, _, _ := sess.Attach()
	l.End()
	if _, err := s.sessions.Get(sess.ID()); !errors.Is(err, session.ErrGone) {
		t.Fatalf("End 之后会话应当没有了：%v", err)
	}
	for {
		select {
		case ev := <-sub.C:
			if ev.Exit == nil {
				continue
			}
			if ev.Exit.ExitError != relayEndedReason || !strings.Contains(relayEndedReason, "Relay 管理员") {
				t.Fatalf("附着的一方看到的原因：%q", ev.Exit.ExitError)
			}
			// 记下的标签跟着会话一起清掉。
			if _, ok := s.relayLabels.Load(sess.ID()); ok {
				t.Fatal("会话结束后记下的标签应当清掉")
			}
			return
		case <-time.After(3 * time.Second):
			t.Fatal("附着的一方没有收到退出事件")
		}
	}
}

// 『Agent 按要求结束会话』：记进连接日志，含种类、名称和目标。
func TestRelayCloseLogged(t *testing.T) {
	h := newHarness(t)
	buf := &lockedBuffer{}
	h.api.connLog = slog.New(slog.NewTextHandler(buf, nil))
	if h.api.dialer.OnRelayClose == nil {
		t.Fatal("隧道没有接上 Relay 要求断开时的记录")
	}
	h.api.dialer.OnRelayClose("n-aaaa1111", tunnel.ChannelInfo{ID: 3, Kind: "ssh", Target: "10.0.0.5:22", Name: "生产库"})
	out := buf.String()
	for _, want := range []string{"Relay 管理员断开了会话", "kind=ssh", "name=生产库", "target=10.0.0.5:22"} {
		if !strings.Contains(out, want) {
			t.Errorf("连接日志里没有 %q:\n%s", want, out)
		}
	}
}

// labelled：往 ctx 里放标签不影响它别的用途。
func TestWithSessionLabelKeepsContext(t *testing.T) {
	type k struct{}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), k{}, "v"))
	lctx := tunnel.WithLabel(ctx, forwardLabel("tcp", forward.Spec{Name: "x"}, "h:1"))
	cancel()
	if lctx.Value(k{}) != "v" || lctx.Err() == nil {
		t.Fatal("带标签的 ctx 应当沿用原来的值和取消")
	}
}
