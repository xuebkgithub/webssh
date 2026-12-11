package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/xuebkgithub/webssh/internal/clientcfg"
	"github.com/xuebkgithub/webssh/internal/update"
)

// webssh-client update status|check|apply
//
// 和 Relay 的 update 用同一份签名清单、同一套下载（internal/update）：验签、版本必须更高、
// 核对 SHA-256、加速前缀和代理。代理只来自客户端配置，不读环境变量（update.Net.NoEnvProxy）。
//
// apply 不自己换程序：下载校验后把当前程序备份成 .previous，再运行新程序的 install -data，
// 由它换程序并重启服务。起不来就用 .previous 再 install 一次，回到原来的版本，并以非零退出。

func init() {
	register("update", command{"更新客户端：update status|check|apply", runUpdate})
}

// tuneUpdater 只在测试里替换（换验签公钥）。
var tuneUpdater func(*update.Updater)

func clientAssetName() string {
	n := "webssh-client-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		n += ".exe"
	}
	return n
}

func runUpdate(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "-help" || args[0] == "--help" {
		_, _ = fmt.Fprintln(stderr, "用法: webssh-client update status|check|apply [-data 目录] [-url 更新源]")
		return 2
	}
	sub := args[0]
	if sub != "status" && sub != "check" && sub != "apply" {
		_, _ = fmt.Fprintf(stderr, "未知的 update 子命令 %q，可用: status、check、apply\n", sub)
		return 2
	}
	fs := flag.NewFlagSet("webssh-client update "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := dataFlag(fs)
	source := fs.String("url", os.Getenv("WEBSSH_CLIENT_UPDATE_URL"), "这一次用的更新源；不写用配置里的 update.url，再不写是 GitHub Releases")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	dir, err := resolveDataDir(*dataDir)
	var cfg *clientcfg.Config
	if err == nil {
		cfg, err = clientcfg.Load(dir)
	}
	if err == nil {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		src := *source
		if src == "" {
			src = cfg.Update.URL
		}
		switch sub {
		case "status":
			err = updateStatus(cfg, src, stdout)
		default:
			err = updateRun(ctx, cfg, dir, src, sub == "check", stdout, stderr)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
	}
	return 0
}

func updateStatus(cfg *clientcfg.Config, src string, stdout io.Writer) error {
	if src == "" {
		src = update.DefaultBaseURL
	}
	_, _ = fmt.Fprintln(stdout, "当前版本:", version)
	if !update.IsRelease(version) {
		_, _ = fmt.Fprintln(stdout, "这是开发构建，不参与更新")
	}
	_, _ = fmt.Fprintln(stdout, "更新源:", src)
	if len(cfg.Update.Mirrors) > 0 {
		_, _ = fmt.Fprintln(stdout, "加速前缀:", strings.Join(cfg.Update.Mirrors, ", "))
	}
	if cfg.Update.Proxy != "" {
		_, _ = fmt.Fprintln(stdout, "更新代理:", update.RedactProxy(cfg.Update.Proxy))
	} else {
		_, _ = fmt.Fprintln(stdout, "更新代理: 无（不读环境变量，直连）")
	}
	if prog, err := svc.ProgramPath(); err == nil {
		_, _ = fmt.Fprintln(stdout, "程序位置:", prog)
		if _, err := os.Stat(prog + ".previous"); err == nil {
			_, _ = fmt.Fprintln(stdout, "上一版本备份:", prog+".previous")
		}
	}
	return nil
}

func updateRun(ctx context.Context, cfg *clientcfg.Config, dir, src string, checkOnly bool, stdout, stderr io.Writer) error {
	if !update.IsRelease(version) {
		return fmt.Errorf("当前是开发构建（%s），不参与更新", version)
	}
	prog, err := svc.ProgramPath()
	if err != nil {
		return err
	}
	if !checkOnly {
		if err := precheck(); err != nil {
			return err
		}
		if _, err := os.Stat(prog); err != nil {
			return errors.New("客户端还没有安装（找不到 " + prog + "），先执行 webssh-client install")
		}
	}
	// 下载的文件和更新器自己的状态放在临时目录里，用完就删。建在程序旁边：用户级目录，
	// 能写也不像 /tmp 那样可能不让执行；建不了就退到系统临时目录。
	work, err := os.MkdirTemp(filepath.Dir(prog), ".webssh-client-update-")
	if err != nil {
		if work, err = os.MkdirTemp("", "webssh-client-update-"); err != nil {
			return err
		}
	}
	defer func() { _ = os.RemoveAll(work) }()
	u, err := update.New(version, src, work)
	if err != nil {
		return err
	}
	u.Asset, u.Product = clientAssetName(), "webssh-client"
	net := cfg.UpdateNet()
	net.NoEnvProxy = true // 防御：不管 UpdateNet 怎么变，客户端都不读环境变量代理
	u.Net = func() update.Net { return net }
	u.Log = func(level, msg string) {
		if level == update.LevelWarn || level == update.LevelError {
			msg = "！" + msg
		}
		_, _ = fmt.Fprintln(stdout, "  "+msg)
	}
	if tuneUpdater != nil {
		tuneUpdater(u)
	}

	info, err := u.Check(ctx)
	if err != nil {
		return err
	}
	if !info.Available {
		_, _ = fmt.Fprintf(stdout, "已经是最新版本（%s）\n", version)
		return nil
	}
	if checkOnly {
		_, _ = fmt.Fprintf(stdout, "有新版本 %s（当前 %s）。更新：webssh-client update apply\n", info.Latest, version)
		return nil
	}
	if err := u.Download(ctx); err != nil {
		return err
	}
	staged := u.Staged()
	if staged == "" {
		return errors.New("没有下载到新程序")
	}

	// 安装前自检：新程序报得出清单里的版本号，并且读得通现有的配置。
	_, _ = fmt.Fprintln(stdout, "  安装前自检：新程序的版本号，和它能不能读现有的配置")
	out, err := exec.CommandContext(ctx, staged, "-version").Output()
	if got := strings.TrimSpace(string(out)); err != nil || got != info.Latest {
		return fmt.Errorf("自检没过，没有安装：新程序报的版本是 %q，清单里是 %q（%v）", got, info.Latest, err)
	}
	if out, err := exec.CommandContext(ctx, staged, "-selftest", "-data", dir).CombinedOutput(); err != nil {
		return fmt.Errorf("自检没过，没有安装：新版本读不了现有的配置\n%s", strings.TrimSpace(string(out)))
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// 从这里开始改动程序文件，不再响应取消。
	previous := prog + ".previous"
	if err := installBinary(prog, previous); err != nil {
		return fmt.Errorf("备份当前程序到 %s: %w", previous, err)
	}
	_, _ = fmt.Fprintf(stdout, "  安装 %s 并重启服务\n\n", info.Latest)
	if installErr := runProgram(stdout, stderr, staged, "install", "-data", dir); installErr != nil {
		_, _ = fmt.Fprintf(stderr, "\n新版本 %s 没能正常安装（%v），换回 %s\n\n", info.Latest, installErr, version)
		if err := runProgram(stdout, stderr, previous, "install", "-data", dir); err != nil {
			return fmt.Errorf("新版本 %s 没能正常安装，换回 %s 也失败了: %v\n原来的程序在 %s，手动执行：%s install -data %s", info.Latest, version, err, previous, previous, dir)
		}
		return fmt.Errorf("新版本 %s 没能正常安装，已换回 %s", info.Latest, version)
	}
	_, _ = fmt.Fprintf(stdout, "\n已从 %s 更新到 %s。原来的程序留在 %s。\n", version, info.Latest, previous)
	return nil
}

// runProgram 运行一个程序，输出交给 stdout 和 stderr。
func runProgram(stdout, stderr io.Writer, exe string, args ...string) error {
	cmd := exec.Command(exe, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd.Run()
}
