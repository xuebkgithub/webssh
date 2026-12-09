//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/sshx"
	"github.com/xuebkgithub/webssh/internal/sshx/sshtest"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// agentProc 是一个用真实可执行文件启动的主进程。
type agentProc struct {
	t    *testing.T
	bin  string
	dir  string
	base string
	cmd  *exec.Cmd
	http *http.Client
}

func (a *agentProc) start() {
	a.t.Helper()
	a.cmd = exec.Command(a.bin, "-data", a.dir)
	if err := a.cmd.Start(); err != nil {
		a.t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	a.http = &http.Client{Jar: jar, Timeout: 60 * time.Second}
	for i := 0; i < 100; i++ {
		if resp, err := a.http.Get(a.base + "/api/v1/status"); err == nil {
			resp.Body.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	a.t.Fatal("主进程没有启动")
}

func (a *agentProc) stop() {
	a.t.Helper()
	a.cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() { a.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		a.cmd.Process.Kill()
		a.t.Fatal("主进程没有在 10 秒内退出")
	}
}

// kill 不给主进程收尾的机会。自动更新在原地换成新程序（exec），对会话进程来说
// 和这一样：连接突然断开，套接字文件还留着。
func (a *agentProc) kill() {
	a.t.Helper()
	a.cmd.Process.Kill()
	a.cmd.Wait()
}

func (a *agentProc) do(method, path string, body any) (int, map[string]any) {
	a.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, a.base+"/api/v1"+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Origin", a.base)
	resp, err := a.http.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (a *agentProc) must(method, path string, body any) map[string]any {
	a.t.Helper()
	status, out := a.do(method, path, body)
	if status/100 != 2 {
		a.t.Fatalf("%s %s => %d %v\n%s", method, path, status, out, a.log())
	}
	return out
}

func (a *agentProc) log() string {
	b, _ := os.ReadFile(filepath.Join(a.dir, "agent.log"))
	return string(b)
}

func (a *agentProc) stream(id string) *websocket.Conn {
	a.t.Helper()
	u, _ := url.Parse(a.base)
	h := http.Header{"Origin": {a.base}}
	for _, c := range a.http.Jar.Cookies(u) {
		h.Add("Cookie", c.Name+"="+c.Value)
	}
	c, _, err := websocket.Dial(context.Background(), "ws://"+u.Host+"/api/v1/sessions/"+id+"/stream", &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		a.t.Fatalf("附着失败: %v", err)
	}
	return c
}

// holders 返回这个可执行文件启动的、仍在运行的会话进程。
func (a *agentProc) holders() []string {
	out, _ := exec.Command("pgrep", "-f", a.bin+" session").Output()
	return strings.Fields(string(out))
}

func readUntil(t *testing.T, c *websocket.Conn, want string) string {
	t.Helper()
	return readUntilWithin(t, c, want, 10*time.Second)
}

func readUntilWithin(t *testing.T, c *websocket.Conn, want string, limit time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	var out strings.Builder
	for !strings.Contains(out.String(), want) {
		typ, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("等待 %q 时连接结束: %v（已收到 %q）", want, err, out.String())
		}
		if typ == websocket.MessageBinary && len(data) > 0 {
			out.Write(data[1:])
		}
	}
	return out.String()
}

func typeIn(t *testing.T, c *websocket.Conn, text string) {
	t.Helper()
	if err := c.Write(context.Background(), websocket.MessageBinary, append([]byte{0x01}, text...)); err != nil {
		t.Fatal(err)
	}
}

// 用真实的可执行文件验证：主进程退出再启动，终端会话还在，之前的输出能重放，
// 还能继续输入；关闭会话后会话进程退出。
func TestSessionSurvivesAgentRestart(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 重启"
	email := vaulttest.Register(t, base, password)
	sshd := sshtest.Start(t, "host-pw", nil)
	host, portStr, _ := strings.Cut(sshd.Addr, ":")
	sshPort, _ := strconv.Atoi(portStr)

	// 数据目录用短路径，套接字放得下。
	dir, err := os.MkdirTemp("", "ws")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	bin := filepath.Join(dir, "webssh-agent-test")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("编译失败: %v\n%s", err, out)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	data := filepath.Join(dir, "d")
	os.MkdirAll(data, 0o700)
	os.WriteFile(filepath.Join(data, "config.json"), []byte(fmt.Sprintf(`{"port":%d,"autoUpdate":false,"sessionKeepMinutes":30,"autoLockMinutes":30}`, port)), 0o600)

	a := &agentProc{t: t, bin: bin, dir: data, base: fmt.Sprintf("http://127.0.0.1:%d", port)}
	t.Cleanup(func() {
		if a.cmd != nil && a.cmd.Process != nil {
			a.cmd.Process.Kill()
		}
		exec.Command("pkill", "-f", bin+" session").Run()
	})

	a.start()
	a.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
	a.must("POST", "/login", map[string]any{"password": password})
	asset := a.must("POST", "/assets", map[string]any{"name": "重启测试机", "host": host, "port": sshPort, "username": "u", "password": "host-pw"})
	fp := ssh.FingerprintSHA256(sshd.HostKey.PublicKey())
	res := a.must("POST", "/sessions", map[string]any{"assetId": asset["id"], "cols": 80, "rows": 24, "acceptHostKey": fp})
	sid := res["session"].(map[string]any)["id"].(string)

	ws := a.stream(sid)
	typeIn(t, ws, "before\n")
	readUntil(t, ws, "echo:before")
	ws.CloseNow()
	if n := len(a.holders()); n != 1 {
		t.Fatalf("应有 1 个会话进程，实际 %d 个\n%s", n, a.log())
	}

	// 主进程退出：会话进程留着。
	a.stop()
	time.Sleep(500 * time.Millisecond)
	if n := len(a.holders()); n != 1 {
		t.Fatalf("主进程退出后会话进程应仍在运行，实际 %d 个\n%s", n, a.log())
	}

	// 主进程回来：登录后会话还在列表里，ID 不变。
	a.start()
	a.must("POST", "/login", map[string]any{"password": password})
	var found map[string]any
	for i := 0; i < 100 && found == nil; i++ {
		for _, s := range a.must("GET", "/sessions", nil)["sessions"].([]any) {
			if m := s.(map[string]any); m["id"] == sid {
				found = m
			}
		}
		if found == nil {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if found == nil {
		t.Fatalf("重启后没有接回会话\n%s", a.log())
	}
	if found["exited"] != false || found["title"] != "重启测试机" || found["path"] != "direct" || found["assetId"] != asset["id"] {
		t.Fatalf("接回的会话信息不对: %v", found)
	}

	// 之前的输出能重放，还能继续输入。
	ws = a.stream(sid)
	if replayed := readUntil(t, ws, "echo:before"); !strings.Contains(replayed, "echo:before") {
		t.Fatalf("重放内容不完整: %q", replayed)
	}
	typeIn(t, ws, "after\n")
	readUntil(t, ws, "echo:after")
	ws.CloseNow()

	// 主进程被直接杀掉（没有收尾）再启动，会话同样接得回来。
	a.kill()
	a.start()
	a.must("POST", "/login", map[string]any{"password": password})
	found = nil
	for i := 0; i < 100 && found == nil; i++ {
		for _, s := range a.must("GET", "/sessions", nil)["sessions"].([]any) {
			if m := s.(map[string]any); m["id"] == sid {
				found = m
			}
		}
		if found == nil {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if found == nil {
		t.Fatalf("主进程被杀后没有接回会话\n%s", a.log())
	}
	ws = a.stream(sid)
	readUntil(t, ws, "echo:after")
	typeIn(t, ws, "third\n")
	readUntil(t, ws, "echo:third")
	ws.CloseNow()

	// 关闭会话：会话进程退出。
	a.must("DELETE", "/sessions/"+sid, nil)
	for i := 0; i < 50 && len(a.holders()) > 0; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if n := len(a.holders()); n != 0 {
		t.Fatalf("关闭会话后会话进程应退出，还剩 %d 个\n%s", n, a.log())
	}
	a.stop()
}

// newAgentProc 编译一份可执行文件到自己的目录（进程名因此各不相同），准备好数据目录。
func newAgentProc(t *testing.T, name string) *agentProc {
	t.Helper()
	dir, err := os.MkdirTemp("", "ws")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	bin := filepath.Join(dir, "webssh-agent-"+name)
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("编译失败: %v\n%s", err, out)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	data := filepath.Join(dir, "d")
	os.MkdirAll(data, 0o700)
	os.WriteFile(filepath.Join(data, "config.json"), []byte(fmt.Sprintf(`{"port":%d,"autoUpdate":false,"sessionKeepMinutes":30,"autoLockMinutes":30}`, port)), 0o600)
	a := &agentProc{t: t, bin: bin, dir: data, base: fmt.Sprintf("http://127.0.0.1:%d", port)}
	t.Cleanup(func() {
		if a.cmd != nil && a.cmd.Process != nil {
			a.cmd.Process.Kill()
		}
		exec.Command("pkill", "-f", bin+" session").Run()
	})
	return a
}

func (a *agentProc) waitFor(what string, limit time.Duration, ok func() bool) {
	a.t.Helper()
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if ok() {
			return
		}
	}
	a.t.Fatalf("等待超时: %s\n%s", what, a.log())
}

func (a *agentProc) session(id string) map[string]any {
	for _, s := range a.must("GET", "/sessions", nil)["sessions"].([]any) {
		if m := s.(map[string]any); m["id"] == id {
			return m
		}
	}
	return nil
}

// 经出口节点的会话，用真实的可执行文件验证续传：出口端的主进程被杀掉再启动（不输入主密码）、
// 发起端的主进程重启，终端会话都还在，断开期间输入的内容不丢；关闭会话后两边的会话进程都退出。
func TestRelaySessionSurvivesRestarts(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 续传"
	email := vaulttest.Register(t, base, password)
	sshd := sshtest.Start(t, "host-pw", nil)
	host, portStr, _ := strings.Cut(sshd.Addr, ":")
	sshPort, _ := strconv.Atoi(portStr)

	const token = "relay-token-0123456789"
	rs := relay.New(relay.Config{Token: token}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rts := httptest.NewServer(rs.Handler())
	defer rts.Close()

	home, away := newAgentProc(t, "home"), newAgentProc(t, "away")
	for _, a := range []*agentProc{home, away} {
		a.start()
		a.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
		a.must("POST", "/login", map[string]any{"password": password})
	}
	home.must("PUT", "/transport", map[string]any{"transport": "relay"})
	home.must("PUT", "/relay", map[string]any{"url": rts.URL, "token": token})
	nodeID := home.must("POST", "/nodes/enroll", map[string]any{"name": "家里"})["node"].(map[string]any)["id"].(string)
	away.must("POST", "/sync", nil)
	online := func() bool {
		list := away.must("GET", "/nodes", nil)["nodes"].([]any)
		return len(list) == 1 && list[0].(map[string]any)["online"] == true
	}
	away.waitFor("节点上线", 20*time.Second, online)

	asset := away.must("POST", "/assets", map[string]any{"name": "内网主机", "host": host, "port": sshPort, "username": "u",
		"password": "host-pw", "route": "relay", "hostKey": sshx.FormatHostKey(sshd.HostKey.PublicKey())})
	info := away.must("POST", "/sessions", map[string]any{"assetId": asset["id"], "cols": 80, "rows": 24})["session"].(map[string]any)
	sid := info["id"].(string)
	if info["path"] != nodeID {
		t.Fatalf("应经出口节点 %s，实际 %v", nodeID, info["path"])
	}
	ws := away.stream(sid)
	typeIn(t, ws, "one\n")
	readUntil(t, ws, "echo:one")
	away.waitFor("两边各有一个会话进程", 5*time.Second, func() bool { return len(away.holders()) == 1 && len(home.holders()) == 1 })
	exitHolder := home.holders()[0]

	// 出口端的主进程被杀掉（自动更新时原地替换也是这样）：到目标主机的连接由会话进程留着。
	home.kill()
	typeIn(t, ws, "typed while exit is down\n")
	time.Sleep(1500 * time.Millisecond)
	if s := away.session(sid); s == nil || s["exited"] != false || s["notice"] == nil {
		t.Fatalf("隧道断开期间会话应保留并带着提示: %v\n%s", s, away.log())
	}
	// 出口端重新启动，不输入主密码。发起端自动接上，断开期间输入的内容送达。
	home.start()
	readUntilWithin(t, ws, "echo:typed while exit is down", 60*time.Second)
	if got := home.holders(); len(got) != 1 || got[0] != exitHolder {
		t.Fatalf("出口端的会话进程应是原来那个（%s），实际 %v", exitHolder, got)
	}
	away.waitFor("提示消除", 10*time.Second, func() bool { s := away.session(sid); return s != nil && s["notice"] == nil })

	// 发起端的主进程重启：登录后会话接回来，经出口节点的连接重新接上。
	ws.CloseNow()
	away.stop()
	time.Sleep(500 * time.Millisecond)
	if len(away.holders()) != 1 || len(home.holders()) != 1 {
		t.Fatalf("发起端主进程退出后，两边的会话进程都应留着: %v %v", away.holders(), home.holders())
	}
	away.start()
	away.must("POST", "/login", map[string]any{"password": password})
	away.waitFor("接回会话", 10*time.Second, func() bool { return away.session(sid) != nil })
	ws = away.stream(sid)
	readUntil(t, ws, "echo:typed while exit is down")
	typeIn(t, ws, "after away restart\n")
	readUntilWithin(t, ws, "echo:after away restart", 60*time.Second)
	if got := home.holders(); len(got) != 1 || got[0] != exitHolder {
		t.Fatalf("出口端的会话进程应是原来那个（%s），实际 %v", exitHolder, got)
	}
	ws.CloseNow()

	// 关闭会话：两边的会话进程都退出。
	away.must("DELETE", "/sessions/"+sid, nil)
	away.waitFor("两边的会话进程退出", 15*time.Second, func() bool { return len(away.holders()) == 0 && len(home.holders()) == 0 })
	if strings.Contains(home.log()+away.log(), "host-pw") || strings.Contains(home.log()+away.log(), password) {
		t.Fatal("日志里出现了凭据")
	}
}

// 接入另一台 Agent 上的会话，用真实的可执行文件验证：对端的主进程被杀掉再启动（不输入主密码），
// 这边的接入不结束、不需要任何操作，期间有"正在重新接上"的提示，恢复后输出接着来，
// 不缺也不重。
func TestPeerAttachSurvivesRestart(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	base := vaulttest.LocalServer(t)
	const password = "master password 接入不断"
	email := vaulttest.Register(t, base, password)
	const token = "relay-token-0123456789"
	rs := relay.New(relay.Config{Token: token}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rts := httptest.NewServer(rs.Handler())
	defer rts.Close()

	home, away := newAgentProc(t, "home"), newAgentProc(t, "away")
	for _, a := range []*agentProc{home, away} {
		a.start()
		a.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
		a.must("POST", "/login", map[string]any{"password": password})
	}
	home.must("PUT", "/transport", map[string]any{"transport": "relay"})
	home.must("PUT", "/relay", map[string]any{"url": rts.URL, "token": token})
	nodeID := home.must("POST", "/nodes/enroll", map[string]any{"name": "家里"})["node"].(map[string]any)["id"].(string)
	// 用本机终端当被接入的会话：它要对别的 Agent 可见，得同时允许远程终端。
	home.must("PUT", "/settings", map[string]any{"localShell": true, "remoteShell": true})
	away.must("POST", "/sync", nil)
	away.waitFor("节点上线", 20*time.Second, func() bool {
		list := away.must("GET", "/nodes", nil)["nodes"].([]any)
		return len(list) == 1 && list[0].(map[string]any)["online"] == true
	})

	// home 上的会话每 0.2 秒输出一个递增的数字。home 自己的浏览器发完命令就离开。
	sid := home.must("POST", "/sessions", map[string]any{"kind": "local", "cols": 80, "rows": 24})["session"].(map[string]any)["id"].(string)
	hb := home.stream(sid)
	typeIn(t, hb, "i=0; while :; do i=$((i+1)); echo \"n-$i-\"; sleep 0.2; done\n")
	readUntil(t, hb, "n-2-")
	_ = hb.CloseNow()

	pid := away.must("POST", "/sessions", map[string]any{"kind": "peer", "node": nodeID, "session": sid, "cols": 80, "rows": 24})["session"].(map[string]any)["id"].(string)
	aw := away.stream(pid)
	defer func() { _ = aw.CloseNow() }()
	// away 再打开一个 home 的终端：它是 home 的会话，记着由谁打开。重启之后这一项要还在。
	opened := away.must("POST", "/sessions", map[string]any{"kind": "remote", "node": nodeID, "cols": 80, "rows": 24})["session"].(map[string]any)
	if opened["peer"] == nil || opened["peer"] == "" {
		t.Fatalf("两台都是新版本，远程终端应是 home 的一个会话: %v", opened)
	}

	// 读 away 的数据流：输出攒起来，记下出现过的提示。连接不该结束。
	var out strings.Builder
	var notices []string
	readTo := func(want string, limit time.Duration) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		for !strings.Contains(out.String(), want) {
			typ, data, err := aw.Read(ctx)
			if err != nil {
				t.Fatalf("等待 %q 时 away 的数据流结束了: %v\n提示: %v\naway 日志:\n%s", want, err, notices, away.log())
			}
			if typ == websocket.MessageBinary && len(data) > 0 {
				out.Write(data[1:])
				continue
			}
			var m map[string]any
			_ = json.Unmarshal(data, &m)
			if m["t"] == "notice" {
				notices = append(notices, fmt.Sprint(m["text"]))
			}
			if m["t"] == "exit" {
				t.Fatalf("接入不该结束: %v\naway 日志:\n%s", m, away.log())
			}
		}
	}
	readTo("n-6-", 20*time.Second)

	// 对端的主进程被杀掉，过一会儿再启动，不登录。
	home.kill()
	time.Sleep(2 * time.Second)
	home.start()

	// 找出重启前收到的最后一个数字，再等它往后走 20 个。
	last := 0
	for _, f := range strings.Split(out.String(), "n-") {
		if n, err := strconv.Atoi(strings.SplitN(f, "-", 2)[0]); err == nil && n > last {
			last = n
		}
	}
	readTo(fmt.Sprintf("n-%d-", last+20), 90*time.Second)

	// 再来一次，这回让对端的主进程正常退出（自动更新、手动重启是这样）：它退出时会放下会话、
	// 清空会话表，这不等于会话没了，away 不能因此结束接入。
	last = 0
	for _, f := range strings.Split(out.String(), "n-") {
		if n, err := strconv.Atoi(strings.SplitN(f, "-", 2)[0]); err == nil && n > last {
			last = n
		}
	}
	home.stop()
	time.Sleep(2 * time.Second)
	home.start()
	readTo(fmt.Sprintf("n-%d-", last+20), 90*time.Second)

	// 数字从第一个到最后一个连续：没有缺的，也没有重复的。
	var seq []int
	for _, line := range strings.Split(out.String(), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "n-") && strings.HasSuffix(line, "-") {
			if n, err := strconv.Atoi(strings.Trim(line, "n-")); err == nil {
				seq = append(seq, n)
			}
		}
	}
	if len(seq) < 20 {
		t.Fatalf("收到的数字太少: %v", seq)
	}
	for i := 1; i < len(seq); i++ {
		if seq[i] != seq[i-1]+1 {
			t.Fatalf("输出在 %d 之后不连续（接着是 %d）。全部: %v\n提示: %v", seq[i-1], seq[i], seq, notices)
		}
	}
	sawRejoin := false
	for _, n := range notices {
		if strings.Contains(n, "正在重新接上") {
			sawRejoin = true
		}
	}
	if !sawRejoin {
		t.Fatalf("重启期间应有“正在重新接上”的提示: %v", notices)
	}
	if len(notices) == 0 || notices[len(notices)-1] != "" {
		t.Fatalf("恢复后提示应消除: %v", notices)
	}
	// away 这边的会话一直在，没有标为结束。
	for _, s := range away.must("GET", "/sessions", nil)["sessions"].([]any) {
		if m := s.(map[string]any); m["id"] == pid && m["exited"] != false {
			t.Fatalf("接入的会话不该结束: %v", m)
		}
	}
	away.must("DELETE", "/sessions/"+pid, nil)

	// away 打开的那个终端：away 这边没有结束；home 重启两次之后仍记着它是别的 Agent 打开的。
	if m := away.session(opened["id"].(string)); m == nil || m["exited"] != false {
		t.Fatalf("away 打开的远程终端不该结束: %v", m)
	}
	home.must("POST", "/login", map[string]any{"password": password})
	hs := home.session(opened["peer"].(string))
	if hs == nil || hs["kind"] != "local" || hs["opener"] == nil || hs["opener"] == "" {
		t.Fatalf("home 重启后应仍记着这个终端由谁打开: %v", hs)
	}
}

// 别的 Agent 打开的本机终端，在本机关着"允许其他 Agent 查看和接入本机的终端会话"时也能用
// （打开者的接入由"允许其他 Agent 打开本机终端"放行），本机的主进程重启之后打开者能重新接上。
// 这是端到端的核对。重启期间"说不准是不是打开者"的那一小段窗口这里碰不碰得上看时序，
// 那个判断本身由 internal/webapi 的 TestPeerOpenedNotReady 和 internal/tunnel 的
// TestOpenerBypassAndEndIfUnused 覆盖。
func TestOpenedTerminalSurvivesRestartWithAttachOff(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	base := vaulttest.LocalServer(t)
	const password = "master password 开关关着也不断"
	email := vaulttest.Register(t, base, password)
	const token = "relay-token-0123456789"
	rs := relay.New(relay.Config{Token: token}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rts := httptest.NewServer(rs.Handler())
	defer rts.Close()

	home, away := newAgentProc(t, "home"), newAgentProc(t, "away")
	for _, a := range []*agentProc{home, away} {
		a.start()
		a.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
		a.must("POST", "/login", map[string]any{"password": password})
	}
	home.must("PUT", "/transport", map[string]any{"transport": "relay"})
	home.must("PUT", "/relay", map[string]any{"url": rts.URL, "token": token})
	nodeID := home.must("POST", "/nodes/enroll", map[string]any{"name": "家里"})["node"].(map[string]any)["id"].(string)
	home.must("PUT", "/settings", map[string]any{"remoteShell": true, "peerSessions": false})
	away.must("POST", "/sync", nil)
	away.waitFor("节点上线", 20*time.Second, func() bool {
		list := away.must("GET", "/nodes", nil)["nodes"].([]any)
		return len(list) == 1 && list[0].(map[string]any)["online"] == true
	})

	opened := away.must("POST", "/sessions", map[string]any{"kind": "remote", "node": nodeID, "cols": 80, "rows": 24})["session"].(map[string]any)
	sid := opened["id"].(string)
	if opened["peer"] == nil || opened["peer"] == "" {
		t.Fatalf("应是新方式的远程终端: %v", opened)
	}
	aw := away.stream(sid)
	defer func() { _ = aw.CloseNow() }()
	typeIn(t, aw, "i=0; while :; do i=$((i+1)); echo \"n-$i-\"; sleep 0.2; done\n")

	var out strings.Builder
	readTo := func(want string, limit time.Duration) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		for !strings.Contains(out.String(), want) {
			typ, data, err := aw.Read(ctx)
			if err != nil {
				t.Fatalf("等待 %q 时 away 的数据流结束了: %v\naway 日志:\n%s", want, err, away.log())
			}
			if typ == websocket.MessageBinary && len(data) > 0 {
				out.Write(data[1:])
				continue
			}
			var m map[string]any
			_ = json.Unmarshal(data, &m)
			if m["t"] == "exit" {
				t.Fatalf("远程终端不该结束: %v\naway 日志:\n%s", m, away.log())
			}
		}
	}
	readTo("n-5-", 20*time.Second)

	// 强杀和正常退出各一次：正常退出时主进程会先清空会话表再关隧道，那一小段也说不准。
	for _, stop := range []func(){home.kill, home.stop} {
		last := 0
		for _, f := range strings.Split(out.String(), "n-") {
			if n, err := strconv.Atoi(strings.SplitN(f, "-", 2)[0]); err == nil && n > last {
				last = n
			}
		}
		stop()
		time.Sleep(2 * time.Second)
		home.start()
		readTo(fmt.Sprintf("n-%d-", last+20), 90*time.Second)
	}
	if m := away.session(sid); m == nil || m["exited"] != false {
		t.Fatalf("远程终端不该结束: %v", m)
	}
	away.must("DELETE", "/sessions/"+sid, nil)
}
