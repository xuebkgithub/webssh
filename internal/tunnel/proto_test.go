package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// fakeProxy 模拟出口端的会话进程：新建时连目标并记住，续传时把新通道接到原来的目标连接上。
type fakeProxy struct {
	mu    sync.Mutex
	conns map[string]net.Conn
	reqs  []ProxyRequest
}

func (f *fakeProxy) handle(_ context.Context, req ProxyRequest) (func(net.Conn), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	if req.Resume != "" {
		target := f.conns[req.Resume]
		if target == nil {
			return nil, ErrResumeGone
		}
		return func(ch net.Conn) { go pipeConns(ch, target) }, nil
	}
	target, err := net.DialTimeout("tcp", req.Addr, 2*time.Second)
	if err != nil {
		return nil, &TargetError{Reason: "连接被拒绝或不可达"}
	}
	if f.conns == nil {
		f.conns = map[string]net.Conn{}
	}
	f.conns["c1"] = target
	return func(ch net.Conn) {
		if ch == nil {
			target.Close()
			return
		}
		go pipeConns(ch, target)
	}, nil
}

// 两端都是新版本：协商到版本 2，目标连接走 proxy 通道。
func TestProxyChannel(t *testing.T) {
	e := setup(t)
	fp := &fakeProxy{}
	e.exit.Proxy = fp.handle
	addr := echoServer(t)

	conn, resumable, err := e.dialer.DialProxy(context.Background(), "office", addr, 90*time.Second)
	if err != nil || !resumable {
		t.Fatalf("resumable=%v err=%v", resumable, err)
	}
	roundTrip(t, conn, "via proxy")
	conn.Close()
	if len(fp.reqs) != 1 || fp.reqs[0].Addr != addr || fp.reqs[0].Keep != 90*time.Second {
		t.Fatalf("出口端收到的请求不对: %+v", fp.reqs)
	}

	// 目标连不上：和 direct-tcpip 一样是 TargetError。
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := ln.Addr().String()
	ln.Close()
	var te *TargetError
	if _, _, err := e.dialer.DialProxy(context.Background(), "office", dead, time.Minute); !errors.As(err, &te) {
		t.Fatalf("应为 TargetError，实际 %v", err)
	}

	// 续传：不存在的名字明确报"已不存在"，不重建隧道重试。
	if _, err := e.dialer.Resume(context.Background(), "office", "nope"); !errors.Is(err, ErrResumeGone) {
		t.Fatalf("应为 ErrResumeGone，实际 %v", err)
	}
	if e.dialer.Active() != 1 {
		t.Fatalf("隧道数 %d，应仍为 1", e.dialer.Active())
	}

	// 禁止访问的网段同样拦在出口节点。
	_, deny, _ := net.ParseCIDR("127.0.0.0/8")
	e.exit.Deny = []*net.IPNet{deny}
	if _, _, err := e.dialer.DialProxy(context.Background(), "office", addr, time.Minute); !errors.As(err, &te) {
		t.Fatalf("应被禁止，实际 %v", err)
	}
}

// 出口节点是旧版本（只会版本 1）：新的发起端照常能用，只是不能续传。
func TestNegotiateWithOldExit(t *testing.T) {
	e := setup(t) // 没有设置 Proxy 的出口节点按版本 1 应答
	conn, resumable, err := e.dialer.DialProxy(context.Background(), "office", echoServer(t), time.Minute)
	if err != nil || resumable {
		t.Fatalf("resumable=%v err=%v", resumable, err)
	}
	roundTrip(t, conn, "old exit")
	conn.Close()
	if _, err := e.dialer.Resume(context.Background(), "office", "x"); !errors.Is(err, ErrResumeGone) {
		t.Fatalf("旧出口节点不支持续传，应为 ErrResumeGone，实际 %v", err)
	}
}

// 发起端是旧版本：它要求出口节点回的版本和自己的完全相等。新的出口节点要回版本 1。
func TestNegotiateWithOldDialer(t *testing.T) {
	e := setup(t)
	e.exit.Proxy = (&fakeProxy{}).handle
	for _, tc := range []struct{ client, want int }{{1, 1}, {2, 2}, {9, ProtoVersion}} {
		nc, err := RelayTransport(func() RelayConfig { return e.relayCfg })(context.Background(), "office")
		if err != nil {
			t.Fatal(err)
		}
		conn, chans, reqs, err := ssh.NewClientConn(nc, "office", &ssh.ClientConfig{
			User: "webssh", Auth: []ssh.AuthMethod{ssh.PublicKeys(e.tunnelKey)},
			ClientVersion:   versionPrefix + strconv.Itoa(tc.client),
			HostKeyCallback: ssh.FixedHostKey(e.node.PublicKey()), Timeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatalf("版本 %d 的发起端握手失败: %v", tc.client, err)
		}
		got, ok := peerProto(conn.ServerVersion())
		if !ok || got != tc.want {
			t.Fatalf("发起端版本 %d：出口节点回了 %d，应为 %d", tc.client, got, tc.want)
		}
		client := ssh.NewClient(conn, chans, reqs)
		// 旧功能照常可用。
		c, err := client.Dial("tcp", echoServer(t))
		if err != nil {
			t.Fatalf("direct-tcpip 应可用: %v", err)
		}
		roundTrip(t, c, "legacy")
		// 版本 1 的隧道里不提供 proxy 通道。
		_, _, err = client.OpenChannel(proxyChannel, ssh.Marshal(&proxyOpen{Resume: "x"}))
		if tc.want < 2 && err == nil {
			t.Fatalf("版本 1 的隧道不应接受 proxy 通道")
		}
		client.Close()
	}
}

// 版本 3：功能查询和远程终端通道。对端没有允许时明确拒绝。
func TestShellChannelAndCaps(t *testing.T) {
	e := setup(t)
	fp := &fakeProxy{}
	e.exit.Proxy = func(ctx context.Context, req ProxyRequest) (func(net.Conn), error) {
		fp.mu.Lock()
		fp.reqs = append(fp.reqs, req)
		fp.mu.Unlock()
		return func(ch net.Conn) {
			if ch != nil {
				go io.Copy(ch, ch)
			}
		}, nil
	}
	allowed := false
	var mu sync.Mutex
	e.exit.Shell = func() bool { mu.Lock(); defer mu.Unlock(); return allowed }
	ctx := context.Background()

	caps, err := e.dialer.Caps(ctx, "office")
	if err != nil || caps.Shell {
		t.Fatalf("caps=%+v err=%v", caps, err)
	}
	if e.dialer.Active() != 0 {
		t.Fatal("只为查询而建的隧道应当关掉")
	}
	if _, err := e.dialer.DialShell(ctx, "office", 80, 24, time.Minute); !errors.Is(err, ErrShellDisabled) {
		t.Fatalf("应为 ErrShellDisabled，实际 %v", err)
	}

	mu.Lock()
	allowed = true
	mu.Unlock()
	conn, err := e.dialer.DialShell(ctx, "office", 132, 43, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, conn, "shell carrier")
	// 已经有在用的隧道时，查询不会把它关掉。
	if caps, err := e.dialer.Caps(ctx, "office"); err != nil || !caps.Shell || e.dialer.Active() != 1 {
		t.Fatalf("caps=%+v err=%v active=%d", caps, err, e.dialer.Active())
	}
	roundTrip(t, conn, "still alive")
	conn.Close()
	fp.mu.Lock()
	defer fp.mu.Unlock()
	if len(fp.reqs) != 1 || !fp.reqs[0].Shell || fp.reqs[0].Cols != 132 || fp.reqs[0].Rows != 43 || fp.reqs[0].Keep != 2*time.Minute {
		t.Fatalf("出口端收到的请求不对: %+v", fp.reqs)
	}

	// 没有会话进程能力的节点（旧版本）：查询结果是什么都不允许，打开时说明版本不支持。
	old := setup(t)
	if caps, err := old.dialer.Caps(ctx, "office"); err != nil || caps.Shell {
		t.Fatalf("caps=%+v err=%v", caps, err)
	}
	if _, err := old.dialer.DialShell(ctx, "office", 80, 24, time.Minute); !errors.Is(err, ErrShellUnsupported) {
		t.Fatalf("应为 ErrShellUnsupported，实际 %v", err)
	}
}

// 版本 4：文件通道。和终端是同一个开关；版本 3 的对端（两个方向）都没有这项功能。
func TestFilesChannel(t *testing.T) {
	e := setup(t)
	fp := &fakeProxy{}
	e.exit.Proxy = func(ctx context.Context, req ProxyRequest) (func(net.Conn), error) {
		fp.mu.Lock()
		fp.reqs = append(fp.reqs, req)
		fp.mu.Unlock()
		return func(ch net.Conn) {
			if ch != nil {
				go io.Copy(ch, ch)
			}
		}, nil
	}
	var allowed atomic.Bool
	e.exit.Shell = allowed.Load
	ctx := context.Background()

	if caps, err := e.dialer.Caps(ctx, "office"); err != nil || caps.Files {
		t.Fatalf("caps=%+v err=%v", caps, err)
	}
	if _, err := e.dialer.DialFiles(ctx, "office", time.Minute); !errors.Is(err, ErrShellDisabled) {
		t.Fatalf("应为 ErrShellDisabled，实际 %v", err)
	}
	allowed.Store(true)
	if caps, err := e.dialer.Caps(ctx, "office"); err != nil || !caps.Files || !caps.Shell {
		t.Fatalf("caps=%+v err=%v", caps, err)
	}
	conn, err := e.dialer.DialFiles(ctx, "office", 3*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, conn, "files carrier")
	conn.Close()
	fp.mu.Lock()
	if len(fp.reqs) != 1 || !fp.reqs[0].Files || fp.reqs[0].Shell || fp.reqs[0].Keep != 3*time.Minute {
		t.Fatalf("出口端收到的请求不对: %+v", fp.reqs)
	}
	fp.mu.Unlock()

	// 版本 3 的发起端：应答里没有 files，文件通道不接受，终端通道照常。
	nc, err := RelayTransport(func() RelayConfig { return e.relayCfg })(ctx, "office")
	if err != nil {
		t.Fatal(err)
	}
	sc, chans, reqs, err := ssh.NewClientConn(nc, "office", &ssh.ClientConfig{
		User: "webssh", Auth: []ssh.AuthMethod{ssh.PublicKeys(e.tunnelKey)},
		ClientVersion:   versionPrefix + "3",
		HostKeyCallback: ssh.FixedHostKey(e.node.PublicKey()), Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	client := ssh.NewClient(sc, chans, reqs)
	defer client.Close()
	_, payload, err := client.SendRequest(capsRequest, true, nil)
	var caps Caps
	json.Unmarshal(payload, &caps)
	if err != nil || !caps.Shell || caps.Files {
		t.Fatalf("版本 3 的隧道上不应报 files: %+v err=%v", caps, err)
	}
	if _, _, err := client.OpenChannel(filesChannel, ssh.Marshal(&filesOpen{KeepSeconds: 60})); err == nil {
		t.Fatal("版本 3 的隧道不应接受文件通道")
	}

	// 没有会话进程能力的节点（旧版本）：说明版本不支持。
	old := setup(t)
	if _, err := old.dialer.DialFiles(ctx, "office", time.Minute); !errors.Is(err, ErrFilesUnsupported) {
		t.Fatalf("应为 ErrFilesUnsupported，实际 %v", err)
	}
}

// 版本 6：列出、接入、结束对端的终端会话。对端自己有一个开关；版本 5 的对端没有这项功能。
func TestPeerSessions(t *testing.T) {
	e := setup(t)
	e.exit.Proxy = func(ctx context.Context, req ProxyRequest) (func(net.Conn), error) {
		return nil, errors.New("用不到")
	}
	ctx := context.Background()

	// 对端是新版本，但没有接上这项功能：当作没有允许。
	if caps, err := e.dialer.Caps(ctx, "office"); err != nil || caps.Sessions {
		t.Fatalf("caps=%+v err=%v", caps, err)
	}
	if _, err := e.dialer.Sessions(ctx, "office", "n-me"); !errors.Is(err, ErrSessionsDisabled) {
		t.Fatalf("应为 ErrSessionsDisabled，实际 %v", err)
	}

	var allowed atomic.Bool
	var mu sync.Mutex
	var denied, ended []string
	var attached []AttachRequest
	e.exit.Peer = &PeerSessions{
		Allowed: allowed.Load,
		Denied: func(what, id, from string) {
			mu.Lock()
			denied = append(denied, what+":"+id+":"+from)
			mu.Unlock()
		},
		List: func(from string) ([]byte, error) {
			return json.Marshal([]map[string]string{{"id": "s1", "from": from}})
		},
		End: func(id, from string, _ bool) error {
			if id != "s1" {
				return ErrSessionGone
			}
			mu.Lock()
			ended = append(ended, id+":"+from)
			mu.Unlock()
			return nil
		},
		Attach: func(req AttachRequest) (func(net.Conn), error) {
			if req.ID == "soon" {
				return nil, ErrSessionNotReady
			}
			if req.ID != "s1" {
				return nil, ErrSessionGone
			}
			mu.Lock()
			attached = append(attached, req)
			mu.Unlock()
			return func(ch net.Conn) { go func() { _, _ = io.Copy(ch, ch) }() }, nil
		},
	}

	// 开关关着：三个入口都拒绝，各记一次。
	if caps, _ := e.dialer.Caps(ctx, "office"); caps.Sessions {
		t.Fatal("开关关着时不该报告允许")
	}
	if _, err := e.dialer.Sessions(ctx, "office", "n-me"); !errors.Is(err, ErrSessionsDisabled) {
		t.Fatalf("%v", err)
	}
	if err := e.dialer.EndSession(ctx, "office", "s1", "n-me"); !errors.Is(err, ErrSessionsDisabled) {
		t.Fatalf("%v", err)
	}
	if _, err := e.dialer.DialAttach(ctx, "office", AttachRequest{ID: "s1", From: "n-me"}); !errors.Is(err, ErrSessionsDisabled) {
		t.Fatalf("%v", err)
	}
	mu.Lock()
	if len(denied) != 3 || denied[0] != "list::n-me" || denied[1] != "end:s1:n-me" || denied[2] != "attach:s1:n-me" {
		t.Fatalf("被拒绝的请求应各记一次: %v", denied)
	}
	mu.Unlock()

	allowed.Store(true)
	if caps, err := e.dialer.Caps(ctx, "office"); err != nil || !caps.Sessions {
		t.Fatalf("caps=%+v err=%v", caps, err)
	}
	list, err := e.dialer.Sessions(ctx, "office", "n-me")
	if err != nil || string(list) != `[{"from":"n-me","id":"s1"}]` {
		t.Fatalf("%s %v", list, err)
	}
	if err := e.dialer.EndSession(ctx, "office", "nope", "n-me"); !errors.Is(err, ErrSessionGone) {
		t.Fatalf("%v", err)
	}
	if err := e.dialer.EndSession(ctx, "office", "s1", "n-me"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.dialer.DialAttach(ctx, "office", AttachRequest{ID: "nope"}); !errors.Is(err, ErrSessionGone) {
		t.Fatalf("%v", err)
	}
	// 对端刚重启、会话还没接回来：不是"没有这个会话"，发起端过一会儿再试。
	if _, err := e.dialer.DialAttach(ctx, "office", AttachRequest{ID: "soon"}); err == nil || errors.Is(err, ErrSessionGone) || errors.Is(err, ErrSessionsDisabled) {
		t.Fatalf("还没准备好应是可以重试的错误，实际 %v", err)
	}
	conn, err := e.dialer.DialAttach(ctx, "office", AttachRequest{ID: "s1", Offset: 1 << 40, Client: "c-1", From: "n-me"})
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, conn, "attached")
	_ = conn.Close()
	mu.Lock()
	defer mu.Unlock()
	if len(ended) != 1 || ended[0] != "s1:n-me" {
		t.Fatalf("%v", ended)
	}
	if len(attached) != 1 || attached[0] != (AttachRequest{ID: "s1", Offset: 1 << 40, Client: "c-1", From: "n-me"}) {
		t.Fatalf("%+v", attached)
	}
}

// 对端协商下来的版本低于 6：三个方法都说明版本不支持，不去发它不认识的请求。
func TestPeerSessionsUnsupportedByOldExit(t *testing.T) {
	old := setup(t) // 没有会话进程能力的节点只提供版本 1
	ctx := context.Background()
	if _, err := old.dialer.Sessions(ctx, "office", "n-me"); !errors.Is(err, ErrSessionsUnsupported) {
		t.Fatalf("%v", err)
	}
	if err := old.dialer.EndSession(ctx, "office", "s1", "n-me"); !errors.Is(err, ErrSessionsUnsupported) {
		t.Fatalf("%v", err)
	}
	// 这两个只是问一句：为它们建的隧道问完就关掉。
	if old.dialer.Active() != 0 {
		t.Fatal("只为查询而建的隧道应当关掉")
	}
	// 接入是开通道，和打开远程终端一样：隧道留着，空闲后由发起端自己回收。
	if _, err := old.dialer.DialAttach(ctx, "office", AttachRequest{ID: "s1"}); !errors.Is(err, ErrSessionsUnsupported) {
		t.Fatalf("%v", err)
	}
}
