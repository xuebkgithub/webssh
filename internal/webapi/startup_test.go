package webapi

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/asset"
	"github.com/xuebkgithub/webssh/internal/session"
)

// startupRecorder 按顺序记下 runStartup 做的每件事：等了多久，或者写了什么。
type startupRecorder struct {
	steps   []string
	failAt  int   // 从第几次写入开始返回错误，0 表示都成功
	failN   int   // 连续失败几次，0 表示一直失败
	failErr error // 失败时返回的错误，缺省是会话已经结束
	written int
}

func (r *startupRecorder) sleep(d time.Duration) { r.steps = append(r.steps, "sleep "+d.String()) }
func (r *startupRecorder) write(p []byte) error {
	r.written++
	if r.failAt != 0 && r.written >= r.failAt && (r.failN == 0 || r.written < r.failAt+r.failN) {
		if r.failErr != nil {
			return r.failErr
		}
		return session.ErrGone
	}
	r.steps = append(r.steps, "write "+string(p))
	return nil
}

func TestRunStartupOrderAndWaits(t *testing.T) {
	var r startupRecorder
	n, err := runStartup(r.write, []asset.Command{{Cmd: "echo one", WaitMs: 1000}, {Cmd: "echo two", WaitMs: 2000}, {Cmd: "ls", WaitMs: 0}}, r.sleep)
	want := []string{"sleep 1s", "write echo one\r", "sleep 2s", "write echo two\r", "sleep 0s", "write ls\r"}
	if !reflect.DeepEqual(r.steps, want) || n != 3 || err != nil {
		t.Fatalf("写入了 %d 条，步骤 %q，期望 %q", n, r.steps, want)
	}
}

func TestRunStartupNoCommands(t *testing.T) {
	var r startupRecorder
	if n, err := runStartup(r.write, nil, r.sleep); n != 0 || err != nil || len(r.steps) != 0 {
		t.Fatalf("没有命令时不应等待也不应写入: %d %q", n, r.steps)
	}
}

func TestRunStartupStopsWhenSessionGone(t *testing.T) {
	r := startupRecorder{failAt: 2}
	n, err := runStartup(r.write, []asset.Command{{Cmd: "exit", WaitMs: 0}, {Cmd: "echo late", WaitMs: 5000}, {Cmd: "echo later", WaitMs: 0}}, r.sleep)
	want := []string{"sleep 0s", "write exit\r", "sleep 5s"}
	if !reflect.DeepEqual(r.steps, want) || n != 1 || !errors.Is(err, session.ErrGone) {
		t.Fatalf("会话结束之后不应再继续，也不应重试: %d %v %q", n, err, r.steps)
	}
}

// 和会话进程的连接短暂断开时写入会失败，但会话还在：隔一会儿再试，接上之后继续执行剩下的。
func TestRunStartupRetriesWhenLinkBrieflyLost(t *testing.T) {
	r := startupRecorder{failAt: 2, failN: 2, failErr: errors.New("连接暂时断开")}
	n, err := runStartup(r.write, []asset.Command{{Cmd: "one", WaitMs: 0}, {Cmd: "two", WaitMs: 100}, {Cmd: "three", WaitMs: 0}}, r.sleep)
	want := []string{"sleep 0s", "write one\r", "sleep 100ms", "sleep " + startupRetryWait.String(), "sleep " + startupRetryWait.String(), "write two\r", "sleep 0s", "write three\r"}
	if !reflect.DeepEqual(r.steps, want) || n != 3 || err != nil {
		t.Fatalf("应当重试后继续: %d %v %q", n, err, r.steps)
	}
}

// 一直写不进去：试够次数就放弃，把错误交回去记日志。
func TestRunStartupGivesUpAfterRetries(t *testing.T) {
	lost := errors.New("连接断开")
	r := startupRecorder{failAt: 1, failErr: lost}
	n, err := runStartup(r.write, []asset.Command{{Cmd: "one", WaitMs: 0}, {Cmd: "two", WaitMs: 0}}, r.sleep)
	if n != 0 || !errors.Is(err, lost) || r.written != startupRetries+1 {
		t.Fatalf("应当试 %d 次后放弃: 写成 %d 条，试了 %d 次，err=%v", startupRetries+1, n, r.written, err)
	}
}
