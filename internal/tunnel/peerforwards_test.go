package tunnel

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
)

// forwardHooks 是测试用的 PeerForwards，记下被调用的情况。
type forwardHooks struct {
	allowed atomic.Bool
	mu      sync.Mutex
	denied  []string
	calls   []string
}

func (h *forwardHooks) hooks() *PeerForwards {
	note := func(s string) {
		h.mu.Lock()
		h.calls = append(h.calls, s)
		h.mu.Unlock()
	}
	return &PeerForwards{
		Allowed: h.allowed.Load,
		Denied: func(what, id, from string) {
			h.mu.Lock()
			h.denied = append(h.denied, what+":"+id+":"+from)
			h.mu.Unlock()
		},
		List: func(from string) ([]byte, bool, error) {
			note("list:" + from)
			return []byte(`[{"id":"f1","state":"listening"}]`), true, nil
		},
		Start: func(id, from string) (string, *ForwardCtlError) {
			note("start:" + id + ":" + from)
			switch id {
			case "f1":
				return "127.0.0.1:5432", nil
			case "busy":
				return "", &ForwardCtlError{Code: "FORWARD_PORT_IN_USE", Message: "本机的端口 1080 已经被别的程序占用，换一个端口再试"}
			}
			return "", &ForwardCtlError{Code: "NOT_FOUND", Message: "没有这条转发"}
		},
		Stop: func(id, from string) bool {
			note("stop:" + id + ":" + from)
			return id == "f1"
		},
	}
}

func (h *forwardHooks) snapshot() (calls, denied []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.calls...), append([]string(nil), h.denied...)
}

func forwardEnv(t *testing.T) (*env, *forwardHooks) {
	t.Helper()
	e := setup(t)
	e.exit.Proxy = func(ctx context.Context, req ProxyRequest) (func(net.Conn), error) {
		return nil, errors.New("用不到")
	}
	h := &forwardHooks{}
	e.exit.PeerForwards = h.hooks()
	return e, h
}

// 版本 8：列出、启动、停止对端的端口转发。
func TestPeerForwards(t *testing.T) {
	e, h := forwardEnv(t)
	h.allowed.Store(true)
	ctx := context.Background()

	if caps, err := e.dialer.Caps(ctx, "office"); err != nil || !caps.Forwards {
		t.Fatalf("caps=%+v err=%v", caps, err)
	}
	list, locked, err := e.dialer.Forwards(ctx, "office", "n-me")
	if err != nil || string(list) != `[{"id":"f1","state":"listening"}]` || !locked {
		t.Fatalf("list=%s locked=%v err=%v", list, locked, err)
	}
	listen, err := e.dialer.StartForward(ctx, "office", "f1", "n-me")
	if err != nil || listen != "127.0.0.1:5432" {
		t.Fatalf("listen=%q err=%v", listen, err)
	}
	stopped, err := e.dialer.StopForward(ctx, "office", "f1", "n-me")
	if err != nil || !stopped {
		t.Fatalf("stopped=%v err=%v", stopped, err)
	}
	// 停一条没在运行的转发也算成功，只是 stopped 为假。
	if stopped, err := e.dialer.StopForward(ctx, "office", "idle", "n-me"); err != nil || stopped {
		t.Fatalf("stopped=%v err=%v", stopped, err)
	}
	calls, denied := h.snapshot()
	want := []string{"list:n-me", "start:f1:n-me", "stop:f1:n-me", "stop:idle:n-me"}
	if len(calls) != len(want) {
		t.Fatalf("calls=%v", calls)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("calls=%v", calls)
		}
	}
	if len(denied) != 0 {
		t.Fatalf("放行的请求不该记为拒绝: %v", denied)
	}
}

// 启动失败时，对端给的错误码和原因原样带回来。
func TestPeerForwardStartError(t *testing.T) {
	e, h := forwardEnv(t)
	h.allowed.Store(true)
	_, err := e.dialer.StartForward(context.Background(), "office", "busy", "n-me")
	var fe *ForwardCtlError
	if !errors.As(err, &fe) || fe.Code != "FORWARD_PORT_IN_USE" || fe.Message != "本机的端口 1080 已经被别的程序占用，换一个端口再试" {
		t.Fatalf("应带回对端的错误码和原因，实际 %v", err)
	}
}

// 开关关着：三种请求都被拒绝，各记一次，钩子本身不被调用。
func TestPeerForwardsDisabled(t *testing.T) {
	e, h := forwardEnv(t)
	ctx := context.Background()
	if caps, _ := e.dialer.Caps(ctx, "office"); caps.Forwards {
		t.Fatal("开关关着时不该报告允许")
	}
	if _, _, err := e.dialer.Forwards(ctx, "office", "n-me"); !errors.Is(err, ErrForwardsDisabled) {
		t.Fatalf("%v", err)
	}
	if _, err := e.dialer.StartForward(ctx, "office", "f1", "n-me"); !errors.Is(err, ErrForwardsDisabled) {
		t.Fatalf("%v", err)
	}
	if _, err := e.dialer.StopForward(ctx, "office", "f1", "n-me"); !errors.Is(err, ErrForwardsDisabled) {
		t.Fatalf("%v", err)
	}
	calls, denied := h.snapshot()
	if len(calls) != 0 {
		t.Fatalf("被拒绝的请求不该到钩子: %v", calls)
	}
	if len(denied) != 3 || denied[0] != "list::n-me" || denied[1] != "start:f1:n-me" || denied[2] != "stop:f1:n-me" {
		t.Fatalf("被拒绝的请求应各记一次: %v", denied)
	}
}

// 对端是新版本，但没有接上这项功能：当作没有允许，不当作版本不支持。
func TestPeerForwardsNotWired(t *testing.T) {
	e, _ := forwardEnv(t)
	e.exit.PeerForwards = nil
	ctx := context.Background()
	if caps, err := e.dialer.Caps(ctx, "office"); err != nil || caps.Forwards {
		t.Fatalf("caps=%+v err=%v", caps, err)
	}
	if _, _, err := e.dialer.Forwards(ctx, "office", "n-me"); !errors.Is(err, ErrForwardsDisabled) {
		t.Fatalf("%v", err)
	}
}

// 对端协商下来的版本是 7：三个方法都说明版本不支持，不去发它不认识的请求；
// 同一条隧道上版本 6 的会话列表照常能用。
func TestPeerForwardsUnsupportedByOldExit(t *testing.T) {
	e, h := forwardEnv(t)
	h.allowed.Store(true)
	e.exit.Peer = &PeerSessions{
		Allowed: func() bool { return true },
		List:    func(string) ([]byte, error) { return []byte(`[]`), nil },
	}
	e.exit.MaxProto.Store(7)
	ctx := context.Background()

	if caps, err := e.dialer.Caps(ctx, "office"); err != nil || caps.Forwards || !caps.Sessions {
		t.Fatalf("版本 7 的隧道上 forwards 应为假、sessions 照旧: caps=%+v err=%v", caps, err)
	}
	if _, _, err := e.dialer.Forwards(ctx, "office", "n-me"); !errors.Is(err, ErrForwardsUnsupported) {
		t.Fatalf("%v", err)
	}
	if _, err := e.dialer.StartForward(ctx, "office", "f1", "n-me"); !errors.Is(err, ErrForwardsUnsupported) {
		t.Fatalf("%v", err)
	}
	if _, err := e.dialer.StopForward(ctx, "office", "f1", "n-me"); !errors.Is(err, ErrForwardsUnsupported) {
		t.Fatalf("%v", err)
	}
	if _, err := e.dialer.Sessions(ctx, "office", "n-me"); err != nil {
		t.Fatalf("会话列表不该受影响: %v", err)
	}
	calls, denied := h.snapshot()
	if len(calls) != 0 || len(denied) != 0 {
		t.Fatalf("版本不够时不该有请求到对端: calls=%v denied=%v", calls, denied)
	}
}

// 当前支持的最高版本是 8。
func TestProtoVersionIs8(t *testing.T) {
	if ProtoVersion != 8 {
		t.Fatalf("ProtoVersion = %d", ProtoVersion)
	}
}

// 对方给的转发 ID 不合规（太长，或带路径、控制字符）：不到钩子，也不进任何记录。
func TestPeerForwardBadID(t *testing.T) {
	e, h := forwardEnv(t)
	h.allowed.Store(true)
	ctx := context.Background()
	for _, id := range []string{"", "../../lock", "a b", "x\ny", string(make([]byte, 65))} {
		var fe *ForwardCtlError
		if _, err := e.dialer.StartForward(ctx, "office", id, "n-me"); !errors.As(err, &fe) || fe.Code != "BAD_REQUEST" {
			t.Fatalf("id=%q 启动应被拒绝为 BAD_REQUEST，实际 %v", id, err)
		}
		if _, err := e.dialer.StopForward(ctx, "office", id, "n-me"); !errors.As(err, &fe) || fe.Code != "BAD_REQUEST" {
			t.Fatalf("id=%q 停止应被拒绝为 BAD_REQUEST，实际 %v", id, err)
		}
	}
	if calls, _ := h.snapshot(); len(calls) != 0 {
		t.Fatalf("不合规的 ID 不该到钩子: %v", calls)
	}
}

// 一条隧道上同时在做的转发请求有上限：超出的马上答复"忙"，不进钩子，也不无限地开任务。
// 本机的 Dialer 一次只发一个全局请求（x/crypto 的 SendRequest 等到应答才发下一个），到不了上限；
// 上限挡的是不等应答就连着发的对端，所以这里直接把请求交给出口端的处理函数。
func TestPeerForwardCtlLimit(t *testing.T) {
	release := make(chan struct{})
	var entered, finished atomic.Int32
	e := &Exit{Log: quiet, PeerForwards: &PeerForwards{
		Allowed: func() bool { return true },
		Start: func(id, from string) (string, *ForwardCtlError) {
			entered.Add(1)
			<-release
			finished.Add(1)
			return "127.0.0.1:1", nil
		},
		Stop: func(id, from string) bool { return false },
	}}
	slots := make(chan struct{}, forwardCtlLimit)
	// WantReply 为假的请求，Reply 什么都不发：这里只看有几个进了钩子。
	send := func() {
		e.forwardRequest(&ssh.Request{Type: forwardCtlRequest, Payload: ssh.Marshal(&forwardCtl{ID: "f1", Action: forwardStart, From: "n-me"})}, slots)
	}
	for i := 0; i < forwardCtlLimit+5; i++ {
		send() // 不阻塞：超出上限的当场被打发掉
	}
	waitFor(t, func() bool { return int(entered.Load()) == forwardCtlLimit })
	close(release)
	waitFor(t, func() bool { return int(finished.Load()) == forwardCtlLimit && len(slots) == 0 })
	if n := entered.Load(); n != forwardCtlLimit {
		t.Fatalf("同时进入钩子的不该超过 %d 个，实际 %d", forwardCtlLimit, n)
	}
	// 位置空出来之后照常受理。
	send()
	waitFor(t, func() bool { return int(finished.Load()) == forwardCtlLimit+1 })
}
