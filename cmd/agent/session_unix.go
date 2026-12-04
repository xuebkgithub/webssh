//go:build !windows

package main

import "syscall"

// respawnToDetach：会话进程要再启动一次自己，才能彻底脱离主进程。
const respawnToDetach = true

// detachAttr 让新进程自成一个会话：服务管理器按进程组清理主进程时不会带走它，
// 也不受启动它的终端影响。
func detachAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
