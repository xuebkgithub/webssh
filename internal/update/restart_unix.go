//go:build !windows

package update

import (
	"os"
	"syscall"
)

// restart 用新程序替换当前进程。进程号不变，launchd / systemd 不会察觉。
func restart(exe string) error {
	return syscall.Exec(exe, os.Args, os.Environ())
}
