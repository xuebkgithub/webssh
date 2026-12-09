package webapi

import (
	"errors"
	"time"

	"github.com/xuebkgithub/webssh/internal/asset"
	"github.com/xuebkgithub/webssh/internal/session"
)

// 写入失败而会话还在（和会话进程的连接短暂断开）时，隔 startupRetryWait 再试，最多 startupRetries 次。
const (
	startupRetries   = 5
	startupRetryWait = 2 * time.Second
)

// runStartup 依次执行一条资产的启动命令：每条先等它自己的等待时间，再把命令和回车写入终端。
// 会话已经结束（session.ErrGone）就停，剩下的不再执行；别的写入错误重试几次，仍然不行才放弃。
// 返回写进去了几条，以及让它停下来的错误。
//
// 这是 Agent 自己写入的，不是哪条连接的键盘输入，所以不经过控制端的判断。
// 只靠等待时间控制节奏，不知道上一条有没有执行完。
func runStartup(write func([]byte) error, cmds []asset.Command, sleep func(time.Duration)) (sent int, err error) {
	for i, c := range cmds {
		sleep(time.Duration(c.WaitMs) * time.Millisecond)
		for attempt := 0; ; attempt++ {
			if err = write([]byte(c.Cmd + "\r")); err == nil {
				break
			}
			if errors.Is(err, session.ErrGone) || attempt == startupRetries {
				return i, err
			}
			sleep(startupRetryWait)
		}
	}
	return len(cmds), nil
}
