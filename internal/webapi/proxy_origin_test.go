package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/ipc"
)

// fakeHolder 模拟出口端的会话进程连回主进程：服务端那头走 serveProxyLink。
type fakeHolder struct {
	conn *websocket.Conn
	msgs chan ipc.Msg
}

func connectHolder(t *testing.T, s *Server, id string, hello ipc.Msg) *fakeHolder {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		s.serveProxyLink(r.Context(), c, id, hello)
		_ = c.CloseNow()
	}))
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	h := &fakeHolder{conn: c, msgs: make(chan ipc.Msg, 8)}
	go func() {
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var m ipc.Msg
			if json.Unmarshal(data, &m) == nil {
				h.msgs <- m
			}
		}
	}()
	return h
}

// closed 在 d 内是否收到了 close。
func (h *fakeHolder) gotClose(d time.Duration) bool {
	timer := time.After(d)
	for {
		select {
		case m := <-h.msgs:
			if m.T == "close" {
				return true
			}
		case <-timer:
			return false
		}
	}
}

func (s *Server) registerProxy(p *proxyLink) {
	in := &s.internal
	in.mu.Lock()
	if in.proxies == nil {
		in.proxies = map[string]*proxyLink{}
	}
	in.proxies[p.id] = p
	in.mu.Unlock()
}

func newOriginProxy(id string, shell, client bool) *proxyLink {
	return &proxyLink{id: id, bound: make(chan struct{}), replies: make(chan ipc.Msg, 2), shell: shell, files: false, client: client}
}

func setRemoteShell(t *testing.T, s *Server, on bool) {
	t.Helper()
	if err := s.cfg.Update(func(c *config.Config) error { c.RemoteShell = on; return nil }); err != nil {
		t.Fatal(err)
	}
}

// Agent 之间的远程终端：开关关着时，会话进程一连上来就被关掉（含开关在它启动期间翻转的窄窗口，
// 以及主进程重启后接回的）。
func TestAgentShellProxyClosedWhenSwitchOff(t *testing.T) {
	h := newHarness(t)
	s := h.api
	setRemoteShell(t, s, false)
	// 新建的：登记之后、会话进程连上来之前，开关被关掉了。
	p := newOriginProxy("p-agent-new", true, false)
	s.registerProxy(p)
	hl := connectHolder(t, s, "p-agent-new", ipc.Msg{T: "hello", State: ipc.StateNew, Local: true})
	if !hl.gotClose(2 * time.Second) {
		t.Fatal("Agent 之间的终端在开关关着时应被关掉")
	}
	// 主进程重启后接回的。
	hl = connectHolder(t, s, "p-agent-adopted", ipc.Msg{T: "hello", State: ipc.StateRunning, Local: true})
	if !hl.gotClose(2 * time.Second) {
		t.Fatal("接回的 Agent 终端在开关关着时应被关掉")
	}
	// 开关开着：不关。
	setRemoteShell(t, s, true)
	s.registerProxy(newOriginProxy("p-agent-on", true, false))
	hl = connectHolder(t, s, "p-agent-on", ipc.Msg{T: "hello", State: ipc.StateNew, Local: true})
	if hl.gotClose(400 * time.Millisecond) {
		t.Fatal("开关开着不该关")
	}
}

// 远程客户端的终端和文件只看令牌范围：开关关着也不关，重启后接回的也不关。
func TestClientShellProxySurvivesSwitchOff(t *testing.T) {
	h := newHarness(t)
	s := h.api
	setRemoteShell(t, s, false)
	s.registerProxy(newOriginProxy("p-client-new", true, true))
	hl := connectHolder(t, s, "p-client-new", ipc.Msg{T: "hello", State: ipc.StateNew, Local: true, Client: true})
	if hl.gotClose(500 * time.Millisecond) {
		t.Fatal("客户端的终端不该被 Agent 之间的开关关掉")
	}
	hl2 := connectHolder(t, s, "p-client-adopted", ipc.Msg{T: "hello", State: ipc.StateRunning, Local: true, Files: true, Client: true})
	if hl2.gotClose(500 * time.Millisecond) {
		t.Fatal("接回的客户端文件会话不该被关掉")
	}
	// 关开关时的清理：客户端的保留，Agent 的关掉。
	s.registerProxy(newOriginProxy("p-agent-2", true, false))
	hl3 := connectHolder(t, s, "p-agent-2", ipc.Msg{T: "hello", State: ipc.StateNew, Local: true})
	setRemoteShell(t, s, true)
	hl3.gotClose(100 * time.Millisecond) // 排空
	hl4 := connectHolder(t, s, "p-client-3", ipc.Msg{T: "hello", State: ipc.StateRunning, Local: true, Client: true})
	s.closeRemoteShells()
	if hl4.gotClose(500 * time.Millisecond) {
		t.Fatal("closeRemoteShells 不该碰客户端来源的")
	}
	if hl.gotClose(100*time.Millisecond) || hl2.gotClose(100*time.Millisecond) {
		t.Fatal("closeRemoteShells 不该碰客户端来源的")
	}
	if !hl3.gotClose(2 * time.Second) {
		t.Fatal("closeRemoteShells 应关掉 Agent 来源的")
	}
}

// closePeerBridges 不断开远程客户端的接入。
func TestClosePeerBridgesSkipsClients(t *testing.T) {
	h := newHarness(t)
	s := h.api
	agent := &peerBridge{session: "a", from: "n-x", local: true, stop: make(chan struct{})}
	cli := &peerBridge{session: "c", from: "c-1", local: true, client: true, stop: make(chan struct{})}
	s.mu.Lock()
	s.peerBridges[agent] = struct{}{}
	s.peerBridges[cli] = struct{}{}
	s.mu.Unlock()
	for _, localOnly := range []bool{true, false} {
		s.closePeerBridges(localOnly)
		select {
		case <-cli.stop:
			t.Fatalf("localOnly=%v: 客户端的接入不该被断开", localOnly)
		default:
		}
	}
	select {
	case <-agent.stop:
	default:
		t.Fatal("Agent 的接入应被断开")
	}
}
