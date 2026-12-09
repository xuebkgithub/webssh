package webapi

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func peerForwards(h *harness, node string) (list map[string]map[string]any, locked bool) {
	h.t.Helper()
	r := h.must("GET", "/nodes/"+node+"/forwards", nil)
	list = map[string]map[string]any{}
	for _, f := range r["forwards"].([]any) {
		m := f.(map[string]any)
		list[m["id"].(string)] = m
	}
	return list, r["locked"] == true
}

// heldConn 是一条经转发保持着的连接。
type heldConn struct{ c net.Conn }

func holdThrough(t *testing.T, port int) *heldConn {
	t.Helper()
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	h := &heldConn{c}
	h.mustEcho(t, "先确认是通的")
	return h
}

func (h *heldConn) mustEcho(t *testing.T, msg string) {
	t.Helper()
	_ = h.c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := h.c.Write([]byte(msg)); err != nil {
		t.Fatalf("连接应当还在: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(h.c, buf); err != nil || string(buf) != msg {
		t.Fatalf("连接应当还在: got %q err=%v", buf, err)
	}
}

func (h *heldConn) mustClosed(t *testing.T) {
	t.Helper()
	_ = h.c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := h.c.Read(make([]byte, 1)); err == nil {
		t.Fatal("连接应当已经断开")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("连接应当已经断开，实际只是读超时")
	}
}

func (h *harness) activity() time.Time {
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	return h.api.lastActivity
}

// 查看、启动、停止另一台 Agent 上的端口转发：home 上有转发，away 经隧道管理它们。
// 启停的规则和 home 自己的界面相同；home 有自己的放行开关，只能在 home 上改；每次启停都记日志。
func TestPeerForwards(t *testing.T) {
	const password = "master password 管理转发"
	p := newNodePair(t, password)
	home, away := p.home, p.away
	_, targetPort := tcpEcho(t)

	// 三条转发，出口节点都是 home：
	//   库    home 是监听节点，自动启动
	//   代理  带用户名和密码的 SOCKS5，home 不是监听节点
	//   占用  home 是监听节点，端口被别的程序占着
	libPort, socksPort := unusedPort(t), unusedPort(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	busyPort := busy.Addr().(*net.TCPAddr).Port
	create := func(body map[string]any) string {
		body["exitNode"] = p.homeID
		return away.must("POST", "/assets", body)["id"].(string)
	}
	lib := create(map[string]any{"kind": "tcp", "name": "库", "host": "127.0.0.1", "port": targetPort,
		"listen": map[string]any{p.homeID: map[string]any{"auto": true, "port": libPort}}})
	socks := create(map[string]any{"kind": "socks5", "name": "代理", "listenPort": socksPort, "username": "u-secret", "password": "p-secret"})
	taken := create(map[string]any{"kind": "tcp", "name": "占用", "host": "127.0.0.1", "port": targetPort,
		"listen": map[string]any{p.homeID: map[string]any{"port": busyPort}}})
	home.must("POST", "/sync", nil)
	eventually(t, "home 上的库自动启动", func() bool { return forwardByID(home, lib)["state"] == "listening" })

	// 开关默认打开，away 看得到 home 允许管理转发。
	if st := home.must("GET", "/settings", nil); st["peerForwards"] != true {
		t.Fatalf("开关默认应当打开: %v", st["peerForwards"])
	}
	remotes := away.must("GET", "/terminals?refresh=1", nil)["remotes"].([]any)
	if len(remotes) != 1 || remotes[0].(map[string]any)["forwards"] != true {
		t.Fatalf("away 应看到 home 允许管理转发: %v", remotes)
	}

	// 列出：和 home 自己看到的一样；不算 home 的用户活动。
	before := home.activity()
	time.Sleep(20 * time.Millisecond)
	list, locked := peerForwards(away, p.homeID)
	if locked || len(list) != 3 {
		t.Fatalf("locked=%v list=%v", locked, list)
	}
	if f := list[lib]; f["state"] != "listening" || f["listen"] != fmt.Sprintf("127.0.0.1:%d", libPort) || f["name"] != "库" || f["auto"] != true || f["listener"] != true {
		t.Fatalf("库: %v", f)
	}
	if f := list[socks]; f["state"] != "stopped" || f["listener"] != false {
		t.Fatalf("代理: %v", f)
	}
	if after := home.activity(); !after.Equal(before) {
		t.Fatalf("远程查看不该推迟 home 的自动锁定: %v -> %v", before, after)
	}

	// 不是另一个节点：404。
	away.expect("GET", "/nodes/"+p.awayID+"/forwards", nil, 404, "NODE_OFFLINE")
	away.expect("GET", "/nodes/n-000000000000/forwards", nil, 404, "NODE_OFFLINE")
	away.expect("POST", "/nodes/"+p.awayID+"/forwards/"+lib+"/start", nil, 404, "NODE_OFFLINE")
	away.expect("POST", "/nodes/"+p.awayID+"/forwards/"+lib+"/stop", nil, 404, "NODE_OFFLINE")

	// 停止：和 home 手动停止等价。自动启动的在 home 下次解锁之前不再自己起来。
	if r := away.must("POST", "/nodes/"+p.homeID+"/forwards/"+lib+"/stop", nil); r["stopped"] != true {
		t.Fatalf("停止: %v", r)
	}
	if forwardByID(home, lib)["state"] != "stopped" {
		t.Fatal("home 上的库应当已经停止")
	}
	if r := away.must("POST", "/nodes/"+p.homeID+"/forwards/"+lib+"/stop", nil); r["stopped"] != false {
		t.Fatalf("停一条没在运行的: %v", r)
	}
	home.must("POST", "/sync", nil)
	if forwardByID(home, lib)["state"] != "stopped" {
		t.Fatal("远程停掉的自动转发，同步之后不该自己起来")
	}
	home.must("POST", "/lock", nil)
	home.must("POST", "/login", map[string]any{"password": password})
	eventually(t, "home 再次解锁后库自动启动", func() bool { return forwardByID(home, lib)["state"] == "listening" })

	// 启动：home 不是监听节点时只绑 127.0.0.1、用默认端口；之前的手动停止记号被清除。
	if r := away.must("POST", "/nodes/"+p.homeID+"/forwards/"+socks+"/start", nil); r["listen"] != fmt.Sprintf("127.0.0.1:%d", socksPort) {
		t.Fatalf("启动代理: %v", r)
	}
	if forwardByID(home, socks)["state"] != "listening" {
		t.Fatal("home 上的代理应当在监听")
	}
	away.must("POST", "/nodes/"+p.homeID+"/forwards/"+lib+"/stop", nil)
	if r := away.must("POST", "/nodes/"+p.homeID+"/forwards/"+lib+"/start", nil); r["listen"] != fmt.Sprintf("127.0.0.1:%d", libPort) {
		t.Fatalf("启动库: %v", r)
	}
	home.api.reconcileForwards()
	if forwardByID(home, lib)["state"] != "listening" {
		t.Fatal("远程启动之后应当在监听")
	}
	// 已经在运行的再启动一遍：不重启，正在用的连接不断。
	held := holdThrough(t, libPort)
	if r := away.must("POST", "/nodes/"+p.homeID+"/forwards/"+lib+"/start", nil); r["listen"] != fmt.Sprintf("127.0.0.1:%d", libPort) {
		t.Fatalf("再启动一遍: %v", r)
	}
	held.mustEcho(t, "重复启动不打断连接")
	// 远程停止：经它的连接断开。
	away.must("POST", "/nodes/"+p.homeID+"/forwards/"+lib+"/stop", nil)
	held.mustClosed(t)
	away.must("POST", "/nodes/"+p.homeID+"/forwards/"+lib+"/start", nil)
	// 对方随手给的 ID：不在"手动停止"的记号里留下东西。
	away.must("POST", "/nodes/"+p.homeID+"/forwards/never-existed/stop", nil)
	home.api.forwards.mu.Lock()
	_, marked := home.api.forwards.stopped["never-existed"]
	home.api.forwards.mu.Unlock()
	if marked {
		t.Fatal("停止一个不存在的转发不该留下记号")
	}
	home.must("POST", "/lock", nil)
	home.must("POST", "/login", map[string]any{"password": password})
	eventually(t, "手动停止的记号已清除，解锁后照常自动启动", func() bool { return forwardByID(home, lib)["state"] == "listening" })

	// 启动失败：把 home 的原因带回来，带上 home 的名称。
	r := away.expect("POST", "/nodes/"+p.homeID+"/forwards/"+taken+"/start", nil, 409, "FORWARD_PORT_IN_USE")
	if msg, _ := r["message"].(string); !strings.Contains(msg, "家里") || !strings.Contains(msg, fmt.Sprint(busyPort)) {
		t.Fatalf("说明里应带 home 的名称和端口: %v", r)
	}
	if f := forwardByID(home, taken); f["state"] != "error" || !strings.Contains(f["error"].(string), fmt.Sprint(busyPort)) {
		t.Fatalf("home 自己的界面上也应显示没能启动: %v", f)
	}
	away.expect("POST", "/nodes/"+p.homeID+"/forwards/no-such-forward/start", nil, 404, "NOT_FOUND")

	// home 的保险库锁着：只列正在运行的，不能启动，能停止。
	home.must("POST", "/lock", nil)
	list, locked = peerForwards(away, p.homeID)
	if !locked || len(list) != 2 || list[lib] == nil || list[socks] == nil {
		t.Fatalf("锁着时只列正在运行的: locked=%v list=%v", locked, list)
	}
	r = away.expect("POST", "/nodes/"+p.homeID+"/forwards/"+taken+"/start", nil, 409, "PEER_VAULT_LOCKED")
	if msg, _ := r["message"].(string); !strings.Contains(msg, "家里") {
		t.Fatalf("说明里应带 home 的名称: %v", r)
	}
	if r := away.must("POST", "/nodes/"+p.homeID+"/forwards/"+socks+"/stop", nil); r["stopped"] != true {
		t.Fatalf("锁着时也能停: %v", r)
	}
	home.must("POST", "/login", map[string]any{"password": password})

	// 日志：启动、停止各有记录，带转发的 ID、名称和对方的节点 ID；没有 SOCKS5 的用户名和密码；
	// 放行的列出不逐条记。
	auth := p.homeAuth.String()
	for _, want := range []string{lib, socks, "库", "代理", p.awayID} {
		if !strings.Contains(auth, want) {
			t.Fatalf("home 的日志里应有 %q:\n%s", want, auth)
		}
	}
	if strings.Contains(auth, "u-secret") || strings.Contains(auth, "p-secret") {
		t.Fatalf("日志里不该有 SOCKS5 的用户名和密码:\n%s", auth)
	}
	if n := strings.Count(auth, "启动了本机的端口转发"); n != 4 {
		t.Fatalf("成功的启动应记 4 条，实际 %d:\n%s", n, auth)
	}
	if n := strings.Count(auth, "停止了本机的端口转发"); n != 6 {
		t.Fatalf("停止应记 6 条，实际 %d:\n%s", n, auth)
	}
	// 没在运行的转发被停止时，保险库解锁着就查得到名称。
	if !strings.Contains(auth, "wasRunning=false") || strings.Count(auth, "name=库") < 5 {
		t.Fatalf("停止没在运行的转发也应带名称:\n%s", auth)
	}
	if n := strings.Count(auth, "没能启动本机的端口转发"); n != 3 {
		t.Fatalf("失败的启动应记 3 条，实际 %d:\n%s", n, auth)
	}
	lines := strings.Count(auth, "\n")
	for i := 0; i < 5; i++ {
		peerForwards(away, p.homeID)
	}
	if got := strings.Count(p.homeAuth.String(), "\n"); got != lines {
		t.Fatalf("放行的列出不该逐条记日志: %d -> %d", lines, got)
	}

	// 反过来：home 管 away 上的转发，home 自己的连接日志里有记录，失败的也记。
	home.expect("POST", "/nodes/"+p.awayID+"/forwards/no-such-forward/start", nil, 404, "NOT_FOUND")
	if c := p.homeConn.String(); !strings.Contains(c, "没能启动另一台 Agent 上的端口转发") || !strings.Contains(c, "no-such-forward") {
		t.Fatalf("发起的一方应记下失败的启动:\n%s", c)
	}
	home.must("POST", "/nodes/"+p.awayID+"/forwards/"+socks+"/start", nil)
	home.must("POST", "/nodes/"+p.awayID+"/forwards/"+socks+"/stop", nil)
	conn := p.homeConn.String()
	if !strings.Contains(conn, "已启动另一台 Agent 上的端口转发") || !strings.Contains(conn, "已停止另一台 Agent 上的端口转发") || !strings.Contains(conn, socks) {
		t.Fatalf("发起的一方应在连接日志里记下启动和停止:\n%s", conn)
	}

	// 开关只能在 home 自己的浏览器里改。
	var lan atomic.Bool
	home.api.fromThisMachine = func(*http.Request) bool { return !lan.Load() }
	lan.Store(true)
	home.expect("PUT", "/settings", map[string]any{"peerForwards": false}, 403, "LOCAL_ONLY")
	if st := home.must("GET", "/settings", nil); st["peerForwards"] != true {
		t.Fatal("被拒绝的修改不该生效")
	}
	lan.Store(false)

	// 关掉开关：三种请求都被拒绝并记日志，正在运行的转发不受影响；终端会话的开关不受它影响。
	kept := holdThrough(t, libPort)
	if st := home.must("PUT", "/settings", map[string]any{"peerForwards": false}); st["peerForwards"] != false || st["peerSessions"] != true {
		t.Fatalf("设置: %v", st)
	}
	r = away.expect("GET", "/nodes/"+p.homeID+"/forwards", nil, 403, "PEER_FORWARDS_DISABLED")
	if msg, _ := r["message"].(string); !strings.Contains(msg, "家里") {
		t.Fatalf("说明里应带 home 的名称: %v", r)
	}
	away.expect("POST", "/nodes/"+p.homeID+"/forwards/"+socks+"/start", nil, 403, "PEER_FORWARDS_DISABLED")
	away.expect("POST", "/nodes/"+p.homeID+"/forwards/"+lib+"/stop", nil, 403, "PEER_FORWARDS_DISABLED")
	if forwardByID(home, lib)["state"] != "listening" {
		t.Fatal("关掉开关不该影响正在运行的转发")
	}
	kept.mustEcho(t, "关掉开关不断开原有的连接")
	echoThrough(t, libPort, "开关关着时转发照常")
	away.must("GET", "/nodes/"+p.homeID+"/sessions", nil)
	auth = p.homeAuth.String()
	if n := strings.Count(auth, "拒绝了其他 Agent 对本机端口转发的请求"); n != 3 {
		t.Fatalf("被拒绝的请求应各记一条，实际 %d:\n%s", n, auth)
	}
	// 一模一样的拒绝接着再来：30 秒内不重复记。
	for i := 0; i < 3; i++ {
		away.expect("POST", "/nodes/"+p.homeID+"/forwards/"+lib+"/stop", nil, 403, "PEER_FORWARDS_DISABLED")
	}
	if n := strings.Count(p.homeAuth.String(), "拒绝了其他 Agent 对本机端口转发的请求"); n != 3 {
		t.Fatalf("同样的拒绝不该刷屏，实际 %d 条", n)
	}
	remotes = away.must("GET", "/terminals?refresh=1", nil)["remotes"].([]any)
	if len(remotes) != 1 || remotes[0].(map[string]any)["forwards"] != false {
		t.Fatalf("关掉之后 away 应看到 home 不允许管理转发: %v", remotes)
	}

	// 只允许管理转发的 Agent 也要列出来：home 关掉会话接入（远程终端本来就关着），打开转发管理。
	home.must("PUT", "/settings", map[string]any{"peerForwards": true, "peerSessions": false})
	remotes = away.must("GET", "/terminals?refresh=1", nil)["remotes"].([]any)
	if len(remotes) != 1 {
		t.Fatalf("只允许管理转发的 Agent 也应列出: %v", remotes)
	}
	if m := remotes[0].(map[string]any); m["forwards"] != true || m["shell"] != false || m["sessions"] != false {
		t.Fatalf("%v", m)
	}
	// 两个开关互相独立：会话接入关着，转发照样能列。
	away.expect("GET", "/nodes/"+p.homeID+"/sessions", nil, 403, "PEER_SESSIONS_DISABLED")
	if list, _ := peerForwards(away, p.homeID); list[lib] == nil {
		t.Fatalf("会话接入关着时转发应照样能列: %v", list)
	}
}

// 对方的隧道协议版本是 7：转发的三个接口都说明要先更新它，会话列表照常能用。
func TestPeerForwardsUnsupportedByOldNode(t *testing.T) {
	p := newNodePairWith(t, "master password 旧版本的转发", func(s *Server) { s.node.MaxProto = 7 })
	r := p.away.expect("GET", "/nodes/"+p.homeID+"/forwards", nil, 502, "PEER_FORWARDS_UNSUPPORTED")
	if msg, _ := r["message"].(string); !strings.Contains(msg, "家里") || !strings.Contains(msg, "更新") {
		t.Fatalf("说明里应指出要先更新 home: %v", r)
	}
	p.away.expect("POST", "/nodes/"+p.homeID+"/forwards/x/start", nil, 502, "PEER_FORWARDS_UNSUPPORTED")
	p.away.expect("POST", "/nodes/"+p.homeID+"/forwards/x/stop", nil, 502, "PEER_FORWARDS_UNSUPPORTED")
	p.away.must("GET", "/nodes/"+p.homeID+"/sessions", nil)
	remotes := p.away.must("GET", "/terminals?refresh=1", nil)["remotes"].([]any)
	if len(remotes) != 1 || remotes[0].(map[string]any)["forwards"] != false || remotes[0].(map[string]any)["sessions"] != true {
		t.Fatalf("%v", remotes)
	}
}
