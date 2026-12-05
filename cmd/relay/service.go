package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// 不用 Docker 时把 Relay 装成 systemd 系统服务：
//
//	webssh-relay install [-data 目录] [-listen 地址] [-trusted-proxy]
//	webssh-relay uninstall
//
// 服务以专门的系统用户运行，不用 root：Relay 是对外的，用不着别的权限。

const (
	serviceName    = "webssh-relay"
	serviceUser    = "webssh-relay"
	serviceUnit    = "/etc/systemd/system/webssh-relay.service"
	serviceProgram = "/usr/local/bin/webssh-relay"
	serviceDataDir = "/var/lib/webssh-relay"
)

// defaultDataDir 是没有写 -data 时的数据目录：环境变量优先；镜像里是 /data；
// 装成系统服务的机器上没有 /data，用 install 建的那个。
func defaultDataDir() string {
	if v := os.Getenv("WEBSSH_RELAY_DATA"); v != "" {
		return v
	}
	if _, err := os.Stat("/data"); err != nil {
		if _, err := os.Stat(serviceDataDir); err == nil {
			return serviceDataDir
		}
	}
	return "/data"
}

// systemdUnit 生成服务的配置。
func systemdUnit(exe, dataDir string) string {
	return `[Unit]
Description=WebSSH Relay
After=network-online.target
Wants=network-online.target

[Service]
User=` + serviceUser + `
Group=` + serviceUser + `
ExecStart=` + strconv.Quote(exe) + ` -data ` + strconv.Quote(dataDir) + `
Restart=always
RestartSec=3
# 监听 1024 以下的端口时要用。
AmbientCapabilities=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths=` + strconv.Quote(dataDir) + `

[Install]
WantedBy=multi-user.target
`
}

// setKey 把 relay.toml 里的一项换成新值（val 是等号右边原样的写法），其余的行原样保留；
// 没有这一项时加在最后。先写临时文件再改名。
func setKey(path, key, val string) error {
	line := key + " = " + val
	var lines []string
	if b, err := os.ReadFile(path); err == nil {
		lines = strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	done := false
	for i, l := range lines {
		k, _, ok := strings.Cut(l, "=")
		if ok && !strings.HasPrefix(strings.TrimSpace(l), "#") && strings.EqualFold(strings.TrimSpace(k), key) {
			lines[i], done = line, true
		}
	}
	if !done {
		lines = append(lines, line)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func sh(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func servicePrecheck() error {
	if runtime.GOOS != "linux" {
		return errors.New("install 和 uninstall 只支持 Linux（systemd）。别的系统用 Docker，见 docs/部署与更新.md")
	}
	if os.Geteuid() != 0 {
		return errors.New("要用 root 运行：sudo " + strings.Join(os.Args, " "))
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("这台机器没有 systemd（找不到 systemctl）")
	}
	return nil
}

// placeProgram 把正在运行的这个程序放到固定位置。服务可能正在用旧的那份，所以写到
// 旁边再改名，不在原处改写。
func placeProgram() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(self); err == nil {
		self = real
	}
	if self == serviceProgram {
		return nil
	}
	in, err := os.Open(self)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := serviceProgram + ".new"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err == nil {
		err = out.Chmod(0o755)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, serviceProgram)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

func ensureUser() error {
	if exec.Command("id", "-u", serviceUser).Run() == nil {
		return nil
	}
	shell := "/usr/sbin/nologin"
	if _, err := os.Stat(shell); err != nil {
		shell = "/sbin/nologin"
	}
	return sh("useradd", "--system", "--user-group", "--no-create-home", "--home-dir", serviceDataDir, "--shell", shell, serviceUser)
}

func runService(name string, args []string) int {
	fs := flag.NewFlagSet("webssh-relay "+name, flag.ContinueOnError)
	fs.Usage = func() { printHelp(os.Stderr) }
	dataDir := fs.String("data", cmp(os.Getenv("WEBSSH_RELAY_DATA"), serviceDataDir), "数据目录")
	listen := fs.String("listen", "", "监听地址，写进 relay.toml")
	trusted := fs.Bool("trusted-proxy", false, "前面有 cloudflared 这类反向代理：来源地址取 CF-Connecting-IP")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		if err == nil {
			printHelp(os.Stderr)
		}
		return exitFailed
	}
	if err := servicePrecheck(); err != nil {
		fmt.Fprintln(os.Stderr, "失败:", err)
		return exitFailed
	}
	var err error
	if name == "install" {
		err = install(*dataDir, *listen, *trusted, fs)
	} else {
		err = uninstall()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "失败:", err)
		return exitFailed
	}
	return exitOK
}

func install(dataDir, listen string, trusted bool, fs *flag.FlagSet) error {
	dataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	if err := placeProgram(); err != nil {
		return fmt.Errorf("放置程序到 %s: %w", serviceProgram, err)
	}
	if err := ensureUser(); err != nil {
		return fmt.Errorf("建系统用户 %s: %w", serviceUser, err)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	// 配置在这里就生成，好把令牌直接给出来。这时不看环境变量里的令牌：服务起来时没有它。
	os.Unsetenv("WEBSSH_RELAY_TOKEN")
	toml := filepath.Join(dataDir, "relay.toml")
	if _, _, _, err := loadFrom(dataDir, true); err != nil {
		return err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["listen"] {
		if err := setKey(toml, "listen", strconv.Quote(listen)); err != nil {
			return err
		}
	}
	if set["trusted-proxy"] {
		if err := setKey(toml, "trusted_proxy", strconv.FormatBool(trusted)); err != nil {
			return err
		}
	}
	s, _, _, err := loadFrom(dataDir, false)
	if err != nil {
		return err
	}
	// 目录和里面的东西都交给服务用户；管理套接字是上一次运行留下的话一并交过去。
	if err := sh("chown", "-R", serviceUser+":"+serviceUser, dataDir); err != nil {
		return err
	}
	if err := os.Chmod(dataDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(serviceUnit, []byte(systemdUnit(serviceProgram, dataDir)), 0o644); err != nil {
		return err
	}
	if err := sh("systemctl", "daemon-reload"); err != nil {
		return err
	}
	if err := sh("systemctl", "enable", serviceName); err != nil {
		return err
	}
	if err := sh("systemctl", "restart", serviceName); err != nil {
		return fmt.Errorf("%w\n看日志：journalctl -u %s -n 50", err, serviceName)
	}
	fmt.Printf(`已装成系统服务并启动，开机自动运行。

  程序      %s
  数据目录  %s（配置在里面的 relay.toml，改动后 systemctl restart %s）
  监听      %s
  令牌      %s

把令牌和 Relay 的网址填到任意一台 Agent 的“设置 → 节点与中继”里。
`, serviceProgram, dataDir, serviceName, s.Listen, s.Token)
	if strings.HasPrefix(s.Listen, "127.0.0.1:") || strings.HasPrefix(s.Listen, "localhost:") {
		fmt.Println("现在只有本机能连。前面接 cloudflared 或反向代理；要让别的机器直接连，重新运行 install -listen 0.0.0.0:8080。")
	}
	fmt.Printf(`
  sudo webssh-relay status          在线节点和连接数
  sudo webssh-relay token rotate    更换令牌
  journalctl -u %s -f     看日志
`, serviceName)
	if dataDir != serviceDataDir {
		fmt.Printf("\n数据目录不是默认的，管理命令要带上 -data %s。\n", dataDir)
	}
	return nil
}

func uninstall() error {
	if _, err := os.Stat(serviceUnit); errors.Is(err, os.ErrNotExist) {
		return errors.New("没有装过（找不到 " + serviceUnit + "）")
	}
	// 没在运行、没启用时这两条会报错，不算失败。
	exec.Command("systemctl", "disable", "--now", serviceName).Run()
	if err := os.Remove(serviceUnit); err != nil {
		return err
	}
	if err := sh("systemctl", "daemon-reload"); err != nil {
		return err
	}
	// 正在运行的就是它也没关系：删掉的只是目录项。
	os.Remove(serviceProgram)
	fmt.Printf("已停止并移除服务和 %s。\n数据目录（里面有令牌）和系统用户 %s 留着没动；不要了自己删：\n  sudo rm -rf %s && sudo userdel %s\n",
		serviceProgram, serviceUser, serviceDataDir, serviceUser)
	return nil
}
