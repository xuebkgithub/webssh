//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"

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
