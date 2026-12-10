package relay

import (
	"sync"
	"time"
)

// 中继端口上管理请求的认证失败限流。两个计数器都是固定窗口：同一个来源失败满
// adminFailPerSource 次、或者全体来源合计失败满 adminFailTotal 次之后，到窗口结束为止
// 一律拒绝。只限流不锁定：锁定要人解除，会让攻击者造成的不便无限延长；兜底是管理端口
// 和本机的 webssh-relay 命令，它们不受影响。测试可以缩短窗口、调小来源表的上限。
var (
	adminFailWindow  = time.Minute
	adminFailSources = 10000    // 来源表的上限，满了之后新的来源按全体限流处理
	adminNow         = time.Now // 限流用的时钟，测试可以换掉
)

const (
	adminFailPerSource = 10
	adminFailTotal     = 100
)

type failLimiter struct {
	mu      sync.Mutex
	start   time.Time // 当前窗口的开始
	total   int
	warned  bool // 这个窗口里已经警告过进入全体限流
	sources map[string]int
}

// failTicket 是 admit 先占下的一次失败额度。
type failTicket struct {
	src    string
	window time.Time // 占额度时的窗口；窗口换过之后退回不再改动计数
}

// roll 在窗口过去之后清空计数。调用方持有 mu。
func (l *failLimiter) roll(now time.Time) {
	if l.sources == nil || now.Sub(l.start) >= adminFailWindow {
		l.start, l.total, l.warned, l.sources = now, 0, false, map[string]int{}
	}
}

// admit 在比较令牌之前调用。被限流时返回原因："global"（全体）或 "source"（这个来源）；
// 否则先按失败占下一次额度并返回凭据：认证成功时 release 退回，失败时 failed 确认。
// 检查和占额度在同一把锁里，同时到达的请求不会一起越过上限。
func (l *failLimiter) admit(src string, now time.Time) (failTicket, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roll(now)
	n, seen := l.sources[src]
	switch {
	case l.total >= adminFailTotal:
		return failTicket{}, "global"
	case !seen && len(l.sources) >= adminFailSources:
		return failTicket{}, "global"
	case n >= adminFailPerSource:
		return failTicket{}, "source"
	}
	l.sources[src]++
	l.total++
	return failTicket{src: src, window: l.start}, ""
}

// release 退回认证成功的请求占下的额度。
func (l *failLimiter) release(t failTicket) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t.src == "" || !t.window.Equal(l.start) {
		return
	}
	l.total--
	if l.sources[t.src]--; l.sources[t.src] <= 0 {
		delete(l.sources, t.src)
	}
}

// failed 确认一次认证失败。返回真表示全体进入了限流（每个窗口只有一次），调用方据此记警告。
func (l *failLimiter) failed(t failTicket) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !t.window.Equal(l.start) || l.warned || l.total < adminFailTotal {
		return false
	}
	l.warned = true
	return true
}
