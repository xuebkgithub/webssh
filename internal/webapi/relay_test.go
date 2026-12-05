package webapi

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"net/http"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/sshx"
	"github.com/xuebkgithub/webssh/internal/sshx/sshtest"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

func harnessAt(t *testing.T, dir string) *harness {
	t.Helper()
	return harnessBuild(t, dir, nil)
}

// harnessBuild 在 dir 上起一个 Agent。prepare 在后台角色启动之前调用，用来替换依赖。
func harnessBuild(t *testing.T, dir string, prepare func(*Server)) *harness {
	t.Helper()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	api := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	api.Version = "test"
	if prepare != nil {
		prepare(api)
	}
	api.Start()
	ts := httptest.NewServer(api.Handler())
	t.Cleanup(func() { ts.Close(); api.Close() })
	jar, _ := cookiejar.New(nil)
	return &harness{t: t, api: api, ts: ts, http: &http.Client{Jar: jar, Timeout: 60 * time.Second}}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("等待超时: " + what)
}

func unreachable(context.Context, string, time.Duration) (net.Conn, error) {
	return nil, fmt.Errorf("%w: 模拟不在同一网络", sshx.ErrUnreachable)
}

func assetByID(h *harness, id string) map[string]any {
	for _, a := range h.must("GET", "/assets", nil)["assets"].([]any) {
		if m := a.(map[string]any); m["id"] == id {
			return m
		}
	}
	h.t.Fatalf("找不到资产 %s", id)
	return nil
}

// 两台 Agent 用同一个账号：home 登记为出口节点，away 经 Relay 连到只有 home 能到的主机。
func TestRelayEndToEnd(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 中继"
	email := vaulttest.Register(t, base, password)
	sshd := sshtest.Start(t, "host-pw", nil)
	host, portStr, _ := strings.Cut(sshd.Addr, ":")
	var port int
	fmt.Sscan(portStr, &port)
	fp := ssh.FingerprintSHA256(sshd.HostKey.PublicKey())

	const token = "relay-token-0123456789"
	rs := relay.New(relay.Config{Token: token}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rs.Version = "0.1.0"
	rs.Latest = func() string { return "0.2.0" }
	rts := httptest.NewUnstartedServer(rs.Handler())
	tracked := &trackingListener{Listener: rts.Listener}
	rts.Listener = tracked
	rts.Start()
	defer rts.Close()
	relayURL := "ws" + strings.TrimPrefix(rts.URL, "http")

	homeDir := t.TempDir()
	home, away := harnessAt(t, homeDir), harnessAt(t, t.TempDir())
	for _, h := range []*harness{home, away} {
		h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
		h.must("POST", "/login", map[string]any{"password": password})
	}

	// 默认的传输是 Tailscale：本机没入网时不能登记，也不会去碰 Relay。切到 Relay 后才是下面的行为。
	home.expect("POST", "/nodes/enroll", map[string]any{"name": "家里"}, 409, "TAILNET_NOT_JOINED")
	home.expect("PUT", "/transport", map[string]any{"transport": "carrier-pigeon"}, 400, "BAD_REQUEST")
	if st := home.must("PUT", "/transport", map[string]any{"transport": "relay"})["relay"].(map[string]any); st["transport"] != "relay" {
		t.Fatalf("切换传输方式后的状态: %v", st)
	}

	// 没配置 Relay 时不能登记；令牌不对的设置不会被保存。
	home.expect("POST", "/nodes/enroll", map[string]any{"name": "家里"}, 409, "RELAY_UNAVAILABLE")
	home.expect("PUT", "/relay", map[string]any{"url": relayURL, "token": "wrong-token-000000"}, 502, "RELAY_UNAVAILABLE")
	home.expect("PUT", "/relay", map[string]any{"url": "ftp://x", "token": token}, 400, "BAD_REQUEST")
	home.must("PUT", "/relay", map[string]any{"url": rts.URL, "token": token})
	got := home.must("GET", "/relay", nil)
	if got["url"] != relayURL || got["tokenSet"] != true || strings.Contains(fmt.Sprint(got), token) {
		t.Fatalf("Relay 设置: %v", got)
	}

	// 登记出口节点：本机留下节点文件，保险库里多一个节点。
	enrolled := home.must("POST", "/nodes/enroll", map[string]any{"name": "家里"})
	nodeID := enrolled["node"].(map[string]any)["id"].(string)
	if fi, err := os.Stat(filepath.Join(homeDir, "node.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("节点文件: %v %v", fi, err)
	}
	local, _ := os.ReadFile(filepath.Join(homeDir, "node.json"))
	if strings.Contains(string(local), "host-pw") || strings.Contains(string(local), password) {
		t.Fatal("节点文件里不应有任何凭据")
	}
	away.must("POST", "/sync", nil)
	eventually(t, "节点上线", func() bool {
		nodes := away.must("GET", "/nodes", nil)
		list := nodes["nodes"].([]any)
		return len(list) == 1 && list[0].(map[string]any)["online"] == true && list[0].(map[string]any)["self"] == false
	})
	st := away.must("GET", "/status", nil)["relay"].(map[string]any)
	if st["configured"] != true || st["connected"] != true || st["updateAvailable"] != true {
		t.Fatalf("状态里的 Relay: %v", st)
	}
	// 网络诊断：用 Relay 时是到 Relay 的分段探测和经 Relay 到节点的探测。
	dg := away.must("GET", "/diag", nil)
	peers := dg["nodes"].([]any)
	if dg["transport"] != "relay" || dg["tailnet"] != nil || len(peers) != 1 || peers[0].(map[string]any)["online"] != true || peers[0].(map[string]any)["path"] != "relay" {
		t.Fatalf("诊断: %v", dg)
	}
	if rl := dg["relay"].(map[string]any); rl["configured"] != true || rl["websocket"] != "unknown" || rl["probe"] != nil || strings.Contains(fmt.Sprint(dg), token) {
		t.Fatalf("还没探测过时的 Relay 部分: %v", rl)
	}
	if rp := away.must("POST", "/diag/relay", nil); rp["kind"] != "ok" || rp["version"] != "0.1.0" || rp["nodesOnline"] != float64(1) || rp["ok"] != true {
		t.Fatalf("探测 Relay: %v", rp)
	}
	pg := away.must("POST", "/diag/ping", map[string]any{"id": nodeID})
	if ms, _ := pg["tunnelMs"].(float64); ms <= 0 || pg["reused"] != false || pg["path"] != "relay" {
		t.Fatalf("探测节点: %v", pg)
	}
	away.expect("POST", "/diag/ping", map[string]any{"id": "n-000000000000"}, 400, "BAD_REQUEST")
	dg = away.must("GET", "/diag", nil)
	if rl := dg["relay"].(map[string]any); rl["websocket"] != "ok" || rl["probe"].(map[string]any)["kind"] != "ok" {
		t.Fatalf("探测之后的 Relay 部分: %v", rl)
	}
	// 本机是出口节点时，控制连接在线就说明 WebSocket 能过。
	if rl := home.must("GET", "/diag", nil)["relay"].(map[string]any); rl["websocket"] != "ok" || rl["exit"].(map[string]any)["connected"] != true {
		t.Fatalf("出口节点上的 Relay 部分: %v", rl)
	}
	if vp := home.must("POST", "/diag/vault", nil); vp["ok"] != true || vp["kind"] != "ok" {
		t.Fatalf("探测 Vaultwarden: %v", vp)
	}
	if vd := home.must("GET", "/diag", nil)["vault"].(map[string]any); vd["online"] != true || vd["probe"].(map[string]any)["ok"] != true {
		t.Fatalf("诊断里的保险库: %v", vd)
	}

	if self := home.must("GET", "/nodes", nil)["nodes"].([]any)[0].(map[string]any); self["self"] != true {
		t.Fatalf("home 应认出自己: %v", self)
	}

	// away 所在的网络到不了目标主机。
	away.api.dialDirect = unreachable
	mk := func(name, route string) string {
		return away.must("POST", "/assets", map[string]any{"name": name, "host": host, "port": port,
			"username": "u", "password": "host-pw", "route": route})["id"].(string)
	}

	// B01 + B07：自动路由，直连不通，经出口节点；首次连接确认指纹，节点被记回条目。
	id := mk("内网主机", "auto")
	unknown := away.expect("POST", "/sessions", map[string]any{"assetId": id}, 409, "HOST_KEY_UNKNOWN")
	if unknown["fingerprint"] != fp || unknown["path"] != nodeID || unknown["pathName"] != "经 家里" {
		t.Fatalf("%v", unknown)
	}
	if sshd.AuthAttempts.Load() != 0 {
		t.Fatal("确认指纹前不应发送凭据")
	}
	res := away.must("POST", "/sessions", map[string]any{"assetId": id, "cols": 80, "rows": 24, "acceptHostKey": fp, "path": nodeID})
	sess := res["session"].(map[string]any)
	if sess["path"] != nodeID || sess["pathName"] != "家里" || sess["transport"] != "relay" {
		t.Fatalf("会话路径: %v", sess)
	}
	ws := away.stream(sess["id"].(string))
	send(t, ws, "via relay\n")
	_, msgs := readUntil(t, ws, "echo:via relay")
	if msgs[0]["path"] != nodeID {
		t.Fatalf("status: %v", msgs)
	}
	// 这一次是用户指定的路径：主机公钥写回，出口节点不写回。
	if a := assetByID(away, id); a["exitNode"] != "" || a["hostKey"] == "" {
		t.Fatalf("指定路径时只应写回主机公钥: %v", a)
	}
	if away.api.ActiveTunnels() != 1 || home.api.ActiveTunnels() != 1 {
		t.Fatalf("隧道数: away=%d home=%d", away.api.ActiveTunnels(), home.api.ActiveTunnels())
	}

	// 第二条会话复用同一条隧道，步骤里能看到先试直连、再走节点。
	away.api.paths.forget(id)
	res = away.must("POST", "/sessions", map[string]any{"assetId": id})
	steps := res["steps"].([]any)
	if len(steps) != 2 || steps[0].(map[string]any)["ok"] != false || steps[1].(map[string]any)["ok"] != true {
		t.Fatalf("步骤: %v", steps)
	}
	if away.api.ActiveTunnels() != 1 {
		t.Fatal("应复用隧道")
	}
	// 这一次是自动探测到的：节点写回条目。
	if a := assetByID(away, id); a["exitNode"] != nodeID {
		t.Fatalf("自动找到的出口节点应写回条目: %v", a)
	}

	// B02：回到同一网络后自动改为直连。
	away.api.dialDirect = sshx.DialTCP
	away.api.paths.forget(id)
	res = away.must("POST", "/sessions", map[string]any{"assetId": id})
	if p := res["session"].(map[string]any)["path"]; p != "direct" {
		t.Fatalf("同一网络应直连: %v", p)
	}

	// B06：当前网络里同一地址上是另一台主机 → 指纹不一致，自动改走出口节点，不向冒牌主机发送凭据。
	impostor := sshtest.Start(t, "host-pw", nil)
	away.api.dialDirect = func(ctx context.Context, _ string, d time.Duration) (net.Conn, error) {
		return sshx.DialTCP(ctx, impostor.Addr, d)
	}
	away.api.paths.forget(id)
	res = away.must("POST", "/sessions", map[string]any{"assetId": id})
	if p := res["session"].(map[string]any)["path"]; p != nodeID {
		t.Fatalf("指纹不一致时应改走出口节点: %v", p)
	}
	if impostor.AuthAttempts.Load() != 0 {
		t.Fatal("不应向指纹不一致的主机发送凭据")
	}
	// 只许直连的资产：没有别的路可走，停止并告警。
	h := away.must("PATCH", "/assets/"+id, map[string]any{"route": "direct"})
	_ = h
	away.expect("POST", "/sessions", map[string]any{"assetId": id}, 409, "HOST_KEY_MISMATCH")
	if impostor.AuthAttempts.Load() != 0 {
		t.Fatal("不应向指纹不一致的主机发送凭据")
	}

	// 只经出口节点的资产不做直连探测。
	only := mk("只走中继", "relay")
	calls := 0
	away.api.dialDirect = func(context.Context, string, time.Duration) (net.Conn, error) {
		calls++
		return unreachable(nil, "", 0)
	}
	away.expect("POST", "/sessions", map[string]any{"assetId": only}, 409, "HOST_KEY_UNKNOWN")
	if calls != 0 {
		t.Fatal("route=relay 不应尝试直连")
	}

	// 密码错误：立即停止，不换路径重试。
	bad := away.must("POST", "/assets", map[string]any{"name": "密码错", "host": host, "port": port,
		"username": "u", "password": "nope", "hostKey": sshx.FormatHostKey(sshd.HostKey.PublicKey())})["id"].(string)
	before := sshd.AuthAttempts.Load()
	away.expect("POST", "/sessions", map[string]any{"assetId": bad}, 502, "AUTH_FAILED")
	if n := sshd.AuthAttempts.Load() - before; n != 1 {
		t.Fatalf("认证尝试 %d 次，应为 1 次", n)
	}

	// B05：出口节点重启后不输入主密码自动上线。
	home.ts.Close()
	home.api.Close()
	eventually(t, "节点下线", func() bool {
		return away.must("GET", "/nodes", nil)["nodes"].([]any)[0].(map[string]any)["online"] == false
	})
	away.api.dialDirect = unreachable
	offline := away.expect("POST", "/sessions", map[string]any{"assetId": only, "acceptHostKey": fp, "path": nodeID}, 502, "NODE_OFFLINE")
	if offline["steps"] == nil {
		t.Fatalf("失败时应带诊断步骤: %v", offline)
	}
	home2 := harnessAt(t, homeDir)
	if home2.must("GET", "/status", nil)["unlocked"] != false {
		t.Fatal("重启后的出口节点应处于未解锁状态")
	}
	eventually(t, "节点重新上线", func() bool {
		return away.must("GET", "/nodes", nil)["nodes"].([]any)[0].(map[string]any)["online"] == true
	})
	res = away.must("POST", "/sessions", map[string]any{"assetId": only, "acceptHostKey": fp, "path": nodeID})
	ws2 := away.stream(res["session"].(map[string]any)["id"].(string))
	send(t, ws2, "after restart\n")
	readUntil(t, ws2, "echo:after restart")

	// B09：Relay 重启（所有连接被掐断）→ 会话不结束：出口节点自动重连，隧道重建后续传，
	// 原来的终端接着用，断开期间输入的内容也不丢。
	sid2 := res["session"].(map[string]any)["id"].(string)
	tracked.killAll()
	send(t, ws2, "survived\n")
	_, msgs = readUntilWithin(t, ws2, "echo:survived", 30*time.Second)
	for _, m := range msgs {
		if m["t"] == "exit" {
			t.Fatalf("隧道断开后会话不应结束: %v", m)
		}
	}
	eventually(t, "出口节点重连", func() bool {
		return away.must("GET", "/nodes", nil)["nodes"].([]any)[0].(map[string]any)["online"] == true
	})
	// 提示在接上之后消除；重新附着能看到之前的输出。
	eventually(t, "断线提示消除", func() bool {
		for _, s := range away.must("GET", "/sessions", nil)["sessions"].([]any) {
			if m := s.(map[string]any); m["id"] == sid2 {
				return m["notice"] == nil && m["exited"] == false
			}
		}
		return false
	})
	ws2.CloseNow()
	ws2 = away.stream(sid2)
	readUntil(t, ws2, "echo:survived")
	send(t, ws2, "again\n")
	readUntil(t, ws2, "echo:again")
	res = away.must("POST", "/sessions", map[string]any{"assetId": only})
	ws3 := away.stream(res["session"].(map[string]any)["id"].(string))
	send(t, ws3, "reconnected\n")
	readUntil(t, ws3, "echo:reconnected")

	// 连接中断期间关掉会话：隧道重建后要通知出口端，它那边的连接不用等保留时长就释放。
	proxies := func() int {
		in := &home2.api.internal
		in.mu.Lock()
		defer in.mu.Unlock()
		n := 0
		for _, p := range in.proxies {
			p.mu.Lock()
			if p.conn != nil { // 会话进程还连着的才算；退出的要过一会儿才从表里清掉
				n++
			}
			p.mu.Unlock()
		}
		return n
	}
	away.must("DELETE", "/sessions/"+res["session"].(map[string]any)["id"].(string), nil)
	eventually(t, "只剩一条被代理的连接", func() bool { return proxies() == 1 })
	tracked.killAll()
	eventually(t, "会话带上断线提示", func() bool {
		for _, s := range away.must("GET", "/sessions", nil)["sessions"].([]any) {
			if m := s.(map[string]any); m["id"] == sid2 {
				return m["notice"] != nil
			}
		}
		return false
	})
	away.must("DELETE", "/sessions/"+sid2, nil)
	eventually(t, "出口端释放了连接", func() bool { return proxies() == 0 })

	// 移除节点。
	away.must("DELETE", "/nodes/"+nodeID, nil)
	if n := away.must("GET", "/nodes", nil)["nodes"].([]any); len(n) != 0 {
		t.Fatalf("节点应已移除: %v", n)
	}
	away.expect("POST", "/sessions", map[string]any{"assetId": only, "acceptHostKey": fp, "path": nodeID}, 502, "NODE_OFFLINE")
	// 被移除的那台机器没有解锁，也马上得到通知，停止充当出口。
	eventually(t, "被移除的节点停止充当出口", func() bool { return home2.api.node.NodeID() == "" })
}

// trackingListener 记下所有接入的连接，用来模拟 Relay 重启时连接全部中断。
type trackingListener struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func (l *trackingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.mu.Lock()
		l.conns = append(l.conns, c)
		l.mu.Unlock()
	}
	return c, err
}

func (l *trackingListener) killAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		c.Close()
	}
	l.conns = nil
}
