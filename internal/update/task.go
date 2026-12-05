package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// 任务种类。检查任务包含下载和校验，结束时新版本处于待安装状态；
// 安装任务从自检开始，到新版本确认运行正常为止，中间跨一次重启。
const (
	TaskCheck   = "check"
	TaskInstall = "install"
)

// 任务状态。
const (
	StateRunning   = "running"
	StateSucceeded = "succeeded"
	StateFailed    = "failed"
	StateCanceled  = "canceled"
)

// 任务阶段，按执行顺序。
const (
	PhaseCheck    = "check"
	PhaseDownload = "download"
	PhaseVerify   = "verify"
	PhaseSelfTest = "selftest"
	PhaseBackup   = "backup"
	PhaseSwap     = "swap"
	PhaseRestart  = "restart"
	PhaseConfirm  = "confirm"
)

// 日志级别。
const (
	LevelInfo    = "info"
	LevelSuccess = "success"
	LevelWarn    = "warn"
	LevelError   = "error"
)

// maxTaskLogs 是一个任务保留的日志条数上限，超过后丢弃最早的。
const maxTaskLogs = 500

var (
	// ErrBusy 表示已有更新任务在执行。
	ErrBusy = errors.New("update: 已有更新任务在执行")
	// ErrNotStaged 表示没有下载好的新版本可以安装。
	ErrNotStaged = errors.New("update: 没有已下载的新版本，请先检查更新")
	// ErrNotCancelable 表示当前没有可以取消的任务。
	ErrNotCancelable = errors.New("update: 当前没有可以取消的任务")
)

// LogEntry 是任务的一条日志。Seq 在一个任务内从 1 递增。
type LogEntry struct {
	Seq   int       `json:"seq"`
	Time  time.Time `json:"time"`
	Level string    `json:"level"`
	Msg   string    `json:"msg"`
}

// Task 是一次更新任务的状态。它保存在数据目录的 update-task.json，
// 所以页面刷新、Agent 重启之后都还能看到进度和历史日志。
type Task struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	State     string    `json:"state"`
	Phase     string    `json:"phase"`
	From      string    `json:"from"`
	To        string    `json:"to,omitempty"`
	StartedAt time.Time `json:"startedAt"`
	EndedAt   time.Time `json:"endedAt,omitzero"`
	// ElapsedMs 由 Agent 计算，界面不用自己的时钟。
	ElapsedMs int64 `json:"elapsedMs"`
	// Percent 只在算得出来时才有（下载阶段，或任务已成功）。
	Percent    *float64 `json:"percent,omitempty"`
	BytesDone  int64    `json:"bytesDone,omitempty"`
	BytesTotal int64    `json:"bytesTotal,omitempty"`
	Speed      float64  `json:"speed,omitempty"` // 字节每秒
	Error      string   `json:"error,omitempty"`
	// Cancelable 为 true 时取消不会留下任何改动。
	Cancelable bool       `json:"cancelable"`
	LastSeq    int        `json:"lastSeq"`
	Logs       []LogEntry `json:"logs,omitempty"`
}

func (u *Updater) taskPath() string { return filepath.Join(u.DataDir, "update-task.json") }

// loadTaskLocked 在第一次用到任务时从磁盘读回上一次的任务。
func (u *Updater) loadTaskLocked() {
	if u.taskLoaded {
		return
	}
	u.taskLoaded = true
	b, err := os.ReadFile(u.taskPath())
	if err != nil {
		return
	}
	var t Task
	if json.Unmarshal(b, &t) != nil || t.ID == "" {
		return
	}
	u.task = &t
	// 任务还在执行就说明上一个进程没走完。重启前后的两个阶段由 Startup 接着处理，
	// 其余阶段只能是进程中途退出了。
	if t.State == StateRunning && t.Phase != PhaseRestart && t.Phase != PhaseConfirm {
		u.appendLogLocked(LevelError, "Agent 在任务执行中退出，任务中断")
		u.finishLocked(StateFailed, "Agent 在任务执行中退出")
	}
}

func (u *Updater) saveTaskLocked() {
	if u.task == nil {
		return
	}
	b, _ := json.Marshal(u.task)
	tmp := u.taskPath() + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, u.taskPath())
	}
}

func (u *Updater) runningLocked() bool {
	u.loadTaskLocked()
	return u.task != nil && u.task.State == StateRunning
}

func (u *Updater) appendLogLocked(level, msg string) {
	t := u.task
	t.LastSeq++
	t.Logs = append(t.Logs, LogEntry{Seq: t.LastSeq, Time: time.Now(), Level: level, Msg: msg})
	if len(t.Logs) > maxTaskLogs {
		t.Logs = append([]LogEntry(nil), t.Logs[len(t.Logs)-maxTaskLogs:]...)
	}
}

func (u *Updater) finishLocked(state, errMsg string) {
	t := u.task
	t.State, t.Error, t.EndedAt = state, errMsg, time.Now()
	t.Cancelable, t.Speed = false, 0
	u.saveTaskLocked()
}

// logf 给正在执行的任务记一条日志。没有任务在执行时不记（Log 不为空时仍交给它），
// 所以 Check、Download、Apply 单独调用时不受影响。
func (u *Updater) logf(level, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if u.Log != nil {
		u.Log(level, msg)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.runningLocked() {
		return
	}
	u.appendLogLocked(level, msg)
	u.saveTaskLocked()
}

// setPhase 切换任务阶段。cancelable 说明这个阶段里取消是否安全。
func (u *Updater) setPhase(phase string, cancelable bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.runningLocked() {
		return
	}
	u.task.Phase, u.task.Cancelable = phase, cancelable
	if phase != PhaseDownload {
		u.task.Speed = 0
	}
	u.saveTaskLocked()
}

func (u *Updater) setTarget(version string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.runningLocked() {
		u.task.To = version
		u.saveTaskLocked()
	}
}

// setProgress 更新下载进度。只改内存，不写盘。
func (u *Updater) setProgress(done, total int64, speed float64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.runningLocked() {
		u.task.BytesDone, u.task.BytesTotal, u.task.Speed = done, total, speed
	}
}

// viewLocked 返回任务的副本，只带 Seq 大于 after 的日志；after 为负时不带日志。
func (u *Updater) viewLocked(after int) *Task {
	u.loadTaskLocked()
	if u.task == nil {
		return nil
	}
	t := *u.task
	t.Logs = nil
	if after >= 0 {
		for i, e := range u.task.Logs {
			if e.Seq > after {
				t.Logs = append([]LogEntry(nil), u.task.Logs[i:]...)
				break
			}
		}
	}
	end := t.EndedAt
	if end.IsZero() {
		end = time.Now()
	}
	t.ElapsedMs = max(end.Sub(t.StartedAt).Milliseconds(), 0)
	switch {
	case t.State == StateSucceeded:
		p := 100.0
		t.Percent = &p
	case t.Phase == PhaseDownload && t.BytesTotal > 0:
		p := float64(t.BytesDone) * 100 / float64(t.BytesTotal)
		t.Percent = &p
	}
	return &t
}

// Snapshot 返回更新状态，任务里带上 Seq 大于 after 的日志。
func (u *Updater) Snapshot(after int) Info {
	u.mu.Lock()
	defer u.mu.Unlock()
	i := u.infoLocked()
	i.Task = u.viewLocked(max(after, 0))
	return i
}

// Start 在后台开始一个任务，立即返回。同一时间只能有一个任务。
func (u *Updater) Start(kind string) error {
	if kind != TaskCheck && kind != TaskInstall {
		return fmt.Errorf("update: 未知的任务种类 %q", kind)
	}
	u.mu.Lock()
	if u.runningLocked() {
		u.mu.Unlock()
		return ErrBusy
	}
	if kind == TaskInstall && u.staged == "" {
		u.mu.Unlock()
		return ErrNotStaged
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t := &Task{ID: strconv.FormatInt(time.Now().UnixNano(), 36), Kind: kind, State: StateRunning,
		From: u.Current, StartedAt: time.Now(), Cancelable: true}
	if kind == TaskInstall {
		t.Phase, t.To = PhaseSelfTest, u.latest.Version
	} else {
		t.Phase = PhaseCheck
	}
	done := make(chan struct{})
	u.task, u.cancel, u.done = t, cancel, done
	u.saveTaskLocked()
	u.mu.Unlock()

	go func() {
		defer close(done)
		defer cancel()
		u.runTask(ctx, kind)
	}()
	return nil
}

func (u *Updater) runTask(ctx context.Context, kind string) {
	var err error
	if kind == TaskInstall {
		// 成功时进程已被替换，走不到下面；任务由新进程的 Startup 和 Confirm 收尾。
		if err = u.Apply(ctx); err == nil {
			return
		}
	} else {
		var info Info
		if info, err = u.Check(ctx); err == nil && !info.Available {
			u.logf(LevelSuccess, "已是最新版本 %s", u.Current)
			u.endTask(StateSucceeded, "")
			return
		}
		if err == nil {
			err = u.Download(ctx)
		}
		if err == nil {
			u.logf(LevelSuccess, "新版本 %s 已就绪，可以安装", info.Latest)
			u.endTask(StateSucceeded, "")
			return
		}
	}
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		u.logf(LevelWarn, "任务已取消，程序和数据没有任何改动")
		u.endTask(StateCanceled, "")
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		u.logf(LevelError, "任务超时")
		u.endTask(StateFailed, "任务超时")
	default:
		u.logf(LevelError, "%v", err)
		u.endTask(StateFailed, err.Error())
	}
}

func (u *Updater) endTask(state, errMsg string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.runningLocked() {
		u.finishLocked(state, errMsg)
	}
}

// Cancel 取消正在执行的任务。只有还没开始改动程序文件的阶段可以取消。
func (u *Updater) Cancel() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.runningLocked() || !u.task.Cancelable || u.cancel == nil {
		return ErrNotCancelable
	}
	u.appendLogLocked(LevelWarn, "收到取消请求")
	u.saveTaskLocked()
	u.cancel()
	return nil
}

// Wait 等本进程里正在执行的任务结束。
func (u *Updater) Wait() {
	u.mu.Lock()
	done := u.done
	u.mu.Unlock()
	if done != nil {
		<-done
	}
}

// resumeTask 在程序启动时接上重启前的安装任务。
func (u *Updater) resumeTask() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.runningLocked() {
		return
	}
	t := u.task
	if t.To != u.Current {
		u.appendLogLocked(LevelError, fmt.Sprintf("重启后运行的是 %s，不是目标版本 %s", u.Current, t.To))
		u.finishLocked(StateFailed, "程序没有被替换成新版本")
		return
	}
	t.Phase, t.Cancelable = PhaseConfirm, false
	u.appendLogLocked(LevelInfo, fmt.Sprintf("新版本 %s 已启动，观察运行是否正常", u.Current))
	u.saveTaskLocked()
}

// formatBytes 把字节数写成便于阅读的形式。
func formatBytes(n float64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", n/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", n/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", n/(1<<10))
	}
	return fmt.Sprintf("%.0f B", n)
}
