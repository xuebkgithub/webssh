package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/xuebkgithub/webssh/internal/hold"
	"github.com/xuebkgithub/webssh/internal/ipc"
)

// detachedEnv 标记“这已经是脱离了主进程的那个会话进程”。
const detachedEnv = "WEBSSH_SESSION_DETACHED"

// spawnSession 启动一个独立的会话进程。启动参数（含令牌）经标准输入交给它，
// 不出现在命令行和环境变量里。
func spawnSession(exe string) func(ipc.Launch) error {
	return func(l ipc.Launch) error {
		cmd := exec.Command(exe, "session")
		return startWithLaunch(cmd, l, !respawnToDetach)
	}
}

// startWithLaunch 启动 cmd 并把启动参数写进它的标准输入。detach 为 true 时让它脱离
// 当前进程的会话和进程组。
func startWithLaunch(cmd *exec.Cmd, l ipc.Launch, detach bool) error {
	body, err := json.Marshal(l)
	if err != nil {
		return err
	}
	// 启动参数要在本函数返回之前写完：中转的那个进程启动完下一个就退出，交给后台
	// 去写的话，它可能还没写出去进程就没了，真正的会话进程读到的是空的。
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = nil, nil
	if detach {
		cmd.SysProcAttr = detachAttr()
		cmd.Env = append(os.Environ(), detachedEnv+"=1")
	}
	if err := cmd.Start(); err != nil {
		stdin.Close()
		return err
	}
	_, werr := stdin.Write(body)
	if cerr := stdin.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		cmd.Process.Kill()
		go cmd.Wait()
		return werr
	}
	// 回收子进程。需要再启动一次才能脱离的平台上，这个子进程马上就退出。
	go cmd.Wait()
	return nil
}

// runSession 是 session 子命令：作为会话进程运行。只由主进程启动，不面向用户。
func runSession() error {
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
	if err != nil {
		return err
	}
	var l ipc.Launch
	if err := json.Unmarshal(raw, &l); err != nil || l.ID == "" || l.Token == "" || l.Socket == "" {
		return errors.New("session 子命令只由 Agent 自己调用")
	}
	if respawnToDetach && os.Getenv(detachedEnv) == "" {
		// 再启动一次并立即退出：真正的会话进程因此不再是主进程的子进程。主进程用
		// “原地替换”的方式重启后不会回收子进程，留着父子关系会积累僵尸进程。
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		return startWithLaunch(exec.Command(exe, "session"), l, true)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	// 终端里按 Ctrl+C 结束主进程时，同一个终端里的信号不应该带走会话。
	signal.Ignore(os.Interrupt, syscall.SIGHUP)
	return hold.Run(ctx, hold.Options{Launch: l})
}
