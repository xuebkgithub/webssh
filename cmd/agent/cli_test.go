//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// cli 用真实的可执行文件执行一条管理命令，返回标准输出、标准错误和退出码。
func (a *agentProc) cli(stdin string, args ...string) (string, string, int) {
	a.t.Helper()
	cmd := exec.Command(a.bin, append(args, "-data", a.dir)...)
	var out, errb bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &out, &errb
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			a.t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	return out.String(), errb.String(), code
}

// 命令行管理：无界面机器上从配置到解锁的全过程，以及各命令的退出码。
func TestCLI(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 命令行"
	email := vaulttest.Register(t, base, password)
	a := newAgentProc(t, "cli")

	// 没在运行：退出码 2；只读配置文件就能回答的命令照常工作。
	if _, errs, code := a.cli("", "status"); code != exitNotRunning || !strings.Contains(errs, "没有在运行") {
		t.Fatalf("没在运行时 status: %d %q", code, errs)
	}
	if out, _, code := a.cli("", "status", "-json"); code != exitNotRunning || !strings.Contains(out, `"running": false`) {
		t.Fatalf("没在运行时 status -json: %d %q", code, out)
	}
	if out, _, code := a.cli("", "config", "get", "session-keep"); code != exitOK || strings.TrimSpace(out) != "30" {
		t.Fatalf("没在运行时 config get: %d %q", code, out)
	}

	a.start()
	if out, _, code := a.cli("", "status"); code != exitOK || !strings.Contains(out, "还没有配置") {
		t.Fatalf("status: %d %q", code, out)
	}
	if _, errs, code := a.cli(password+"\n", "login"); code != exitFailed || !strings.Contains(errs, "setup") {
		t.Fatalf("没配置时 login: %d %q", code, errs)
	}
	if _, errs, code := a.cli("", "setup", "-server", base); code != exitFailed || !strings.Contains(errs, "-email") {
		t.Fatalf("缺参数的 setup: %d %q", code, errs)
	}
	if out, errs, code := a.cli("", "setup", "-server", base, "-email", email); code != exitOK {
		t.Fatalf("setup: %d %q %q", code, out, errs)
	}

	// 需要保险库的命令在解锁前给出下一步该做什么。
	if _, errs, code := a.cli("", "node", "list"); code != exitFailed || !strings.Contains(errs, "webssh-agent login") {
		t.Fatalf("锁定时 node list: %d %q", code, errs)
	}
	if _, errs, code := a.cli("不对的密码\n", "login"); code != exitFailed || !strings.Contains(errs, "秒后再试") {
		t.Fatalf("错误的主密码: %d %q", code, errs)
	}
	// 失败一次后要等 1 秒。
	a.waitFor("登录退避结束", 5e9, func() bool {
		_, _, code := a.cli(password+"\n", "login")
		return code == exitOK
	})
	out, _, code := a.cli("", "status", "-json")
	var st map[string]any
	if code != exitOK || json.Unmarshal([]byte(out), &st) != nil || st["unlocked"] != true || st["running"] != true {
		t.Fatalf("解锁后 status: %d %q", code, out)
	}
	if out, errs, code := a.cli("", "node", "list"); code != exitOK || !strings.Contains(out, "还没有出口节点") {
		t.Fatalf("node list: %d %q %q", code, out, errs)
	}

	// 改配置：选项可以写在位置参数后面；命令行算本机，能改终端的开关；非法值被拒绝。
	if out, errs, code := a.cli("", "config", "set", "remote-shell", "on", "-json"); code != exitOK || !strings.Contains(out, `"remoteShell": true`) {
		t.Fatalf("config set: %d %q %q", code, out, errs)
	}
	if out, _, _ := a.cli("", "config", "get", "remote-shell"); strings.TrimSpace(out) != "on" {
		t.Fatalf("config get: %q", out)
	}
	if _, errs, code := a.cli("", "config", "set", "port", "80"); code != exitFailed || !strings.Contains(errs, "1024") {
		t.Fatalf("非法端口: %d %q", code, errs)
	}
	if _, errs, code := a.cli("", "config", "set", "nope", "1"); code != exitFailed || !strings.Contains(errs, "不认识的配置项") {
		t.Fatalf("不认识的配置项: %d %q", code, errs)
	}

	if out, _, code := a.cli("", "sessions"); code != exitOK || !strings.Contains(out, "没有会话") {
		t.Fatalf("sessions: %d %q", code, out)
	}
	if out, _, code := a.cli("", "logs", "-component", "auth", "-n", "100"); code != exitOK || !strings.Contains(out, "登录成功") || strings.Contains(out, password) {
		t.Fatalf("logs: %d %q", code, out)
	}
	if out, _, code := a.cli("", "tailnet", "status"); code != exitOK || !strings.Contains(out, "没有加入") {
		t.Fatalf("tailnet status: %d %q", code, out)
	}
	if out, _, code := a.cli("", "update", "status"); code != exitOK || !strings.Contains(out, "当前版本") {
		t.Fatalf("update status: %d %q", code, out)
	}

	if _, _, code := a.cli("", "lock"); code != exitOK {
		t.Fatalf("lock: %d", code)
	}
	if _, errs, code := a.cli("", "node", "list"); code != exitFailed || !strings.Contains(errs, "webssh-agent login") {
		t.Fatalf("锁定后 node list: %d %q", code, errs)
	}
	if out, _, code := a.cli("", "help"); code != exitOK || !strings.Contains(out, "tailnet") {
		t.Fatalf("help: %d %q", code, out)
	}
}

// fakeAgent 在数据目录的内部套接字上扮演 Agent 的管理接口，记下收到的请求。不依赖 Vaultwarden。
type fakeAgent struct {
	mu     sync.Mutex
	reqs   []string // "METHOD path body"
	locked bool
}

func (f *fakeAgent) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reqs...)
}

func startFakeAgent(t *testing.T) (*fakeAgent, string) {
	t.Helper()
	dir := t.TempDir()
	secret, err := ipc.LoadSecret(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeAgent{}
	ln, err := net.Listen("unix", ipc.SocketPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	reply := func(w http.ResponseWriter, code int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+ipc.AdminToken(secret) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var body bytes.Buffer
		_, _ = body.ReadFrom(r.Body)
		path := strings.TrimPrefix(r.URL.Path, ipc.PathAdmin)
		f.mu.Lock()
		f.reqs = append(f.reqs, r.Method+" "+path+" "+strings.TrimSpace(body.String()))
		locked := f.locked
		f.mu.Unlock()
		switch {
		case strings.HasPrefix(path, "/clients") && locked:
			reply(w, 423, `{"code":"VAULT_LOCKED","message":"保险库已锁定"}`)
		case r.Method == "POST" && path == "/clients":
			reply(w, 201, `{"client":{"id":"c-0123456789ab","name":"笔记本","scopes":["node","config"],"state":"pending","expires":"2030-01-02T03:04:05Z"},"token":"wsc1.FAKETOKEN","relay":"unsupported"}`)
		case r.Method == "GET" && path == "/clients":
			reply(w, 200, `{"clients":[{"id":"c-0123456789ab","name":"笔记本","scopes":["node","config"],"state":"active","created":"2030-01-01T00:00:00Z","expires":null,"lastSeen":"2030-01-02T00:00:00Z","host":"laptop","node":{"id":"n-aaaaaaaaaaaa","pending":true,"enrolled":false},"relay":"ok"},`+
				`{"id":"c-ba9876543210","name":"CI","scopes":["files"],"state":"pending","created":"2030-01-01T00:00:00Z","expires":null,"lastSeen":null,"host":"","node":null,"relay":"none"}]}`)
		case r.Method == "DELETE" && strings.HasPrefix(path, "/clients/"):
			reply(w, 200, `{"ok":true}`)
		case r.Method == "PUT" && path == "/settings":
			reply(w, 200, `{"clientListen":"0.0.0.0:7422"}`)
		default:
			reply(w, 404, `{"code":"NOT_FOUND","message":"接口不存在"}`)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return f, dir
}

func newTestCLI(t *testing.T, dir string, out *bytes.Buffer) *cli {
	t.Helper()
	c := &cli{out: out, errw: out, dataDir: dir}
	if err := c.init(); err != nil {
		t.Fatal(err)
	}
	return c
}

// client add / list / revoke 和 config set client-listen：对着假的管理接口，不依赖 Vaultwarden。
func TestCLIClientAddListRevoke(t *testing.T) {
	f, dir := startFakeAgent(t)
	var out bytes.Buffer

	// add：缺名称是用法错误；范围按逗号拆开，天数原样传。
	if err := cmdClient(newTestCLI(t, dir, &out), []string{"add"}); err == nil || !errors.As(err, new(usageError)) {
		t.Fatalf("缺 -name: %v", err)
	}
	c := newTestCLI(t, dir, &out)
	c.name, c.scopes, c.days = "笔记本", "node, config", 7
	if err := cmdClient(c, []string{"add"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"wsc1.FAKETOKEN", "只显示这一次", "c-0123456789ab", "Relay 版本过旧"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("add 输出缺 %q:\n%s", want, out.String())
		}
	}
	if got := f.calls()[len(f.calls())-1]; got != `POST /clients {"days":7,"name":"笔记本","scopes":["node","config"]}` {
		t.Fatalf("add 的请求: %s", got)
	}
	// 不写 -scopes 就不发 scopes 字段，由 Agent 用默认值。
	c = newTestCLI(t, dir, &out)
	c.name = "x"
	if err := cmdClient(c, []string{"add"}); err != nil {
		t.Fatal(err)
	}
	if got := f.calls()[len(f.calls())-1]; got != `POST /clients {"days":0,"name":"x"}` {
		t.Fatalf("默认范围的请求: %s", got)
	}

	// list：文本和 -json。
	out.Reset()
	if err := cmdClient(newTestCLI(t, dir, &out), []string{"list"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"c-0123456789ab", "笔记本", "node,config", "已加入", "等待解锁后登记", "c-ba9876543210", "CI", "待加入", "laptop"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("list 输出缺 %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	c = newTestCLI(t, dir, &out)
	c.asJSON = true
	if err := cmdClient(c, []string{"list"}); err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Clients []map[string]any `json:"clients"`
	}
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil || len(parsed.Clients) != 2 {
		t.Fatalf("list -json: %v %s", err, out.String())
	}

	// revoke：按 ID、名称或前缀；找不到报错且不发 DELETE。
	out.Reset()
	if err := cmdClient(newTestCLI(t, dir, &out), []string{"revoke", "CI"}); err != nil {
		t.Fatal(err)
	}
	if got := f.calls()[len(f.calls())-1]; got != "DELETE /clients/c-ba9876543210 " {
		t.Fatalf("revoke 的请求: %q", got)
	}
	before := len(f.calls())
	if err := cmdClient(newTestCLI(t, dir, &out), []string{"revoke", "不存在"}); err == nil {
		t.Fatal("找不到应报错")
	}
	for _, c := range f.calls()[before:] {
		if strings.HasPrefix(c, "DELETE") {
			t.Fatalf("找不到时不该发 DELETE: %s", c)
		}
	}
	if err := cmdClient(newTestCLI(t, dir, &out), []string{"revoke"}); err == nil || !errors.As(err, new(usageError)) {
		t.Fatalf("缺参数: %v", err)
	}

	// 锁定时提示先登录。
	f.mu.Lock()
	f.locked = true
	f.mu.Unlock()
	c = newTestCLI(t, dir, &out)
	c.name = "y"
	if err := cmdClient(c, []string{"add"}); err == nil || !strings.Contains(err.Error(), "webssh-agent login") {
		t.Fatalf("锁定: %v", err)
	}

	// config set client-listen。
	out.Reset()
	if err := cmdConfig(newTestCLI(t, dir, &out), []string{"set", "client-listen", "0.0.0.0:7422"}); err != nil {
		t.Fatal(err)
	}
	if got := f.calls()[len(f.calls())-1]; got != `PUT /settings {"clientListen":"0.0.0.0:7422"}` || !strings.Contains(out.String(), "client-listen = 0.0.0.0:7422") {
		t.Fatalf("config set: %q %q", got, out.String())
	}
	if findCommand("client") == nil {
		t.Fatal("client 命令没有注册")
	}
}
