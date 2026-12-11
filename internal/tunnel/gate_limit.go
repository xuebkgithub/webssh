package tunnel

import (
	"net"
	"sync"
	"time"
)

// 直连入口的限流参数：同一来源 failWindow 内认证失败 failMax 次，之后 banFor 内拒绝它的新连接。
const (
	failWindow = time.Minute
	failMax    = 5
	banFor     = 5 * time.Minute
	// limiterSweep 是记录的来源数超过多少时顺手清理一次过期记录，免得被换着来源的人撑大。
	limiterSweep = 4096
)

// limiter 按来源记认证失败次数和封禁。
type limiter struct {
	now func() time.Time

	mu    sync.Mutex
	fails map[string][]time.Time
	ban   map[string]time.Time
}

func newLimiter(now func() time.Time) *limiter {
	return &limiter{now: now, fails: map[string][]time.Time{}, ban: map[string]time.Time{}}
}

// banned 报告来源 key 现在是否在封禁期内。
func (l *limiter) banned(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	until, ok := l.ban[key]
	if !ok {
		return false
	}
	if l.now().Before(until) {
		return true
	}
	delete(l.ban, key)
	return false
}

// fail 记一次认证失败，达到上限时开始封禁。
func (l *limiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if len(l.fails)+len(l.ban) > limiterSweep {
		l.sweep(now)
	}
	recent := l.recent(key, now)
	recent = append(recent, now)
	if len(recent) >= failMax {
		l.ban[key] = now.Add(banFor)
		delete(l.fails, key)
		return
	}
	l.fails[key] = recent
}

// count 返回来源 key 在窗口内的失败次数。
func (l *limiter) count(key string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recent(key, l.now()))
}

// recent 返回窗口内的失败时间并顺手丢掉过期的。调用方持有锁。
func (l *limiter) recent(key string, now time.Time) []time.Time {
	old := l.fails[key]
	keep := old[:0]
	for _, t := range old {
		if now.Sub(t) < failWindow {
			keep = append(keep, t)
		}
	}
	if len(keep) == 0 {
		delete(l.fails, key)
		return nil
	}
	l.fails[key] = keep
	return keep
}

func (l *limiter) sweep(now time.Time) {
	for k := range l.fails {
		l.recent(k, now)
	}
	for k, until := range l.ban {
		if !now.Before(until) {
			delete(l.ban, k)
		}
	}
}

// sourceKey 取连接来源的 IP 作限流的键。
func sourceKey(a net.Addr) string {
	if a == nil {
		return "unknown"
	}
	host, _, err := net.SplitHostPort(a.String())
	if err != nil {
		return a.String()
	}
	return host
}
