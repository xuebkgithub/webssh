//go:build !windows

package webapi

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/sshx/sshtest"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// lockedBuffer 是可以并发写的缓冲，测试用它接住日志。
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (h *harness) sessionInfo(id string) map[string]any {
	h.t.Helper()
	for _, s := range h.must("GET", "/sessions", nil)["sessions"].([]any) {
		if m := s.(map[string]any); m["id"] == id {
			return m
		}
	}
	return nil
}

// 查看和接入另一台 Agent 上的会话：home 上有会话在跑，away 能列出、接入（旁观或接管）、结束；
// home 的开关默认允许，只能在 home 自己的界面上改，关掉时已有的接入断开。
// 规则本身在 internal/session、internal/tunnel、internal/hold 里有单元测试，这里核对两台 Agent 接起来之后的行为。
func TestPeerSessions(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	base := vaulttest.LocalServer(t)
	const password = "master password 接入会话"
	email := vaulttest.Register(t, base, password)
	sshd := sshtest.Start(t, "host-pw", nil)
	host, port, _ := strings.Cut(sshd.Addr, ":")
	p, _ := strconv.Atoi(port)

	const token = "relay-token-0123456789"
	rs := relay.New(relay.Config{Token: token}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rts := httptest.NewServer(rs.Handler())
	defer rts.Close()

	var homeAuth lockedBuffer
	home := harnessBuild(t, t.TempDir(), func(s *Server) { s.authLog = slog.New(slog.NewTextHandler(&homeAuth, nil)) })
	away := harnessAt(t, t.TempDir())
	for _, h := range []*harness{home, away} {
		h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
		h.must("POST", "/login", map[string]any{"password": password})
	}
	home.must("PUT", "/transport", map[string]any{"transport": "relay"})
	home.must("PUT", "/relay", map[string]any{"url": rts.URL, "token": token})
	nodeID := home.must("POST", "/nodes/enroll", map[string]any{"name": "家里"})["node"].(map[string]any)["id"].(string)
	away.must("POST", "/sync", nil)
	eventually(t, "节点上线", func() bool {
		list := away.must("GET", "/nodes", nil)["nodes"].([]any)
		return len(list) == 1 && list[0].(map[string]any)["online"] == true
	})

	// away 也登记为节点：这样它向 home 自报得出节点 ID（没登记的 Agent 没有 ID 可报，home 的
	// 日志里记的是"没有自报"）。
	away.must("PUT", "/transport", map[string]any{"transport": "relay"})
	away.must("PUT", "/relay", map[string]any{"url": rts.URL, "token": token})
	awayID := away.must("POST", "/nodes/enroll", map[string]any{"name": "公司"})["node"].(map[string]any)["id"].(string)

	// home 上：一个 SSH 终端会话，home 自己的浏览器附着着（是控制端）；再开一个本机终端会话。
	asset := home.must("POST", "/assets", map[string]any{"name": "web-1", "host": host, "port": p, "username": "u", "password": "host-pw"})
	fp := ssh.FingerprintSHA256(sshd.HostKey.PublicKey())
	sid := home.must("POST", "/sessions", map[string]any{"assetId": asset["id"], "cols": 120, "rows": 30, "acceptHostKey": fp})["session"].(map[string]any)["id"].(string)
	hb := home.streamAs(sid, "home-tab")
	defer func() { _ = hb.CloseNow() }()
	if st := readMsg(t, hb, "status"); st["control"] != true {
		t.Fatalf("%v", st)
	}
	send(t, hb, "before\n")
	readUntil(t, hb, "echo:before")
	home.must("PUT", "/settings", map[string]any{"localShell": true})
	localID := home.must("POST", "/sessions", map[string]any{"kind": "local", "cols": 80, "rows": 24})["session"].(map[string]any)["id"].(string)

	// 默认允许：away 的终端列表里有 home（能看会话，不能新开终端）。
	rem := away.must("GET", "/terminals?refresh=1", nil)["remotes"].([]any)
	if len(rem) != 1 || rem[0].(map[string]any)["sessions"] != true || rem[0].(map[string]any)["shell"] != false {
		t.Fatalf("终端列表: %v", rem)
	}
	if st := home.must("GET", "/settings", nil); st["peerSessions"] != true {
		t.Fatalf("开关默认应是允许: %v", st)
	}

	// 列出：只有 SSH 会话。本机终端的会话要 home 同时允许远程终端才可见。
	listOf := func() []any {
		return away.must("GET", "/nodes/"+nodeID+"/sessions", nil)["sessions"].([]any)
	}
	list := listOf()
	if len(list) != 1 || list[0].(map[string]any)["id"] != sid || list[0].(map[string]any)["title"] != "web-1" ||
		list[0].(map[string]any)["attached"] != float64(1) || list[0].(map[string]any)["controlled"] != true {
		t.Fatalf("会话列表: %v", list)
	}
	home.must("PUT", "/settings", map[string]any{"remoteShell": true})
	if list = listOf(); len(list) != 2 {
		t.Fatalf("允许远程终端后本机终端的会话应可见: %v", list)
	}
	// 接入着本机终端的会话时，home 关掉"允许其他 Agent 打开本机终端"：那个会话对别的 Agent
	// 不再可见，已有的接入也要断开；会话本身还在。
	lp := away.must("POST", "/sessions", map[string]any{"kind": "peer", "node": nodeID, "session": localID, "cols": 80, "rows": 24})["session"].(map[string]any)["id"].(string)
	eventually(t, "接入了本机终端的会话", func() bool { m := home.sessionInfo(localID); return m != nil && m["attached"] == float64(1) })
	home.must("PUT", "/settings", map[string]any{"remoteShell": false})
	eventually(t, "对本机终端会话的接入结束", func() bool {
		m := away.sessionInfo(lp)
		return m != nil && m["exited"] == true && m["exitError"] != nil
	})
	if m := home.sessionInfo(localID); m == nil || m["exited"] != false {
		t.Fatalf("home 的本机终端会话应仍在运行: %v", m)
	}
	away.must("DELETE", "/sessions/"+lp, nil)
	if list = listOf(); len(list) != 1 {
		t.Fatalf("关掉后本机终端的会话不该再可见: %v", list)
	}
	home.must("DELETE", "/sessions/"+localID, nil)
	away.expect("GET", "/nodes/nope/sessions", nil, 404, "NODE_OFFLINE")

	// 接入：home 的浏览器是控制端，所以 away 是旁观端；先重放之前的输出，尺寸是 home 的。
	attach := map[string]any{"kind": "peer", "node": nodeID, "session": sid, "cols": 80, "rows": 24}
	away.expect("POST", "/sessions", map[string]any{"kind": "peer", "node": nodeID, "session": "nope"}, 404, "NOT_FOUND")
	info := away.must("POST", "/sessions", attach)["session"].(map[string]any)
	pid := info["id"].(string)
	if info["kind"] != "peer" || info["path"] != nodeID || info["peer"] != sid || info["title"] != "web-1 @ 家里" {
		t.Fatalf("接入的会话: %v", info)
	}
	aw := away.streamAs(pid, "away-tab")
	defer func() { _ = aw.CloseNow() }()
	replayed, msgs := readUntil(t, aw, "echo:before")
	if len(msgs) == 0 || msgs[0]["t"] != "status" {
		t.Fatalf("应先收到 status: %v（%q）", msgs, replayed)
	}
	eventually(t, "away 得知自己是旁观端、home 的尺寸", func() bool {
		m := away.sessionInfo(pid)
		return m != nil && m["controlled"] == true && m["cols"] == float64(120) && m["rows"] == float64(30)
	})
	// 重复接入：还是那一个。
	if again := away.must("POST", "/sessions", attach); again["existing"] != true || again["session"].(map[string]any)["id"] != pid {
		t.Fatalf("重复接入应返回已有的会话: %v", again)
	}
	// 旁观端的输入和尺寸不生效；home 的输入两边都看得到。
	send(t, aw, "viewer\n")
	sendText(t, aw, `{"t":"resize","cols":70,"rows":20}`)
	send(t, hb, "one\n")
	if out, _ := readUntil(t, hb, "echo:one"); strings.Contains(out, "viewer") || strings.Contains(out, "size:70x20") {
		t.Fatalf("旁观端的输入或尺寸作用到了终端: %q", out)
	}
	readUntil(t, aw, "echo:one")

	// 跨 Agent 接管：away 成为控制端，home 的浏览器变旁观。
	sendText(t, aw, `{"t":"take"}`)
	if c := readMsg(t, aw, "control"); c["you"] != true {
		t.Fatalf("%v", c)
	}
	if c := readMsg(t, hb, "control"); c["you"] != false || c["held"] != true {
		t.Fatalf("%v", c)
	}
	send(t, hb, "stale\n")
	send(t, aw, "two\n")
	if out, _ := readUntil(t, aw, "echo:two"); strings.Contains(out, "stale") {
		t.Fatalf("原控制端的输入不该再生效: %q", out)
	}
	// away 上第二个浏览器：本机这一层它是旁观端。
	aw2 := away.streamAs(pid, "away-tab-2")
	if st := readMsg(t, aw2, "status"); st["control"] != false || st["controlled"] != true {
		t.Fatalf("away 的第二个浏览器应是旁观端: %v", st)
	}
	_ = aw2.CloseNow()

	// 关闭 away 的标签：只是不再接入。home 的会话还在，并得知没有控制端了。
	away.must("DELETE", "/sessions/"+pid, nil)
	if c := readMsg(t, hb, "control"); c["you"] != false || c["held"] != false {
		t.Fatalf("away 离开后 home 应得知没有控制端: %v", c)
	}
	if m := home.sessionInfo(sid); m == nil || m["exited"] != false {
		t.Fatalf("home 的会话应仍在运行: %v", m)
	}

	// 开关只能在 home 自己的浏览器里改。
	var lan atomic.Bool
	home.api.fromThisMachine = func(*http.Request) bool { return !lan.Load() }
	lan.Store(true)
	home.expect("PUT", "/settings", map[string]any{"peerSessions": false}, 403, "LOCAL_ONLY")
	lan.Store(false)

	// 再接入一次，然后 home 关掉开关：接入结束并带原因，home 的会话不受影响；之后列不出、接不上。
	pid = away.must("POST", "/sessions", attach)["session"].(map[string]any)["id"].(string)
	eventually(t, "重新接入", func() bool { m := home.sessionInfo(sid); return m != nil && m["attached"] == float64(2) })
	if st := home.must("PUT", "/settings", map[string]any{"peerSessions": false}); st["peerSessions"] != false {
		t.Fatalf("设置: %v", st)
	}
	eventually(t, "接入结束", func() bool {
		m := away.sessionInfo(pid)
		return m != nil && m["exited"] == true && strings.Contains(m["exitError"].(string), "不再允许")
	})
	if m := home.sessionInfo(sid); m == nil || m["exited"] != false {
		t.Fatalf("home 的会话应仍在运行: %v", m)
	}
	away.expect("GET", "/nodes/"+nodeID+"/sessions", nil, 403, "PEER_SESSIONS_DISABLED")
	away.must("DELETE", "/sessions/"+pid, nil)
	away.expect("POST", "/sessions", attach, 403, "PEER_SESSIONS_DISABLED")
	away.expect("DELETE", "/nodes/"+nodeID+"/sessions/"+sid, nil, 403, "PEER_SESSIONS_DISABLED")

	// 打开开关，从 away 结束 home 的会话。
	home.must("PUT", "/settings", map[string]any{"peerSessions": true})
	away.expect("DELETE", "/nodes/"+nodeID+"/sessions/nope", nil, 404, "NOT_FOUND")
	away.must("DELETE", "/nodes/"+nodeID+"/sessions/"+sid, nil)
	eventually(t, "home 的会话结束", func() bool { return home.sessionInfo(sid) == nil })
	if list = listOf(); len(list) != 0 {
		t.Fatalf("结束后不该还在列表里: %v", list)
	}

	// home 的"登录与账号"日志：接入、接管、结束、被拒绝的请求都有，带会话 ID 和对方自报的节点 ID。
	logs := homeAuth.String()
	for _, want := range []string{"其他 Agent 接入了本机的会话", "其他 Agent 接管了本机会话的控制", "其他 Agent 结束了本机的会话", "本机没有允许", "不存在或不可见"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("home 的日志里应有 %q：\n%s", want, logs)
		}
	}
	if !strings.Contains(logs, "session="+sid) || !strings.Contains(logs, "from="+awayID) {
		t.Fatalf("日志应带会话 ID 和对方自报的节点 ID：\n%s", logs)
	}
	if strings.Contains(logs, "echo:") {
		t.Fatal("日志里不该有终端内容")
	}
}
