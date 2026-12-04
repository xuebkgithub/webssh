//go:build windows

package main

import "syscall"

// Windows 上父进程退出不影响子进程，也没有僵尸进程，直接脱离即可。
const respawnToDetach = false

const (
	createNewProcessGroup = 0x00000200
	detachedProcess       = 0x00000008
)

func detachAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: createNewProcessGroup | detachedProcess, HideWindow: true}
}
