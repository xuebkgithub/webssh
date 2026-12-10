package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/update"
)

// webssh-relay update：把装成系统服务的 Relay 更新到最新版本。
//
//	webssh-relay update [-check] [-mirrors 前缀,...] [-proxy 代理] [-url 更新源]
//
// 和 Agent 的更新用同一份签名清单、同一套下载（internal/update）：验签、版本必须更高、
// 核对 SHA-256、加速前缀和代理。不同的是 Relay 不自己换自己——服务以专门的用户运行，
// 改不了 /usr/local/bin——所以这是一条要 root 执行的命令，不在服务进程里做，也不会自动做。
//
// 换程序和重启交给新程序的 install：升级本来就是“下载新程序再运行一次 install”，
// 这样只有一条路。起不来就用换下来的那份再 install 一次，回到原来的版本。

func relayAssetName() string { return "webssh-relay-" + runtime.GOOS + "-" + runtime.GOARCH }

func runUpdate(args []string) int {
	fs := flag.NewFlagSet("webssh-relay update", flag.ContinueOnError)
	fs.Usage = func() { printHelp(os.Stderr) }
	checkOnly := fs.Bool("check", false, "只看有没有新版本，不安装")
	mirrors := fs.String("mirrors", "", "这一次用的加速前缀，多个用逗号分隔；不写用 relay.toml 里的 update_mirrors")
	proxy := fs.String("proxy", "", "这一次用的代理；不写用 relay.toml 里的 update_proxy")
	source := fs.String("url", os.Getenv("WEBSSH_RELAY_UPDATE_URL"), "更新源，不写是 GitHub Releases")
	dataDir := fs.String("data", "", "数据目录，不写用安装时的那个")
	if code := parseServiceArgs(fs, args); code != exitOK {
		return code
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := runUpdateWith(ctx, updateOpts{checkOnly: *checkOnly, mirrors: *mirrors, mirrorsSet: set["mirrors"],
		proxy: *proxy, proxySet: set["proxy"], source: *source, dataDir: cmp(*dataDir, defaultDataDir())})
	if err != nil {
		fmt.Fprintln(os.Stderr, "失败:", err)
		return exitFailed
	}
	return exitOK
}

type updateOpts struct {
	checkOnly  bool
	mirrors    string
	mirrorsSet bool
	proxy      string
	proxySet   bool
	source     string
	dataDir    string
}

func runUpdateWith(ctx context.Context, o updateOpts) error {
	if !update.IsRelease(version) {
		return fmt.Errorf("当前是开发构建（%s），不参与更新", version)
	}
	if !o.checkOnly {
		if err := servicePrecheck(); err != nil {
			return err
		}
		if _, err := os.Stat(serviceUnit); err != nil {
			return errors.New("这个 Relay 没有装成系统服务（找不到 " + serviceUnit + "），update 管不了它。\n用 Docker 的执行：docker compose pull webssh && docker compose up -d webssh")
		}
	}

	// 下载方式：这一次写了的 > relay.toml 里的。
	s, _, _, cfgErr := loadFrom(o.dataDir, false)
	if cfgErr != nil {
		if !o.checkOnly {
			return fmt.Errorf("现有的配置读不了，先改好再更新: %w", cfgErr)
		}
		s = defaults()
		if !o.mirrorsSet && !o.proxySet {
			fmt.Fprintf(os.Stderr, "没有读到 %s 里的 relay.toml（要 root 才读得了），没有用上里面的加速前缀和代理\n", o.dataDir)
		}
	}
	net := update.Net{Mirrors: s.UpdateMirrors, Proxy: s.UpdateProxy}
	if o.mirrorsSet {
		net.Mirrors = nil
		for _, m := range strings.Split(o.mirrors, ",") {
			if m = strings.TrimSpace(m); m == "" {
				continue
			}
			norm, err := update.NormalizeMirror(m)
			if err != nil {
				return fmt.Errorf("-mirrors: %w", err)
			}
			net.Mirrors = append(net.Mirrors, norm)
		}
	}
	if o.proxySet {
		p, err := update.NormalizeProxy(o.proxy)
		if err != nil {
			return fmt.Errorf("-proxy: %w", err)
		}
		net.Proxy = p
	}

	// 下载的文件和更新器自己的状态放在临时目录里，用完就删。目录建在程序旁边：只有 root 能写
	// （数据目录是服务用户的，不能从那里运行程序），也不会像 /tmp 那样可能不让执行。只看不装时
	// 不一定是 root，建不了就退到系统的临时目录。
	work, err := os.MkdirTemp(filepath.Dir(serviceProgram), ".webssh-relay-update-")
	if err != nil && o.checkOnly {
		work, err = os.MkdirTemp("", "webssh-relay-update-")
	}
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	u, err := update.New(version, o.source, work)
	if err != nil {
		return err
	}
	u.Asset, u.Product = relayAssetName(), "webssh-relay"
	u.Net = func() update.Net { return net }
	u.Log = func(level, msg string) {
		if level == update.LevelWarn || level == update.LevelError {
			msg = "！" + msg
		}
		fmt.Println("  " + msg)
	}

	info, err := u.Check(ctx)
	if err != nil {
		return err
	}
	if !info.Available {
		fmt.Printf("已经是最新版本（%s）\n", version)
		return nil
	}
	if o.checkOnly {
		fmt.Printf("有新版本 %s（当前 %s）。安装：sudo webssh-relay update\n", info.Latest, version)
		return nil
	}
	if err := u.Download(ctx); err != nil {
		return err
	}
	staged := u.Staged()
	if staged == "" {
		return errors.New("没有下载到新程序")
	}

	// 安装前自检：新程序要报得出清单里的版本号，并且读得通这台机器现有的配置。
	fmt.Println("  安装前自检：新程序的版本号，和它能不能读现有的配置")
	out, err := exec.CommandContext(ctx, staged, "-version").Output()
	if got := strings.TrimSpace(string(out)); err != nil || got != info.Latest {
		return fmt.Errorf("自检没过，没有安装：新程序报的版本是 %q，清单里是 %q（%v）", got, info.Latest, err)
	}
	if out, err := exec.CommandContext(ctx, staged, "config", "check", "-data", o.dataDir).CombinedOutput(); err != nil {
		return fmt.Errorf("自检没过，没有安装：新版本读不了现有的配置\n%s", strings.TrimSpace(string(out)))
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// 从这里开始改动程序文件，不再响应取消。
	previous := serviceProgram + ".previous"
	if err := copyProgram(serviceProgram, previous); err != nil {
		return fmt.Errorf("备份当前程序到 %s: %w", previous, err)
	}
	cli := &relayCLI{dataDir: o.dataDir}
	var st relay.Stats
	if cli.call("GET", "/status", &st) == nil && st.Connections > 0 {
		fmt.Printf("  现在有 %d 条隧道连接、%d 个在线节点，重启时会断开，Agent 会自己重连\n", st.Connections, len(st.Nodes))
	}
	fmt.Printf("  安装 %s 并重启服务\n\n", info.Latest)
	installErr := runProgram(staged, "install", "-data", o.dataDir)
	if installErr == nil {
		// install 自己等过服务起来了；这里再确认一次在运行的就是清单里的那个版本。
		installErr = waitHealthy(o.dataDir, info.Latest, startTimeout)
	}
	if installErr != nil {
		fmt.Fprintf(os.Stderr, "\n新版本 %s 没能正常运行（%v），换回 %s\n\n", info.Latest, installErr, version)
		if err := runProgram(previous, "install", "-data", o.dataDir); err != nil {
			return fmt.Errorf("新版本 %s 没能正常运行，换回 %s 也失败了: %v\n原来的程序在 %s，手动执行：sudo %s install", info.Latest, version, err, previous, previous)
		}
		return fmt.Errorf("新版本 %s 没能正常运行，已换回 %s。看日志：journalctl -u %s -n 50", info.Latest, version, serviceName)
	}
	fmt.Printf("\n已从 %s 更新到 %s，服务运行正常。原来的程序留在 %s。\n", version, info.Latest, previous)
	return nil
}

// runProgram 运行一个程序，输出直接给终端。
func runProgram(exe string, args ...string) error {
	cmd := exec.Command(exe, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// waitHealthy 等服务起来：健康检查要通，并且在运行的确实是 want 这个版本。
func waitHealthy(dataDir, want string, timeout time.Duration) error {
	cli := &relayCLI{dataDir: dataDir}
	deadline := time.Now().Add(timeout)
	var last error
	for {
		s, _, _, err := loadFrom(dataDir, false)
		if err == nil {
			err = healthcheck(s.Listen, s.TLSCert != "")
		}
		if err == nil {
			var st relay.Stats
			// 管理接口在个别文件系统上建不出来，那时只凭健康检查。
			if cli.call("GET", "/status", &st) != nil || st.Version == want {
				return nil
			}
			err = fmt.Errorf("在运行的是 %s，不是 %s", st.Version, want)
		}
		last = err
		if time.Now().After(deadline) {
			return fmt.Errorf("%s 内没有响应: %w", timeout, last)
		}
		time.Sleep(500 * time.Millisecond)
	}
}
