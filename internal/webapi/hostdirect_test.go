//go:build !windows

package webapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// nodePair 是经 Relay 互联、都登记为节点的两台 Agent：home 是终端所在的一方（乙），
// away 是打开它的一方（甲）。
type nodePair struct {
	home, away     *harness
	homeID, awayID string
	homeAuth       *lockedBuffer // home 的"登录与账号"日志
	homeConn       *lockedBuffer // home 的连接日志
	awayConn       *lockedBuffer // away 的连接日志
	relay          *gateListener
	rs             *relay.Server
}

// gateListener 是 Relay 的监听器：能掐断已有的全部连接，也能暂时不让新连接进来，
// 用来模拟两台 Agent 之间的连接中断一段时间。
type gateListener struct {
	trackingListener
	shut atomic.Bool
}

func (l *gateListener) Accept() (net.Conn, error) {
	for {
		c, err := l.trackingListener.Accept()
		if err != nil || !l.shut.Load() {
			return c, err
		}
		_ = c.Close()
	}
}

// cut 掐断两台 Agent 之间的连接并不让它们重新连上，直到 restore。
func (l *gateListener) cut() {
	l.shut.Store(true)
	l.killAll()
}

func (l *gateListener) restore() { l.shut.Store(false) }

func newNodePair(t *testing.T, password string) *nodePair {
	t.Helper()
	return newNodePairWith(t, password, nil)
}

// newNodePairWith 和 newNodePair 一样，prepareHome 在 home 启动之前调用。
func newNodePairWith(t *testing.T, password string, prepareHome func(*Server)) *nodePair {
	t.Helper()
	t.Setenv("SHELL", "/bin/sh")
	base := vaulttest.LocalServer(t)
	email := vaulttest.Register(t, base, password)
	const token = "relay-token-0123456789"
	rs := relay.New(relay.Config{Token: token}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rts := httptest.NewUnstartedServer(rs.Handler())
	p := &nodePair{homeAuth: &lockedBuffer{}, homeConn: &lockedBuffer{}, awayConn: &lockedBuffer{}, rs: rs,
		relay: &gateListener{trackingListener: trackingListener{Listener: rts.Listener}}}
	rts.Listener = p.relay
	rts.Start()
	t.Cleanup(rts.Close)

	p.home = harnessBuild(t, t.TempDir(), func(s *Server) {
		s.authLog = slog.New(slog.NewTextHandler(p.homeAuth, nil))
		s.connLog = slog.New(slog.NewTextHandler(p.homeConn, nil))
		if prepareHome != nil {
			prepareHome(s)
		}
	})
	p.away = harnessBuild(t, t.TempDir(), func(s *Server) {
		s.connLog = slog.New(slog.NewTextHandler(p.awayConn, nil))
	})
	for _, h := range []*harness{p.home, p.away} {
		h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
		h.must("POST", "/login", map[string]any{"password": password})
	}
	enroll := func(h *harness, name string) string {
		h.must("PUT", "/transport", map[string]any{"transport": "relay"})
		h.must("PUT", "/relay", map[string]any{"url": rts.URL, "token": token})
		return h.must("POST", "/nodes/enroll", map[string]any{"name": name})["node"].(map[string]any)["id"].(string)
	}
	online := func(h *harness, id string) func() bool {
		return func() bool {
			for _, n := range h.must("GET", "/nodes", nil)["nodes"].([]any) {
				if m := n.(map[string]any); m["id"] == id && m["online"] == true {
					return true
				}
			}
			return false
		}
	}
	p.homeID = enroll(p.home, "家里")
	p.away.must("POST", "/sync", nil)
	p.awayID = enroll(p.away, "公司")
	p.home.must("POST", "/sync", nil)
	eventually(t, "away 看到 home 在线", online(p.away, p.homeID))
	eventually(t, "home 看到 away 在线", online(p.home, p.awayID))
	return p
}

// nextNotice 读到下一条 notice 消息，返回它的文字（空表示提示已消除）。输出和别的消息丢掉。
func nextNotice(t *testing.T, c *websocket.Conn, limit time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	for {
		kind, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("等待 notice 时连接结束: %v", err)
		}
		if kind != websocket.MessageText {
			continue
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["t"] == "notice" {
			text, _ := m["text"].(string)
			return text
		}
	}
}

// waitReattached 等数据流先报"连接中断、正在重新接上"，再报提示消除（已经重新接上）。
func waitReattached(t *testing.T, c *websocket.Conn, limit time.Duration) {
	t.Helper()
	if text := nextNotice(t, c, limit); text == "" {
		t.Fatal("连接中断后应先有提示")
	}
	for nextNotice(t, c, limit) != "" {
	}
}

// proxyShells 返回这台 Agent 上替别的 Agent 持有终端、现在还活着的代理进程数（旧方式的
// 远程终端）。进程退出后登记项还会留一阵（等它是不是只是暂时断开），所以看的是连接还在不在。
func (h *harness) proxyShells() int {
	in := &h.api.internal
	in.mu.Lock()
	defer in.mu.Unlock()
	n := 0
	for _, p := range in.proxies {
		p.mu.Lock()
		if p.shell && !p.files && p.conn != nil {
			n++
		}
		p.mu.Unlock()
	}
	return n
}

// sessions 返回这台 Agent 自己的会话列表。
func (h *harness) sessions() []map[string]any {
	h.t.Helper()
	var out []map[string]any
	for _, s := range h.must("GET", "/sessions", nil)["sessions"].([]any) {
		out = append(out, s.(map[string]any))
	}
	return out
}

// 别的 Agent 打开本机的终端之后，本机自己用它不该绕经那台 Agent：它是本机的一个会话，
// 本机的浏览器直接附着、接管；那台 Agent 离线不影响本机。
func TestRemoteShellHostDirect(t *testing.T) {
	p := newNodePair(t, "master password 直连终端")
	home, away := p.home, p.away
	home.must("PUT", "/settings", map[string]any{"remoteShell": true, "localShell": true})

	info := away.must("POST", "/sessions", map[string]any{"kind": "remote", "node": p.homeID, "cols": 100, "rows": 30})["session"].(map[string]any)
	sid := info["id"].(string)
	if info["kind"] != "remote" || info["path"] != p.homeID || info["title"] != "终端 · 家里" {
		t.Fatalf("away 的会话: %v", info)
	}
	aw := away.streamAs(sid, "away-tab")
	defer func() { _ = aw.CloseNow() }()
	send(t, aw, "echo from-away-$((1+1))\n")
	readUntil(t, aw, "from-away-2")

	// 它是 home 自己的会话：本机终端，标明由谁打开，打开者是控制端。
	list := home.sessions()
	if len(list) != 1 {
		t.Fatalf("home 的会话列表里应有 away 打开的终端: %v", list)
	}
	hs := list[0]
	hid := hs["id"].(string)
	if hs["kind"] != "local" || hs["path"] != "local" || hs["opener"] != p.awayID || hs["openerName"] != "公司" || hs["controlled"] != true || hs["attached"] != float64(1) {
		t.Fatalf("home 的会话: %v", hs)
	}
	if info["peer"] != hid {
		t.Fatalf("away 的会话应记着 home 上的会话 ID %s: %v", hid, info)
	}
	// 不能使用本机终端的浏览器（局域网来的，home 没有允许）看不到它。
	var lan atomic.Bool
	home.api.fromThisMachine = func(*http.Request) bool { return !lan.Load() }
	lan.Store(true)
	if got := home.sessions(); len(got) != 0 {
		t.Fatalf("不能用本机终端的浏览器不该看到这个会话: %v", got)
	}
	lan.Store(false)
	// away 的会话列表不把它再提供给 home：没有绕回去的入口。
	if got := home.must("GET", "/nodes/"+p.awayID+"/sessions", nil)["sessions"].([]any); len(got) != 0 {
		t.Fatalf("away 提供给 home 的会话里不该有 home 自己的终端: %v", got)
	}
	// 反过来，home 也不把它列给打开者：away 已经有这个标签了，再接入一次只会重复。
	// home 别的本机终端会话照常列出。
	other := home.must("POST", "/sessions", map[string]any{"kind": "local", "cols": 80, "rows": 24})["session"].(map[string]any)["id"].(string)
	if got := away.must("GET", "/nodes/"+p.homeID+"/sessions", nil)["sessions"].([]any); len(got) != 1 || got[0].(map[string]any)["id"] != other {
		t.Fatalf("home 提供给 away 的会话里应只有另一个本机终端，没有 away 自己打开的: %v", got)
	}
	home.must("DELETE", "/sessions/"+other, nil)

	// home 的浏览器直接附着：先是旁观，接管后能输入，away 变旁观。
	hw := home.streamAs(hid, "home-tab")
	defer func() { _ = hw.CloseNow() }()
	if st := readMsg(t, hw, "status"); st["control"] != false || st["controlled"] != true {
		t.Fatalf("home 的浏览器附着时应是旁观端: %v", st)
	}
	sendText(t, hw, `{"t":"take"}`)
	if c := readMsg(t, hw, "control"); c["you"] != true {
		t.Fatalf("%v", c)
	}
	if c := readMsg(t, aw, "control"); c["you"] != false || c["held"] != true {
		t.Fatalf("away 应变为旁观端: %v", c)
	}
	send(t, hw, "echo from-home-$((2+2))\n")
	readUntil(t, hw, "from-home-4")
	readUntil(t, aw, "from-home-4")
	if logs := p.homeConn.String(); strings.Contains(logs, "已拨到另一台 Agent") || strings.Contains(logs, "已接入另一台 Agent 上的会话") {
		t.Fatalf("home 使用自己的终端不该去接入 away：\n%s", logs)
	}

	// away 整个退出：home 照常使用。
	_ = aw.CloseNow()
	away.ts.Close()
	away.api.Close()
	send(t, hw, "echo still-$((3+3))\n")
	readUntil(t, hw, "still-6")
	if m := home.sessionInfo(hid); m == nil || m["exited"] != false {
		t.Fatalf("away 退出后 home 的会话应仍在运行: %v", m)
	}
}

// openRemote 让 away 打开 home 的终端，返回 away 这边的会话 ID 和 home 那边的会话 ID。
func (p *nodePair) openRemote() (sid, hid string) {
	p.away.t.Helper()
	info := p.away.must("POST", "/sessions", map[string]any{"kind": "remote", "node": p.homeID, "cols": 100, "rows": 30})["session"].(map[string]any)
	return info["id"].(string), info["peer"].(string)
}

// 打开者关闭它的标签：终端所在的机器上没有别的连接附着时终端结束，有时留给那边用。
// 打开的记录进"登录与账号"日志；两台 Agent 之间中断期间打开者敲的键不补发。
func TestRemoteShellOpenerClose(t *testing.T) {
	p := newNodePair(t, "master password 关闭远程终端")
	home, away := p.home, p.away
	home.must("PUT", "/settings", map[string]any{"remoteShell": true, "localShell": true})

	// 没有别人在用：随打开者关闭而结束。
	sid, hid := p.openRemote()
	aw := away.streamAs(sid, "away-tab")
	send(t, aw, "echo one-$((1+1))\n")
	readUntil(t, aw, "one-2")
	away.must("DELETE", "/sessions/"+sid, nil)
	_ = aw.CloseNow()
	eventually(t, "home 上的终端随之结束", func() bool { return home.sessionInfo(hid) == nil })

	// 打开的记录：会话 ID、打开者自报的节点 ID，没有终端内容。
	logs := p.homeAuth.String()
	if !strings.Contains(logs, "其他 Agent 打开了本机终端") || !strings.Contains(logs, "session="+hid) || !strings.Contains(logs, "from="+p.awayID) {
		t.Fatalf("home 的日志里应有打开的记录，带会话 ID 和对方的节点 ID：\n%s", logs)
	}
	if strings.Contains(logs, "one-2") {
		t.Fatal("日志里不该有终端内容")
	}

	// home 的浏览器附着着：打开者关闭只是离开，终端留给 home，附着数少一个，没有控制端了。
	sid, hid = p.openRemote()
	aw = away.streamAs(sid, "away-tab")
	readMsg(t, aw, "status")
	hw := home.streamAs(hid, "home-tab")
	defer func() { _ = hw.CloseNow() }()
	if st := readMsg(t, hw, "status"); st["control"] != false {
		t.Fatalf("%v", st)
	}
	eventually(t, "home 的会话有两个附着", func() bool { m := home.sessionInfo(hid); return m != nil && m["attached"] == float64(2) })
	away.must("DELETE", "/sessions/"+sid, nil)
	_ = aw.CloseNow()
	if c := readMsg(t, hw, "control"); c["you"] != false || c["held"] != false {
		t.Fatalf("打开者离开后 home 应得知没有控制端: %v", c)
	}
	eventually(t, "附着数少了一个", func() bool {
		m := home.sessionInfo(hid)
		return m != nil && m["attached"] == float64(1) && m["exited"] == false
	})
	sendText(t, hw, `{"t":"take"}`)
	readMsg(t, hw, "control")
	send(t, hw, "echo kept-$((2+2))\n")
	readUntil(t, hw, "kept-4")
	_ = hw.CloseNow()
	home.must("DELETE", "/sessions/"+hid, nil)

	// 中断期间打开者的输入不补发。
	sid, hid = p.openRemote()
	aw = away.streamAs(sid, "away-tab")
	defer func() { _ = aw.CloseNow() }()
	send(t, aw, "echo before-$((3+3))\n")
	readUntil(t, aw, "before-6")
	p.relay.cut()
	if text := nextNotice(t, aw, 30*time.Second); text == "" {
		t.Fatal("连接中断后应先有提示")
	}
	send(t, aw, "echo lost-$((4+4))\n")
	time.Sleep(300 * time.Millisecond)
	p.relay.restore()
	for nextNotice(t, aw, 60*time.Second) != "" {
	}
	send(t, aw, "echo after-$((5+5))\n")
	if out, _ := readUntilWithin(t, aw, "after-10", 30*time.Second); strings.Contains(out, "lost-8") {
		t.Fatalf("中断期间的输入不该在恢复后到达终端: %q", out)
	}
	if m := home.sessionInfo(hid); m == nil || m["exited"] != false {
		t.Fatalf("中断前后是同一个会话，应仍在运行: %v", m)
	}
}

// 两个开关的组合：打开终端只看"允许其他 Agent 打开本机终端"；打开者对自己打开的终端的
// 接入不归"允许其他 Agent 查看和接入本机会话"管，别的接入仍归它管。
func TestRemoteShellOpenerSwitches(t *testing.T) {
	p := newNodePair(t, "master password 远程终端的开关")
	home, away := p.home, p.away
	open := map[string]any{"kind": "remote", "node": p.homeID, "cols": 100, "rows": 30}
	exitedWithReason := func(id string) func() bool {
		return func() bool {
			m := away.sessionInfo(id)
			return m != nil && m["exited"] == true && m["exitError"] != nil
		}
	}

	// 没有允许打开本机终端：拒绝，home 上没有新建会话。
	home.must("PUT", "/settings", map[string]any{"localShell": true})
	away.expect("POST", "/sessions", open, 403, "REMOTE_SHELL_DISABLED")
	if list := home.sessions(); len(list) != 0 {
		t.Fatalf("被拒绝时 home 上不该有新会话: %v", list)
	}

	// 接入的开关关着、打开终端的开关开着：照样能打开和使用，列出仍被拒绝。
	home.must("PUT", "/settings", map[string]any{"remoteShell": true, "peerSessions": false})
	sid, hid := p.openRemote()
	aw := away.streamAs(sid, "away-tab")
	defer func() { _ = aw.CloseNow() }()
	send(t, aw, "echo ok-$((1+1))\n")
	readUntil(t, aw, "ok-2")
	away.expect("GET", "/nodes/"+p.homeID+"/sessions", nil, 403, "PEER_SESSIONS_DISABLED")
	away.must("DELETE", "/sessions/"+sid, nil)
	eventually(t, "打开者关闭后终端结束（结束的请求同样放行）", func() bool { return home.sessionInfo(hid) == nil })

	// 关掉接入的开关：打开者不被断开，普通的接入被断开。
	home.must("PUT", "/settings", map[string]any{"peerSessions": true})
	localID := home.must("POST", "/sessions", map[string]any{"kind": "local", "cols": 80, "rows": 24})["session"].(map[string]any)["id"].(string)
	plain := away.must("POST", "/sessions", map[string]any{"kind": "peer", "node": p.homeID, "session": localID, "cols": 80, "rows": 24})["session"].(map[string]any)["id"].(string)
	eventually(t, "普通的接入已接上", func() bool { m := home.sessionInfo(localID); return m != nil && m["attached"] == float64(1) })
	sid, hid = p.openRemote()
	aw2 := away.streamAs(sid, "away-tab")
	defer func() { _ = aw2.CloseNow() }()
	send(t, aw2, "echo mine-$((2+2))\n")
	readUntil(t, aw2, "mine-4")
	home.must("PUT", "/settings", map[string]any{"peerSessions": false})
	eventually(t, "普通的接入结束并带原因", func() bool {
		m := away.sessionInfo(plain)
		return m != nil && m["exited"] == true && strings.Contains(m["exitError"].(string), "不再允许")
	})
	send(t, aw2, "echo still-$((3+3))\n")
	readUntil(t, aw2, "still-6")
	if m := away.sessionInfo(sid); m == nil || m["exited"] != false {
		t.Fatalf("打开者的远程终端不该被断开: %v", m)
	}
	away.must("DELETE", "/sessions/"+plain, nil)
	home.must("DELETE", "/sessions/"+localID, nil)

	// 关掉"本机终端"的开关不影响别的 Agent 打开的终端：它归"允许其他 Agent 打开本机终端"管。
	// home 自己的本机终端照常随之结束。
	own := home.must("POST", "/sessions", map[string]any{"kind": "local", "cols": 80, "rows": 24})["session"].(map[string]any)["id"].(string)
	home.must("PUT", "/settings", map[string]any{"localShell": false})
	eventually(t, "home 自己的本机终端结束", func() bool {
		_, err := home.api.sessions.Get(own)
		return err != nil
	})
	send(t, aw2, "echo unaffected-$((5+5))\n")
	readUntil(t, aw2, "unaffected-10")
	home.must("PUT", "/settings", map[string]any{"localShell": true})

	// 关掉打开终端的开关：home 没有浏览器附着的结束，打开者看到会话已结束。
	home.must("PUT", "/settings", map[string]any{"remoteShell": false})
	eventually(t, "打开者的标签显示会话已结束", exitedWithReason(sid))
	eventually(t, "home 上无人使用的终端结束", func() bool { return home.sessionInfo(hid) == nil })
	away.must("DELETE", "/sessions/"+sid, nil)

	// 同样关掉开关，但 home 的浏览器附着着：终端留给 home，打开者被断开。
	home.must("PUT", "/settings", map[string]any{"remoteShell": true})
	sid, hid = p.openRemote()
	hw := home.streamAs(hid, "home-tab")
	defer func() { _ = hw.CloseNow() }()
	readMsg(t, hw, "status")
	eventually(t, "两个附着", func() bool { m := home.sessionInfo(hid); return m != nil && m["attached"] == float64(2) })
	home.must("PUT", "/settings", map[string]any{"remoteShell": false})
	eventually(t, "打开者的标签显示会话已结束", exitedWithReason(sid))
	sendText(t, hw, `{"t":"take"}`)
	send(t, hw, "echo home-$((4+4))\n")
	readUntil(t, hw, "home-8")
	if m := home.sessionInfo(hid); m == nil || m["exited"] != false {
		t.Fatalf("home 在用的终端应保留: %v", m)
	}
}

// 终端所在的 Agent 版本较旧（隧道协议 6）：照旧能打开，用的是原来的方式——终端不是它的会话，
// 打开者关闭标签时终端结束。
func TestRemoteShellOldHost(t *testing.T) {
	p := newNodePairWith(t, "master password 旧版本的远程终端", func(s *Server) { s.node.MaxProto = 6 })
	home, away := p.home, p.away
	home.must("PUT", "/settings", map[string]any{"remoteShell": true, "localShell": true})

	info := away.must("POST", "/sessions", map[string]any{"kind": "remote", "node": p.homeID, "cols": 100, "rows": 30})["session"].(map[string]any)
	sid := info["id"].(string)
	if info["kind"] != "remote" || info["peer"] != nil {
		t.Fatalf("对方版本较旧时应是原来的方式，不带对方的会话 ID: %v", info)
	}
	aw := away.streamAs(sid, "away-tab")
	defer func() { _ = aw.CloseNow() }()
	send(t, aw, "echo ok-$((1+1))\n")
	readUntil(t, aw, "ok-2")
	if list := home.sessions(); len(list) != 0 {
		t.Fatalf("原来的方式下终端不是 home 的会话: %v", list)
	}
	if n := home.proxyShells(); n != 1 {
		t.Fatalf("home 上应有一个替 away 持有终端的代理进程，实际 %d", n)
	}
	// 原来的方式走续传流：隧道被掐断期间的输入不丢，恢复后送达（新方式不补发，见上）。
	p.relay.killAll()
	send(t, aw, "echo sur-$((1+1))vived\n")
	readUntilWithin(t, aw, "sur-2vived", 30*time.Second)
	away.must("DELETE", "/sessions/"+sid, nil)
	eventually(t, "打开者关闭后终端结束", func() bool { return home.proxyShells() == 0 })
}

// 替别的 Agent 建好了终端，它却一直没来接入（它已经不等应答了）：过了等待期就收掉，不留到
// 保留时长。有人接入了的不收。自报的标识不合规、尺寸不合理的请求分别被拒绝和改成默认值。
func TestRemoteShellUnclaimed(t *testing.T) {
	p := newNodePair(t, "master password 没人认领的终端")
	home := p.home
	home.must("PUT", "/settings", map[string]any{"remoteShell": true, "localShell": true})
	old := openClaimWait
	openClaimWait = 1500 * time.Millisecond
	defer func() { openClaimWait = old }()

	// 正常打开并接入的：等待期过后还在。
	sid, hid := p.openRemote()
	// 没人来接入的：直接调钩子，模拟应答送不到对方。尺寸是对方给的，不合理时用默认值。
	orphan, err := home.api.peerOpen(1<<30, 0, p.awayID)
	if err != nil {
		t.Fatal(err)
	}
	if m := home.sessionInfo(orphan); m == nil || m["cols"] != float64(80) || m["rows"] != float64(24) {
		t.Fatalf("不合理的尺寸应换成 80x24: %v", m)
	}
	eventually(t, "没人接入的终端被收掉", func() bool { return home.sessionInfo(orphan) == nil })
	if m := home.sessionInfo(hid); m == nil || m["exited"] != false {
		t.Fatalf("有人接入的终端不该被收掉: %v", m)
	}
	p.away.must("DELETE", "/sessions/"+sid, nil)

	// 自报的标识不合规：拒绝，不建会话，日志里不出现它的原文。
	before := len(home.sessions())
	if _, err := home.api.peerOpen(80, 24, "bad id\nlevel=ERROR forged"); err == nil {
		t.Fatal("不合规的标识应被拒绝")
	}
	if _, err := home.api.peerOpen(80, 24, ""); err == nil {
		t.Fatal("没有自报标识应被拒绝")
	}
	if n := len(home.sessions()); n > before {
		t.Fatalf("被拒绝的请求不该建出会话（%d → %d）", before, n)
	}
	if strings.Contains(p.homeAuth.String(), "forged") {
		t.Fatalf("日志里不该有对方给的不合规内容：\n%s", p.homeAuth.String())
	}
}
