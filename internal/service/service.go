// Package service 负责把 Agent 注册成开机（登录）自启，以及移除。
// macOS 用 launchd 用户代理，Linux 用 systemd 用户服务，Windows 用当前用户的计划任务。
// 全部以普通用户权限完成，不需要管理员。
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

func systemdUnitPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "systemd", "user", systemdUnit), nil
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

// SystemdUnit 生成 systemd 用户服务的配置。
func SystemdUnit(exe, dataDir string) string {
	return `[Unit]
Description=WebSSH Agent
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=` + strconv.Quote(exe) + ` -data ` + strconv.Quote(dataDir) + `
Restart=always
RestartSec=2
# 只结束主进程：会话进程留着，主进程重启后把终端会话接回来。
KillMode=process

[Install]
WantedBy=default.target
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
		exec.Command("systemctl", "--user", "stop", systemdUnit).Run()
	case "windows":
		exec.Command("schtasks", "/End", "/TN", windowsTask).Run()
	}
}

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
		path, err := systemdUnitPath()
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(path, []byte(SystemdUnit(exe, dataDir)), 0o644); err != nil {
			return "", err
		}
		if err := run("systemctl", "--user", "daemon-reload"); err != nil {
			return "", err
		}
		if err := run("systemctl", "--user", "enable", "--now", systemdUnit); err != nil {
			return "", err
		}
		return "已注册 systemd 用户服务 " + path + "。无人登录也要运行的机器请再执行: loginctl enable-linger $USER", nil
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
		path, err := systemdUnitPath()
		if err != nil {
			return "", err
		}
		exec.Command("systemctl", "--user", "disable", "--now", systemdUnit).Run()
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		exec.Command("systemctl", "--user", "daemon-reload").Run()
		return "已移除 systemd 用户服务", nil
	case "windows":
		exec.Command("schtasks", "/End", "/TN", windowsTask).Run()
		if err := run("schtasks", "/Delete", "/F", "/TN", windowsTask); err != nil {
			return "", err
		}
		return "已移除计划任务", nil
	}
	return "", errors.New("这个系统不支持自动注册自启")
}
