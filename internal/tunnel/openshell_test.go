package tunnel

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type openCall struct {
	cols, rows int
	from       string
}

// 版本 7：openshell@webssh 请求让对端在它那边新建一个本机终端会话，返回会话 ID。
// 和 shell@webssh 受同一个开关限制；对端版本较旧时说明不支持，由调用方退回旧方式。
func TestOpenShell(t *testing.T) {
	e := setup(t)
	e.exit.Proxy = func(ctx context.Context, req ProxyRequest) (func(net.Conn), error) {
		return nil, errors.New("用不到")
	}
	var shell atomic.Bool
	e.exit.Shell = shell.Load
	var mu sync.Mutex
	var calls []openCall
	e.exit.Peer = &PeerSessions{
		Allowed: func() bool { return false },
		Open: func(cols, rows int, from string) (string, error) {
			mu.Lock()
			calls = append(calls, openCall{cols, rows, from})
			mu.Unlock()
			if cols == 1 {
				return "", errors.New("没有可用的 shell")
			}
			return "sess-1", nil
		},
	}
	ctx := context.Background()

	if _, err := e.dialer.OpenShell(ctx, "office", 132, 43, "n-me"); !errors.Is(err, ErrShellDisabled) {
		t.Fatalf("开关关着应为 ErrShellDisabled，实际 %v", err)
	}
	mu.Lock()
	if len(calls) != 0 {
		t.Fatalf("开关关着时不该调用钩子: %v", calls)
	}
	mu.Unlock()

	shell.Store(true)
	id, err := e.dialer.OpenShell(ctx, "office", 132, 43, "n-me")
	if err != nil || id != "sess-1" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	mu.Lock()
	if len(calls) != 1 || calls[0] != (openCall{132, 43, "n-me"}) {
		t.Fatalf("钩子收到的参数不对: %v", calls)
	}
	mu.Unlock()
	// 只是问一句：为它建的隧道问完就关掉。
	if e.dialer.Active() != 0 {
		t.Fatal("只为这个请求而建的隧道应当关掉")
	}
	// 对端打不开终端：是目标错误，带原因，不是"不支持"。
	var te *TargetError
	if _, err := e.dialer.OpenShell(ctx, "office", 1, 1, "n-me"); !errors.As(err, &te) || te.Reason != "没有可用的 shell" {
		t.Fatalf("应为带原因的 TargetError，实际 %v", err)
	}

	// 对端协商下来的版本是 6：不发它不认识的请求。
	e.exit.MaxProto.Store(6)
	if _, err := e.dialer.OpenShell(ctx, "office", 80, 24, "n-me"); !errors.Is(err, ErrOpenShellUnsupported) {
		t.Fatalf("对端版本 6 应为 ErrOpenShellUnsupported，实际 %v", err)
	}
	mu.Lock()
	if len(calls) != 2 {
		t.Fatalf("对端版本 6 时不该调用钩子: %v", calls)
	}
	mu.Unlock()
	// 对端是版本 7 但没有接上这个钩子：同样当作不支持。
	e.exit.MaxProto.Store(0)
	e.exit.Peer.Open = nil
	if _, err := e.dialer.OpenShell(ctx, "office", 80, 24, "n-me"); !errors.Is(err, ErrOpenShellUnsupported) {
		t.Fatalf("没有钩子应为 ErrOpenShellUnsupported，实际 %v", err)
	}
}

type endCall struct {
	id, from string
	ifUnused bool
}

// 版本 7：结束会话可以带"没有别的附着时才结束"；打开者对自己打开的会话的接入和结束，
// 在接入的开关关着时由"允许打开本机终端"放行。列出不放行。
func TestOpenerBypassAndEndIfUnused(t *testing.T) {
	e := setup(t)
	e.exit.Proxy = func(ctx context.Context, req ProxyRequest) (func(net.Conn), error) {
		return nil, errors.New("用不到")
	}
	var shell, sessions atomic.Bool
	e.exit.Shell = shell.Load
	var mu sync.Mutex
	var ended []endCall
	var denied []string
	e.exit.Peer = &PeerSessions{
		Allowed: sessions.Load,
		Opened: func(id, from string) (bool, bool) {
			// "soon" 是刚重启、会话还没接回来的情形：说不准。
			return id == "mine" && from == "n-me", id != "soon"
		},
		Denied: func(what, id, from string) {
			mu.Lock()
			denied = append(denied, what+":"+id+":"+from)
			mu.Unlock()
		},
		List: func(from string) ([]byte, error) { return []byte(`[]`), nil },
		End: func(id, from string, ifUnused bool) error {
			mu.Lock()
			ended = append(ended, endCall{id, from, ifUnused})
			mu.Unlock()
			return nil
		},
		Attach: func(req AttachRequest) (func(net.Conn), error) {
			return func(ch net.Conn) { go func() { _, _ = io.Copy(ch, ch) }() }, nil
		},
	}
	ctx := context.Background()

	// 两个开关都关着：打开者也不放行。
	if _, err := e.dialer.DialAttach(ctx, "office", AttachRequest{ID: "mine", From: "n-me"}); !errors.Is(err, ErrSessionsDisabled) {
		t.Fatalf("%v", err)
	}
	if err := e.dialer.EndSessionIfUnused(ctx, "office", "mine", "n-me"); !errors.Is(err, ErrSessionsDisabled) {
		t.Fatalf("%v", err)
	}

	// 只开"允许打开本机终端"：打开者对自己的会话放行，别的会话、别的 Agent、列出都不放行。
	shell.Store(true)
	conn, err := e.dialer.DialAttach(ctx, "office", AttachRequest{ID: "mine", From: "n-me"})
	if err != nil {
		t.Fatalf("打开者接入自己打开的会话应放行: %v", err)
	}
	roundTrip(t, conn, "opener")
	_ = conn.Close()
	if _, err := e.dialer.DialAttach(ctx, "office", AttachRequest{ID: "mine", From: "n-other"}); !errors.Is(err, ErrSessionsDisabled) {
		t.Fatalf("别的 Agent 不该放行: %v", err)
	}
	if _, err := e.dialer.DialAttach(ctx, "office", AttachRequest{ID: "other", From: "n-me"}); !errors.Is(err, ErrSessionsDisabled) {
		t.Fatalf("别的会话不该放行: %v", err)
	}
	if _, err := e.dialer.Sessions(ctx, "office", "n-me"); !errors.Is(err, ErrSessionsDisabled) {
		t.Fatalf("列出不该放行: %v", err)
	}
	if err := e.dialer.EndSessionIfUnused(ctx, "office", "mine", "n-me"); err != nil {
		t.Fatalf("打开者结束自己打开的会话应放行: %v", err)
	}
	// 说不准是不是打开者（对端的主进程刚重启）：不是"没有允许"，发起端过一会儿再试。
	// 要是答成"没有允许"，打开者的接入会当作不必再试而永久结束。
	if _, err := e.dialer.DialAttach(ctx, "office", AttachRequest{ID: "soon", From: "n-me"}); err == nil || errors.Is(err, ErrSessionsDisabled) || errors.Is(err, ErrSessionGone) {
		t.Fatalf("说不准时应是可以重试的错误，实际 %v", err)
	}
	if err := e.dialer.EndSessionIfUnused(ctx, "office", "soon", "n-me"); err == nil || errors.Is(err, ErrSessionsDisabled) || errors.Is(err, ErrSessionGone) {
		t.Fatalf("说不准时应是可以重试的错误，实际 %v", err)
	}
	if err := e.dialer.EndSession(ctx, "office", "other", "n-me"); !errors.Is(err, ErrSessionsDisabled) {
		t.Fatalf("%v", err)
	}
	mu.Lock()
	if len(ended) != 1 || ended[0] != (endCall{"mine", "n-me", true}) {
		t.Fatalf("%+v", ended)
	}
	if len(denied) != 6 {
		t.Fatalf("被拒绝的请求应各记一次（6 次）: %v", denied)
	}
	mu.Unlock()

	// 接入的开关开着：照常，标志原样传到。
	sessions.Store(true)
	if err := e.dialer.EndSession(ctx, "office", "s1", "n-me"); err != nil {
		t.Fatal(err)
	}
	if err := e.dialer.EndSessionIfUnused(ctx, "office", "s1", "n-me"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(ended) != 3 || ended[1] != (endCall{"s1", "n-me", false}) || ended[2] != (endCall{"s1", "n-me", true}) {
		t.Fatalf("%+v", ended)
	}
	mu.Unlock()

	// 对端协商下来的版本是 6：普通的结束照常（旧格式），带标志的不发出去。
	// 前面接入时留下的隧道是按版本 7 建的，先放掉。
	e.dialer.mu.Lock()
	tun := e.dialer.tunnels["office"]
	e.dialer.mu.Unlock()
	if tun != nil {
		e.dialer.drop("office", tun)
	}
	e.exit.MaxProto.Store(6)
	if err := e.dialer.EndSession(ctx, "office", "s1", "n-me"); err != nil {
		t.Fatal(err)
	}
	if err := e.dialer.EndSessionIfUnused(ctx, "office", "s1", "n-me"); !errors.Is(err, ErrOpenShellUnsupported) {
		t.Fatalf("对端版本 6 应为 ErrOpenShellUnsupported，实际 %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ended) != 4 || ended[3] != (endCall{"s1", "n-me", false}) {
		t.Fatalf("%+v", ended)
	}
}

// 打开终端的请求发出去之后发起端不等了（浏览器取消、超时），隧道还在：对端建好的会话没人
// 知道它的 ID，发起端收到迟到的应答后让对端收掉。隧道已经没了的情形应答送不到发起端，
// 对端也不一定能发现（写进已经断开的连接不总是报错），由对端"打开之后一直没人来接入就收掉"
// 兜底，见 internal/webapi 的 TestRemoteShellUnclaimed。
func TestOpenShellAbandoned(t *testing.T) {
	for _, keepTunnel := range []bool{true} {
		e := setup(t)
		e.exit.Proxy = func(ctx context.Context, req ProxyRequest) (func(net.Conn), error) {
			return nil, errors.New("用不到")
		}
		e.exit.Shell = func() bool { return true }
		release := make(chan struct{})
		ended := make(chan endCall, 4)
		e.exit.Peer = &PeerSessions{
			Allowed: func() bool { return true },
			Opened:  func(id, from string) (bool, bool) { return true, true },
			Open: func(cols, rows int, from string) (string, error) {
				<-release
				return "orphan", nil
			},
			End: func(id, from string, ifUnused bool) error {
				ended <- endCall{id, from, ifUnused}
				return nil
			},
			Attach: func(req AttachRequest) (func(net.Conn), error) {
				return func(ch net.Conn) { go func() { _, _ = io.Copy(io.Discard, ch) }() }, nil
			},
		}
		if keepTunnel {
			// 先开一条通道，隧道就不是"问完就关"的了。
			conn, err := e.dialer.DialAttach(context.Background(), "office", AttachRequest{ID: "other", From: "n-me"})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, err := e.dialer.OpenShell(ctx, "office", 80, 24, "n-me")
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("keepTunnel=%v: 应为超时，实际 %v", keepTunnel, err)
		}
		close(release)
		select {
		case got := <-ended:
			if got.id != "orphan" || got.from != "n-me" {
				t.Fatalf("keepTunnel=%v: 收掉的不是刚建的会话: %+v", keepTunnel, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("keepTunnel=%v: 没人要的会话应被收掉", keepTunnel)
		}
	}
}
