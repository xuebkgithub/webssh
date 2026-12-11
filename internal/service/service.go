// Package service 负责把程序注册成开机（登录）自启，以及移除。
// macOS 用 launchd 用户代理，Linux 用 systemd 系统服务，Windows 用当前用户的计划任务。
// macOS 和 Windows 以普通用户权限完成；Linux 要 root。
//
// Linux 不用 systemd 用户服务的原因：用户服务跟着登录会话走，最后一个会话结束
// （比如 SSH 断开）后整个用户管理器连同 Agent 一起被停掉，再次登录才拉起来。
// 服务器上表现为"一段时间不访问就自己关了，登录上去又好了"。
//
// Agent 和客户端（Client）用同一套注册逻辑，区别只在 Spec 里的标识和参数。
package service

import (
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Spec 描述一个要注册成自启的程序。
type Spec struct {
	Launchd string                        // launchd 标签
	Unit    string                        // systemd 单元名
	Task    string                        // Windows 计划任务名
	Program string                        // 可执行文件名（不含 .exe）
	Args    func(dataDir string) []string // 启动参数

	name    string // 显示名，用于提示信息
	dirName string // ProgramPath 下的目录名，即 <UserConfigDir>/<dirName>/bin
	logFile string // 日志文件名，放在数据目录下
	winLog  bool   // Windows 计划任务命令是否附加 -log
}

// Agent 是 webssh-agent 的自启注册。
var Agent = Spec{
	Launchd: "io.github.xuebkgithub.webssh-agent",
	Unit:    "webssh-agent.service",
	Task:    "WebSSH Agent",
	Program: "webssh-agent",
	Args: func(d string) []string {
		return []string{"-data", d}
	},
	name:    "Agent",
	dirName: "webssh",
	logFile: "agent.log",
	winLog:  true,
}

// Client 是 webssh-client 的自启注册。
var Client = Spec{
	Launchd: "io.github.xuebkgithub.webssh-client",
	Unit:    "webssh-client.service",
	Task:    "WebSSH Client",
	Program: "webssh-client",
	Args: func(d string) []string {
		return []string{"run", "-data", d}
	},
	name:    "Client",
	dirName: "webssh-client",
	logFile: "client.log",
}

func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func xmlEscape(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (s Spec) launchdPlistPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", s.Launchd+".plist"), nil
}

// systemdUnitPath 是系统服务定义的位置。
func (s Spec) systemdUnitPath() string {
	return "/etc/systemd/system/" + s.Unit
}

func (s Spec) errNotInstalled() error {
	return errors.New(s.name + " 还没有注册为服务，请先执行 " + s.Program + " install")
}

// removeLegacyUserUnit 清掉 0.6.2 及更早版本注册的 systemd 用户服务（只有 Agent 有这个历史）。
// 留着的话，登录时它会再起一个 Agent，和系统服务抢同一个端口。没有旧注册则什么也不做。
func (s Spec) removeLegacyUserUnit() {
	dir, err := os.UserConfigDir()
	if err != nil {
		return
	}
	base := filepath.Join(dir, "systemd", "user")
	unit := filepath.Join(base, s.Unit)
	link := filepath.Join(base, "default.target.wants", s.Unit)
	_, errUnit := os.Lstat(unit)
	_, errLink := os.Lstat(link)
	if errUnit != nil && errLink != nil {
		return
	}
	// 用户管理器连不上（比如经 sudo 运行）时这两条会失败，文件照样删掉。
	_ = exec.Command("systemctl", "--user", "disable", "--now", s.Unit).Run()
	os.Remove(unit)
	os.Remove(link)
	_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
}

// Precheck 在动任何文件之前确认有权限注册或移除自启。
func Precheck() error {
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		return errors.New("Linux 上 Agent 注册为 systemd 系统服务，需要 root 权限：请用 root 运行，或在命令前加 sudo")
	}
	return nil
}

// command 拼出"程序 参数..."的命令行：程序路径用 quote 包住，数据目录也包住，其余参数原样。
func (s Spec) command(exe, dataDir string, quote func(string) string) string {
	parts := []string{quote(exe)}
	for _, a := range s.Args(dataDir) {
		if a == dataDir {
			parts = append(parts, quote(a))
		} else {
			parts = append(parts, a)
		}
	}
	return strings.Join(parts, " ")
}

// taskCommand 生成 Windows 计划任务的执行命令。
func (s Spec) taskCommand(exe, dataDir string) string {
	cmd := s.command(exe, dataDir, func(v string) string { return `"` + v + `"` })
	if s.winLog {
		cmd += ` -log "` + filepath.Join(dataDir, s.logFile) + `"`
	}
	return cmd
}

// LaunchdPlist 生成 Agent 的 launchd 用户代理配置。
func LaunchdPlist(exe, dataDir string) string { return Agent.LaunchdPlist(exe, dataDir) }

// LaunchdPlist 生成 launchd 用户代理的配置。
func (s Spec) LaunchdPlist(exe, dataDir string) string {
	log := xmlEscape(filepath.Join(dataDir, s.logFile))
	var args strings.Builder
	args.WriteString("\t\t<string>" + xmlEscape(exe) + "</string>\n")
	for _, a := range s.Args(dataDir) {
		args.WriteString("\t\t<string>" + xmlEscape(a) + "</string>\n")
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>` + s.Launchd + `</string>
	<key>ProgramArguments</key>
	<array>
` + args.String() + `	</array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>AbandonProcessGroup</key><true/>
	<key>ProcessType</key><string>Background</string>
	<key>StandardOutPath</key><string>` + log + `</string>
	<key>StandardErrorPath</key><string>` + log + `</string>
</dict>
</plist>
`
}

// SystemdUnit 生成 Agent 的 systemd 系统服务配置。
func SystemdUnit(exe, dataDir string) string { return Agent.SystemdUnit(exe, dataDir) }

// SystemdUnit 生成 systemd 系统服务的配置。以 root 运行；写明 User= 是为了让
// systemd 设置 HOME 等登录环境变量，本机终端和默认目录都要用。
func (s Spec) SystemdUnit(exe, dataDir string) string {
	return `[Unit]
Description=` + s.Task + `
After=network-online.target
Wants=network-online.target

[Service]
User=root
ExecStart=` + s.command(exe, dataDir, strconv.Quote) + `
Restart=always
RestartSec=2
# 只结束主进程：会话进程留着，主进程重启后把终端会话接回来。
KillMode=process

[Install]
WantedBy=multi-user.target
`
}

// ProgramPath 返回 Agent 的 install 放置程序的固定位置。
func ProgramPath() (string, error) { return Agent.ProgramPath() }

// ProgramPath 返回 install 放置程序的固定位置。不直接用下载位置的原因：
// macOS 上由 launchd 启动的程序读不了"文稿""下载""桌面"等受保护的目录，
// 程序放在那里会注册成功却起不来。
func (s Spec) ProgramPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	name := s.Program
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, s.dirName, "bin", name), nil
}

// Stop 停止 Agent 的已注册服务（没注册过则什么也不做），以便替换程序文件。
func Stop() { Agent.Stop() }

// Stop 停止已注册的服务（没注册过则什么也不做），以便替换程序文件。
func (s Spec) Stop() {
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("launchctl", "bootout", "gui/"+strconv.Itoa(os.Getuid())+"/"+s.Launchd).Run()
	case "linux":
		_ = exec.Command("systemctl", "stop", s.Unit).Run()
		// 旧版本注册的用户服务。
		_ = exec.Command("systemctl", "--user", "stop", s.Unit).Run()
	case "windows":
		_ = exec.Command("schtasks", "/End", "/TN", s.Task).Run()
	}
}

// Start 启动 Agent 已经注册的服务。没有注册过时返回错误。
func Start() error { return Agent.Start() }

// Start 启动已经注册的服务。没有注册过时返回错误。
func (s Spec) Start() error {
	switch runtime.GOOS {
	case "darwin":
		path, err := s.launchdPlistPath()
		if err != nil {
			return err
		}
		if _, err := os.Stat(path); err != nil {
			return s.errNotInstalled()
		}
		domain := "gui/" + strconv.Itoa(os.Getuid())
		// 没有加载时先加载；已经加载时这一步会失败，接着用 kickstart 拉起来。
		_ = exec.Command("launchctl", "bootstrap", domain, path).Run()
		return run("launchctl", "kickstart", domain+"/"+s.Launchd)
	case "linux":
		if err := Precheck(); err != nil {
			return err
		}
		if _, err := os.Stat(s.systemdUnitPath()); err != nil {
			return s.errNotInstalled()
		}
		return run("systemctl", "start", s.Unit)
	case "windows":
		if exec.Command("schtasks", "/Query", "/TN", s.Task).Run() != nil {
			return s.errNotInstalled()
		}
		return run("schtasks", "/Run", "/TN", s.Task)
	}
	return errors.New("这个系统不支持自动注册自启")
}

// Install 把 exe 注册为 Agent 的自启并立即启动。返回一句说明。
func Install(exe, dataDir string) (string, error) { return Agent.Install(exe, dataDir) }

// Install 把 exe 注册为自启并立即启动。返回一句说明。
func (s Spec) Install(exe, dataDir string) (string, error) {
	switch runtime.GOOS {
	case "darwin":
		path, err := s.launchdPlistPath()
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", err
		}
		domain := "gui/" + strconv.Itoa(os.Getuid())
		// 已注册过就先卸掉，忽略"没有这个服务"的错误。
		_ = exec.Command("launchctl", "bootout", domain+"/"+s.Launchd).Run()
		if err := os.WriteFile(path, []byte(s.LaunchdPlist(exe, dataDir)), 0o644); err != nil {
			return "", err
		}
		if err := run("launchctl", "bootstrap", domain, path); err != nil {
			return "", err
		}
		return "已注册 launchd 用户代理 " + path + "，登录后自动启动。日志在 " + filepath.Join(dataDir, s.logFile), nil
	case "linux":
		if err := Precheck(); err != nil {
			return "", err
		}
		s.removeLegacyUserUnit()
		if err := os.WriteFile(s.systemdUnitPath(), []byte(s.SystemdUnit(exe, dataDir)), 0o644); err != nil {
			return "", err
		}
		if err := run("systemctl", "daemon-reload"); err != nil {
			return "", err
		}
		if err := run("systemctl", "enable", "--now", s.Unit); err != nil {
			return "", err
		}
		return "已注册 systemd 系统服务 " + s.systemdUnitPath() + "，开机自动启动，不依赖有人登录。日志在 " + filepath.Join(dataDir, s.logFile), nil
	case "windows":
		cmd := s.taskCommand(exe, dataDir)
		if err := run("schtasks", "/Create", "/F", "/TN", s.Task, "/SC", "ONLOGON", "/RL", "LIMITED", "/TR", cmd); err != nil {
			return "", err
		}
		if err := run("schtasks", "/Run", "/TN", s.Task); err != nil {
			return "", err
		}
		return "已注册计划任务 \"" + s.Task + "\"，登录时自动启动。日志在 " + filepath.Join(dataDir, s.logFile), nil
	}
	return "", errors.New("这个系统不支持自动注册自启")
}

// Uninstall 停止并移除 Agent 的自启注册。数据目录不动。
func Uninstall() (string, error) { return Agent.Uninstall() }

// Uninstall 停止并移除自启注册。数据目录不动。
func (s Spec) Uninstall() (string, error) {
	switch runtime.GOOS {
	case "darwin":
		path, err := s.launchdPlistPath()
		if err != nil {
			return "", err
		}
		_ = exec.Command("launchctl", "bootout", "gui/"+strconv.Itoa(os.Getuid())+"/"+s.Launchd).Run()
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		return "已移除 launchd 用户代理", nil
	case "linux":
		if err := Precheck(); err != nil {
			return "", err
		}
		s.removeLegacyUserUnit()
		_ = exec.Command("systemctl", "disable", "--now", s.Unit).Run()
		if err := os.Remove(s.systemdUnitPath()); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		_ = exec.Command("systemctl", "daemon-reload").Run()
		return "已移除 systemd 系统服务", nil
	case "windows":
		_ = exec.Command("schtasks", "/End", "/TN", s.Task).Run()
		if err := run("schtasks", "/Delete", "/F", "/TN", s.Task); err != nil {
			return "", err
		}
		return "已移除计划任务", nil
	}
	return "", errors.New("这个系统不支持自动注册自启")
}
