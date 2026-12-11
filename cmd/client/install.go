package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/xuebkgithub/webssh/internal/service"
)

// serviceOps 是 install 和 uninstall 用到的自启注册操作。service.Client 满足它，测试里换成替身。
type serviceOps interface {
	ProgramPath() (string, error)
	Stop()
	Install(exe, dataDir string) (string, error)
	Uninstall() (string, error)
}

var (
	svc      serviceOps = service.Client
	precheck            = precheckRoot
)

// precheckRoot 在动任何文件之前确认有权限注册或移除自启。
func precheckRoot() error {
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		return errors.New("客户端在 Linux 上注册为 systemd 系统服务，需要 root 权限：请用 root 运行，或在命令前加 sudo")
	}
	return nil
}

func runInstall(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("webssh-client install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataFlagVal := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := doInstall(*dataFlagVal, stdout); err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
	}
	return 0
}

func doInstall(dataArg string, stdout io.Writer) error {
	dataDir, err := resolveDataDir(dataArg)
	if err != nil {
		return err
	}
	if err := precheck(); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	target, err := svc.ProgramPath()
	if err != nil {
		return err
	}
	// 先停掉旧服务，才能替换程序文件。
	svc.Stop()
	if exe != target {
		if err := installBinary(exe, target); err != nil {
			return err
		}
	}
	msg, err := svc.Install(target, dataDir)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stdout, msg)
	_, _ = fmt.Fprintf(stdout, "程序已安装到 %s，当前这个文件可以删除。\n", target)
	_, _ = fmt.Fprintln(stdout, "下一步：用 webssh-client join 加入 Relay（需要管理员给的一次性加入口令）。")
	return nil
}

func runUninstall(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("webssh-client uninstall", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataFlag(fs) // 接受 -data 但不用：数据目录总是保留
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := precheck(); err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
	}
	msg, err := svc.Uninstall()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
	}
	if target, err := svc.ProgramPath(); err == nil {
		_ = os.Remove(target)
	}
	_, _ = fmt.Fprintln(stdout, msg+"。数据目录保留，没有删除。")
	return 0
}

// installBinary 把程序复制到 dst：先写临时文件再改名，不会留下半个文件。
func installBinary(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}
