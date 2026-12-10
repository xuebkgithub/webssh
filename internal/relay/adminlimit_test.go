package relay

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 同一个来源同时来很多个请求：走到比较令牌的不超过每来源的上限（审查发现：检查和计数分开加锁时会超）。
func TestFailLimiterConcurrent(t *testing.T) {
	var l failLimiter
	now := time.Now()
	var admitted atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 500 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			tk, why := l.admit("198.51.100.7", now)
			if why != "" {
				return
			}
			admitted.Add(1)
			l.failed(tk)
		}()
	}
	close(start)
	wg.Wait()
	if n := admitted.Load(); n != adminFailPerSource {
		t.Fatalf("走到比较令牌的有 %d 个，应为 %d", n, adminFailPerSource)
	}
}

// 认证成功的请求不算失败：先占的额度退回。
func TestFailLimiterSuccessReleases(t *testing.T) {
	var l failLimiter
	now := time.Now()
	for i := range 3 * adminFailPerSource {
		tk, why := l.admit("a", now)
		if why != "" {
			t.Fatalf("第 %d 个成功的请求被限流：%s", i+1, why)
		}
		l.release(tk)
	}
	for range adminFailPerSource {
		tk, _ := l.admit("a", now)
		l.failed(tk)
	}
	if _, why := l.admit("a", now); why != "source" {
		t.Fatalf("失败 %d 次之后应按来源限流，得到 %q", adminFailPerSource, why)
	}
	// 上一个窗口占的额度在新窗口里退回不影响新窗口的计数。
	tk, _ := l.admit("b", now)
	later := now.Add(adminFailWindow)
	for range adminFailPerSource - 1 {
		t2, _ := l.admit("b", later)
		l.failed(t2)
	}
	l.release(tk)
	t3, _ := l.admit("b", later)
	l.failed(t3)
	if _, why := l.admit("b", later); why != "source" {
		t.Fatalf("旧窗口的退回改动了新窗口的计数：%q", why)
	}
}

// 进入全体限流的警告每个窗口只有一次。
func TestFailLimiterGlobalOnce(t *testing.T) {
	var l failLimiter
	now := time.Now()
	warned := 0
	for i := range adminFailTotal + 20 {
		tk, why := l.admit(string(rune('A'+i/adminFailPerSource))+"src", now)
		if why != "" {
			continue
		}
		if l.failed(tk) {
			warned++
		}
	}
	if warned != 1 {
		t.Fatalf("全体限流的警告有 %d 次", warned)
	}
}
