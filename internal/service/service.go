// Package service 负责把 Agent 注册成开机（登录）自启，以及移除。
// macOS 用 launchd 用户代理，Linux 用 systemd 系统服务，Windows 用当前用户的计划任务。
// macOS 和 Windows 以普通用户权限完成；Linux 要 root。
//
// Linux 不用 systemd 用户服务的原因：用户服务跟着登录会话走，最后一个会话结束
// （比如 SSH 断开）后整个用户管理器连同 Agent 一起被停掉，再次登录才拉起来。
// 服务器上表现为"一段时间不访问就自己关了，登录上去又好了"。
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

const (
	launchdLabel = "io.github.xuebkgithub.webssh-agent"
	systemdUnit  = "webssh-agent.service"
	windowsTask  = "WebSSH Agent"
)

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

func launchdPlistPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist"), nil
}

// systemdUnitPath 是系统服务定义的位置。
const systemdUnitPath = "/etc/systemd/system/" + systemdUnit

// removeLegacyUserUnit 清掉 0.6.2 及更早版本注册的 systemd 用户服务。留着的话，
// 登录时它会再起一个 Agent，和系统服务抢同一个端口。没有旧注册则什么也不做。
func removeLegacyUserUnit() {
	dir, err := os.UserConfigDir()
	if err != nil {
		return
	}
	base := filepath.Join(dir, "systemd", "user")
	unit := filepath.Join(base, systemdUnit)
	link := filepath.Join(base, "default.target.wants", systemdUnit)
	_, errUnit := os.Lstat(unit)
	_, errLink := os.Lstat(link)
	if errUnit != nil && errLink != nil {
		return
	}
	// 用户管理器连不上（比如经 sudo 运行）时这两条会失败，文件照样删掉。
	exec.Command("systemctl", "--user", "disable", "--now", systemdUnit).Run()
	os.Remove(unit)
	os.Remove(link)
	exec.Command("systemctl", "--user", "daemon-reload").Run()
}

// Precheck 在动任何文件之前确认有权限注册或移除自启。
func Precheck() error {
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		return errors.New("Linux 上 Agent 注册为 systemd 系统服务，需要 root 权限：请用 root 运行，或在命令前加 sudo")
	}
	return nil
}

// LaunchdPlist 生成 launchd 用户代理的配置。
func LaunchdPlist(exe, dataDir string) string {
	log := xmlEscape(filepath.Join(dataDir, "agent.log"))
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>` + launchdLabel + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + xmlEscape(exe) + `</string>
		<string>-data</string>
		<string>` + xmlEscape(dataDir) + `</string>
	</array>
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

// SystemdUnit 生成 systemd 系统服务的配置。以 root 运行；写明 User= 是为了让
// systemd 设置 HOME 等登录环境变量，本机终端和默认目录都要用。
func SystemdUnit(exe, dataDir string) string {
	return `[Unit]
Description=WebSSH Agent
After=network-online.target
Wants=network-online.target

[Service]
User=root
ExecStart=` + strconv.Quote(exe) + ` -data ` + strconv.Quote(dataDir) + `
Restart=always
RestartSec=2
# 只结束主进程：会话进程留着，主进程重启后把终端会话接回来。
KillMode=process

[Install]
WantedBy=multi-user.target
`
}

// ProgramPath 返回 install 放置程序的固定位置。不直接用下载位置的原因：
// macOS 上由 launchd 启动的程序读不了"文稿""下载""桌面"等受保护的目录，
// 程序放在那里会注册成功却起不来。
func ProgramPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	name := "webssh-agent"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, "webssh", "bin", name), nil
}

// Stop 停止已注册的服务（没注册过则什么也不做），以便替换程序文件。
func Stop() {
	switch runtime.GOOS {
	case "darwin":
		exec.Command("launchctl", "bootout", "gui/"+strconv.Itoa(os.Getuid())+"/"+launchdLabel).Run()
	case "linux":
		exec.Command("systemctl", "stop", systemdUnit).Run()
		// 旧版本注册的用户服务。
		exec.Command("systemctl", "--user", "stop", systemdUnit).Run()
	case "windows":
		exec.Command("schtasks", "/End", "/TN", windowsTask).Run()
	}
}

// Start 启动已经注册的服务。没有注册过时返回错误。
func Start() error {
	switch runtime.GOOS {
	case "darwin":
		path, err := launchdPlistPath()
		if err != nil {
			return err
		}
		if _, err := os.Stat(path); err != nil {
			return errNotInstalled
		}
		domain := "gui/" + strconv.Itoa(os.Getuid())
		// 没有加载时先加载；已经加载时这一步会失败，接着用 kickstart 拉起来。
		exec.Command("launchctl", "bootstrap", domain, path).Run()
		return run("launchctl", "kickstart", domain+"/"+launchdLabel)
	case "linux":
		if err := Precheck(); err != nil {
			return err
		}
		if _, err := os.Stat(systemdUnitPath); err != nil {
			return errNotInstalled
		}
		return run("systemctl", "start", systemdUnit)
	case "windows":
		if exec.Command("schtasks", "/Query", "/TN", windowsTask).Run() != nil {
			return errNotInstalled
		}
		return run("schtasks", "/Run", "/TN", windowsTask)
	}
	return errors.New("这个系统不支持自动注册自启")
}

var errNotInstalled = errors.New("Agent 还没有注册为服务，请先执行 webssh-agent install")

// Install 把 exe 注册为自启并立即启动。返回一句说明。
func Install(exe, dataDir string) (string, error) {
	switch runtime.GOOS {
	case "darwin":
		path, err := launchdPlistPath()
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", err
		}
		domain := "gui/" + strconv.Itoa(os.Getuid())
		// 已注册过就先卸掉，忽略"没有这个服务"的错误。
		exec.Command("launchctl", "bootout", domain+"/"+launchdLabel).Run()
		if err := os.WriteFile(path, []byte(LaunchdPlist(exe, dataDir)), 0o644); err != nil {
			return "", err
		}
		if err := run("launchctl", "bootstrap", domain, path); err != nil {
			return "", err
		}
		return "已注册 launchd 用户代理 " + path + "，登录后自动启动。日志在 " + filepath.Join(dataDir, "agent.log"), nil
	case "linux":
		if err := Precheck(); err != nil {
			return "", err
		}
		removeLegacyUserUnit()
		if err := os.WriteFile(systemdUnitPath, []byte(SystemdUnit(exe, dataDir)), 0o644); err != nil {
			return "", err
		}
		if err := run("systemctl", "daemon-reload"); err != nil {
			return "", err
		}
		if err := run("systemctl", "enable", "--now", systemdUnit); err != nil {
			return "", err
		}
		return "已注册 systemd 系统服务 " + systemdUnitPath + "，开机自动启动，不依赖有人登录。日志在 " + filepath.Join(dataDir, "agent.log"), nil
	case "windows":
		cmd := fmt.Sprintf(`"%s" -data "%s" -log "%s"`, exe, dataDir, filepath.Join(dataDir, "agent.log"))
		if err := run("schtasks", "/Create", "/F", "/TN", windowsTask, "/SC", "ONLOGON", "/RL", "LIMITED", "/TR", cmd); err != nil {
			return "", err
		}
		if err := run("schtasks", "/Run", "/TN", windowsTask); err != nil {
			return "", err
		}
		return "已注册计划任务 \"" + windowsTask + "\"，登录时自动启动。日志在 " + filepath.Join(dataDir, "agent.log"), nil
	}
	return "", errors.New("这个系统不支持自动注册自启")
}

// Uninstall 停止并移除自启注册。数据目录不动。
func Uninstall() (string, error) {
	switch runtime.GOOS {
	case "darwin":
		path, err := launchdPlistPath()
		if err != nil {
			return "", err
		}
		exec.Command("launchctl", "bootout", "gui/"+strconv.Itoa(os.Getuid())+"/"+launchdLabel).Run()
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		return "已移除 launchd 用户代理", nil
	case "linux":
		if err := Precheck(); err != nil {
			return "", err
		}
		removeLegacyUserUnit()
		exec.Command("systemctl", "disable", "--now", systemdUnit).Run()
		if err := os.Remove(systemdUnitPath); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		exec.Command("systemctl", "daemon-reload").Run()
		return "已移除 systemd 系统服务", nil
	case "windows":
		exec.Command("schtasks", "/End", "/TN", windowsTask).Run()
		if err := run("schtasks", "/Delete", "/F", "/TN", windowsTask); err != nil {
			return "", err
		}
		return "已移除计划任务", nil
	}
	return "", errors.New("这个系统不支持自动注册自启")
}
