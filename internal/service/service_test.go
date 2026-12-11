package service

import (
	"path/filepath"
	"strings"
	"testing"
)

// 下面三段是改动前 LaunchdPlist、SystemdUnit 对固定输入的原样输出，
// 用来证明按程序参数化之后 Agent 的注册内容逐字不变。
const (
	testExe     = "/opt/webssh bin/webssh-agent"
	testDataDir = "/var/lib/web&ssh<x>\"q'"
)

const agentLaunchdPlistWant = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>io.github.xuebkgithub.webssh-agent</string>
	<key>ProgramArguments</key>
	<array>
		<string>/opt/webssh bin/webssh-agent</string>
		<string>-data</string>
		<string>/var/lib/web&amp;ssh&lt;x&gt;&#34;q&#39;</string>
	</array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>AbandonProcessGroup</key><true/>
	<key>ProcessType</key><string>Background</string>
	<key>StandardOutPath</key><string>/var/lib/web&amp;ssh&lt;x&gt;&#34;q&#39;/agent.log</string>
	<key>StandardErrorPath</key><string>/var/lib/web&amp;ssh&lt;x&gt;&#34;q&#39;/agent.log</string>
</dict>
</plist>
`

const agentSystemdUnitWant = `[Unit]
Description=WebSSH Agent
After=network-online.target
Wants=network-online.target

[Service]
User=root
ExecStart="/opt/webssh bin/webssh-agent" -data "/var/lib/web&ssh<x>\"q'"
Restart=always
RestartSec=2
# 只结束主进程：会话进程留着，主进程重启后把终端会话接回来。
KillMode=process

[Install]
WantedBy=multi-user.target
`

// 改动前 Install 的 Windows 计划任务命令（fmt 格式 "%s" -data "%s" -log "%s"）。
var agentWindowsTaskCmdWant = `"` + testExe + `" -data "` + testDataDir + `" -log "` + filepath.Join(testDataDir, "agent.log") + `"`

func TestAgentSpecUnchanged(t *testing.T) {
	if got := LaunchdPlist(testExe, testDataDir); got != agentLaunchdPlistWant {
		t.Fatalf("LaunchdPlist 输出变了:\n%s", got)
	}
	if got := SystemdUnit(testExe, testDataDir); got != agentSystemdUnitWant {
		t.Fatalf("SystemdUnit 输出变了:\n%s", got)
	}
	if got := Agent.LaunchdPlist(testExe, testDataDir); got != agentLaunchdPlistWant {
		t.Fatalf("Agent.LaunchdPlist 与改动前不一致:\n%s", got)
	}
	if got := Agent.SystemdUnit(testExe, testDataDir); got != agentSystemdUnitWant {
		t.Fatalf("Agent.SystemdUnit 与改动前不一致:\n%s", got)
	}
	if got := Agent.taskCommand(testExe, testDataDir); got != agentWindowsTaskCmdWant {
		t.Fatalf("Agent 计划任务命令与改动前不一致: %s", got)
	}
	if Agent.Launchd != "io.github.xuebkgithub.webssh-agent" || Agent.Unit != "webssh-agent.service" ||
		Agent.Task != "WebSSH Agent" || Agent.Program != "webssh-agent" {
		t.Fatalf("Agent 标识与改动前不一致: %+v", Agent)
	}
	if got := strings.Join(Agent.Args(testDataDir), " "); got != "-data "+testDataDir {
		t.Fatalf("Agent 参数 = %q", got)
	}
}

func TestClientSpec(t *testing.T) {
	if Client.Launchd != "io.github.xuebkgithub.webssh-client" {
		t.Fatalf("Client.Launchd = %q", Client.Launchd)
	}
	if Client.Unit != "webssh-client.service" {
		t.Fatalf("Client.Unit = %q", Client.Unit)
	}
	if Client.Task != "WebSSH Client" {
		t.Fatalf("Client.Task = %q", Client.Task)
	}
	if Client.Program != "webssh-client" {
		t.Fatalf("Client.Program = %q", Client.Program)
	}
	dir := "/var/lib/webssh-client"
	if got := strings.Join(Client.Args(dir), " "); got != "run -data "+dir {
		t.Fatalf("Client 参数 = %q，want %q", got, "run -data "+dir)
	}

	unit := Client.SystemdUnit("/usr/local/bin/webssh-client", dir)
	for _, want := range []string{
		"Description=WebSSH Client\n",
		`ExecStart="/usr/local/bin/webssh-client" run -data "` + dir + `"` + "\n",
		"Restart=always\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("Client.SystemdUnit 缺少 %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "webssh-agent") {
		t.Errorf("Client.SystemdUnit 不应提到 agent:\n%s", unit)
	}

	plist := Client.LaunchdPlist("/usr/local/bin/webssh-client", dir)
	for _, want := range []string{
		"<string>io.github.xuebkgithub.webssh-client</string>",
		"<string>/usr/local/bin/webssh-client</string>\n\t\t<string>run</string>\n\t\t<string>-data</string>\n\t\t<string>" + dir + "</string>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("Client.LaunchdPlist 缺少 %q:\n%s", want, plist)
		}
	}
	if strings.Contains(plist, "webssh-agent") {
		t.Errorf("Client.LaunchdPlist 不应提到 agent:\n%s", plist)
	}

	if got := Client.taskCommand("C:\\webssh-client.exe", dir); got != `"C:\webssh-client.exe" run -data "`+dir+`"` {
		t.Errorf("Client 计划任务命令 = %s", got)
	}
}

func TestProgramPathPerSpec(t *testing.T) {
	a, err := Agent.ProgramPath()
	if err != nil {
		t.Fatal(err)
	}
	c, err := Client.ProgramPath()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a, filepath.Join("webssh", "bin")) || strings.Contains(a, "webssh-client") {
		t.Errorf("Agent.ProgramPath = %s", a)
	}
	if !strings.Contains(c, filepath.Join("webssh-client", "bin")) {
		t.Errorf("Client.ProgramPath = %s", c)
	}
}
