//go:build unix

package main

import (
	"fmt"
	"os"
	"syscall"
)

// becomeOwner 在以 root 运行、而数据目录属于别的用户时，把自己换成那个用户。
// 装成系统服务后 Relay 以专门的用户运行，管理命令是用 sudo 跑的：不换的话，
// token rotate 写出来的 relay.toml 归 root，Relay 下次启动就读不了。
func becomeOwner(dataDir string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	fi, err := os.Stat(dataDir)
	if err != nil {
		return nil // 目录不存在等情况留给后面的命令去报
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid == 0 {
		return nil
	}
	if err := syscall.Setgroups([]int{int(st.Gid)}); err != nil {
		return fmt.Errorf("换成数据目录的属主失败: %w", err)
	}
	if err := syscall.Setgid(int(st.Gid)); err != nil {
		return fmt.Errorf("换成数据目录的属主失败: %w", err)
	}
	if err := syscall.Setuid(int(st.Uid)); err != nil {
		return fmt.Errorf("换成数据目录的属主失败: %w", err)
	}
	return nil
}
