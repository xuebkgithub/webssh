//go:build windows

package update

import (
	"os"
	"os/exec"
)

// restart 启动新进程后退出。新进程会重试监听端口，直到旧进程释放。
func restart(exe string) error {
	cmd := exec.Command(exe, os.Args[1:]...)
	if err := cmd.Start(); err != nil {
		return err
	}
	os.Exit(0)
	return nil
}
