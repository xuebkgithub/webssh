package files

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"

	"github.com/xuebkgithub/webssh/internal/logx"
)

// 传输任务。约定见 docs/命令行与文件管理方案.md 第 4.4、4.5 节。
//
// 任务有两种：
//
//	copy    复制到这个端点：来源就在这个端点上（同一台机器里的复制），或者在别的端点上
//	        （另一台主机、本机磁盘，见 Job.From）。数据由这个进程自己搬，主进程重启、
//	        浏览器关掉都不影响。
//	upload  浏览器传上来的一批文件。数据在浏览器手里，这里只记账：哪些文件传完了，
//	        没传完的各自确认写到了哪。浏览器回来后凭这份账接着传。
//
// 每个任务落盘成两个文件：<ID>.json 是任务本身，<ID>.done 是已经传完的文件清单（每完成
// 一个追加一行）。会话结束后它们留在盘上，同一个端点再开文件会话时由主进程点名接回来。

const (
	// Workers 是一个任务里同时传几个文件。
	Workers = 3
	// segment 是一次连续写入的长度：写完一段才把"已确认写入的长度"往前推。
	segment = 8 << 20
	// maxListed 是任务里最多列出多少条冲突和失败；再多只计数。
	maxListed = 200
	// uploadIdle：上传任务这么久没有动静，就显示成在等浏览器。
	uploadIdle = 15 * time.Second
)

// 任务的状态。
const (
	StateRunning     = "running"
	StatePaused      = "paused"
	StateConflict    = "conflict" // 其余的都传完了，剩下同名的等用户决定
	StateWaiting     = "waiting"  // 上传任务：在等浏览器送数据
	StateDone        = "done"
	StateFailed      = "failed" // 结束了，但有文件没传成
	StateCanceled    = "canceled"
	StateInterrupted = "interrupted" // 上一个文件会话结束时它还没完
)

// PartMeta 记一个没传完的文件：来源当时的大小和修改时间，以及确认已经写下的长度。
// 续传前来源变了就从头传。
type PartMeta struct {
	Size  int64 `json:"size"`
	MTime int64 `json:"mtime"`
	Safe  int64 `json:"safe"`
}

// Conflict 是一个等用户决定的同名文件。
type Conflict struct {
	Rel      string `json:"rel"`
	Dst      string `json:"dst"`
	SrcSize  int64  `json:"srcSize"`
	SrcMTime int64  `json:"srcMtime"`
	DstSize  int64  `json:"dstSize"`
	DstMTime int64  `json:"dstMtime"`
}

// Failure 是一个没传成的文件。
type Failure struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// Job 是一个传输任务。带 json 标签的字段落盘，也是接口返回的内容。
type Job struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Key   string `json:"key"`   // 端点是谁（资产 ID）
	Owner string `json:"owner"` // 现在由哪个文件会话管着

	// From 是来源在哪个端点：空表示就在这个端点上，否则是 PeerLocal、PeerAsset 加资产 ID，或 PeerNode 加节点 ID。
	// FromName 是它的名称，给界面和日志看。
	From     string `json:"from,omitempty"`
	FromName string `json:"fromName,omitempty"`

	Sources []string `json:"sources,omitempty"`
	Dest    string   `json:"dest"`
	// Policy 是遇到同名文件怎么办：ask、overwrite、skip、rename。
	Policy string `json:"policy"`

	State    string `json:"state"`
	Message  string `json:"message,omitempty"`
	Scanning bool   `json:"scanning,omitempty"`

	FilesTotal   int64  `json:"filesTotal"`
	FilesDone    int64  `json:"filesDone"`
	FilesSkipped int64  `json:"filesSkipped"`
	FilesFailed  int64  `json:"filesFailed"`
	BytesTotal   int64  `json:"bytesTotal"`
	BytesDone    int64  `json:"bytesDone"`
	Speed        int64  `json:"speed"`
	Current      string `json:"current,omitempty"`

	Conflicts     []Conflict `json:"conflicts,omitempty"`
	ConflictCount int64      `json:"conflictCount"`
	Failures      []Failure  `json:"failures,omitempty"`

	Parts     map[string]*PartMeta `json:"parts,omitempty"`
	Decisions map[string]string    `json:"decisions,omitempty"`
	// Renamed 记着"另起名字"时给每个文件挑的新名字，中断后接着传还用同一个。
	Renamed map[string]string `json:"renamed,omitempty"`

	CreatedAt  int64 `json:"createdAt"`
	FinishedAt int64 `json:"finishedAt,omitempty"`

	mu       sync.Mutex
	done     map[string]int64 // 已经传完的：相对路径 → 大小
	doneFile *os.File
	running  bool
	rerun    bool
	stopAs   string
	cancel   context.CancelFunc
	bytes    atomic.Int64 // 这一轮搬了多少字节
	dirty    bool
	active   time.Time // 上传任务最近一次有动静
	rate     rate
	peer     *Peer // 这一轮从哪个来源读；来源就在这个端点上时为 nil
}

// rate 用最近几秒的进度算速度。
type rate struct {
	at    time.Time
	bytes int64
	speed int64
}

func (r *rate) sample(now time.Time, bytes int64) int64 {
	if r.at.IsZero() {
		r.at, r.bytes = now, bytes
		return 0
	}
	if d := now.Sub(r.at); d >= time.Second {
		r.speed = int64(float64(bytes-r.bytes) / d.Seconds())
		if r.speed < 0 {
			r.speed = 0
		}
		r.at, r.bytes = now, bytes
	}
	return r.speed
}

// Options 是打开端点时关于任务的设置。
type Options struct {
	// Log 记文件操作，可为 nil。
	Log *slog.Logger
	// Lost 是连接断开时对用户的说法；空用"到主机的连接中断"。
	Lost string
	// JobsDir 是任务落盘的目录；空表示不落盘。
	JobsDir string
	// Key 是这个端点的标识（资产 ID，本机磁盘是 PeerLocal），Owner 是持有它的文件会话，
	// Name 是端点的名称（记在来源那台机器的日志里）。
	Key, Owner, Name string
	// Adopt 是上一个文件会话留下、现在归这个会话的任务。
	Adopt []string
	// OnBusy 在"有没有不靠浏览器也在跑的任务"变化时调用。
	OnBusy func(bool)
}

// Jobs 是一个端点上的全部任务。
type Jobs struct {
	e   *Endpoint
	opt Options
	log *slog.Logger

	mu     sync.Mutex
	list   []*Job
	busy   bool
	seq    int
	closed bool // 端点已经结束，任务交给下一个文件会话了，不再往盘上写
	wg     sync.WaitGroup
	// settled 在端点结束、任务都停下并且落了盘之后关闭。会话进程等它关了才退出。
	settled chan struct{}
}

func newJobs(e *Endpoint, opt Options) *Jobs {
	js := &Jobs{e: e, opt: opt, log: opt.Log, settled: make(chan struct{})}
	if js.log == nil {
		js.log = slog.New(slog.DiscardHandler)
	}
	if opt.JobsDir != "" {
		os.MkdirAll(opt.JobsDir, 0o700)
	}
	for _, id := range opt.Adopt {
		if j := js.load(id); j != nil {
			js.list = append(js.list, j)
		}
	}
	go js.tick()
	return js
}

// load 接回一个上次留下的任务。没跑完的一律记成"已中断"，等用户点继续。
func (js *Jobs) load(id string) *Job {
	if js.opt.JobsDir == "" || strings.ContainsAny(id, `/\.`) {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(js.opt.JobsDir, id+".json"))
	if err != nil {
		return nil
	}
	j := &Job{}
	if json.Unmarshal(raw, j) != nil || j.ID != id || j.Key != js.opt.Key {
		return nil
	}
	j.Owner = js.opt.Owner
	j.done = map[string]int64{}
	if j.Parts == nil {
		j.Parts = map[string]*PartMeta{}
	}
	if j.Renamed == nil {
		j.Renamed = map[string]string{}
	}
	if j.Decisions == nil {
		j.Decisions = map[string]string{}
	}
	if f, err := os.Open(js.donePath(id)); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			var rec struct {
				R string `json:"r"`
				S int64  `json:"s"`
			}
			if json.Unmarshal(sc.Bytes(), &rec) == nil && rec.R != "" {
				j.done[rec.R] = rec.S
			}
		}
		f.Close()
	}
	switch j.State {
	case StateRunning, StatePaused, StateConflict, StateWaiting, StateInterrupted:
		j.State = StateInterrupted
		j.Message = "上一次的文件会话结束时这个任务还没有完成"
		j.Scanning, j.Speed, j.Current = false, 0, ""
		js.log.Info("接回没完成的任务", "job", j.ID, "name", j.Name, "kind", j.Kind, "done", len(j.done))
	}
	js.save(j)
	return j
}

func (js *Jobs) jobPath(id string) string  { return filepath.Join(js.opt.JobsDir, id+".json") }
func (js *Jobs) donePath(id string) string { return filepath.Join(js.opt.JobsDir, id+".done") }

// save 把任务写到盘上。调用时不能拿着 j.mu。
func (js *Jobs) save(j *Job) {
	js.mu.Lock()
	closed := js.closed
	js.mu.Unlock()
	if js.opt.JobsDir == "" || closed {
		return
	}
	j.mu.Lock()
	j.dirty = false
	if j.State == StateDone || j.State == StateCanceled {
		// 结束了的任务不留在盘上。
		j.mu.Unlock()
		return
	}
	raw, _ := json.Marshal(j)
	j.mu.Unlock()
	tmp := js.jobPath(j.ID) + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		os.Rename(tmp, js.jobPath(j.ID))
	}
}

// forget 删掉任务落盘的文件。
func (js *Jobs) forget(j *Job) {
	j.mu.Lock()
	if j.doneFile != nil {
		j.doneFile.Close()
		j.doneFile = nil
	}
	j.mu.Unlock()
	if js.opt.JobsDir != "" {
		os.Remove(js.jobPath(j.ID))
		os.Remove(js.donePath(j.ID))
	}
}

// markDone 记下一个文件传完了。
func (js *Jobs) markDone(j *Job, rel string, size int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, ok := j.done[rel]; ok {
		return
	}
	j.done[rel] = size
	if js.opt.JobsDir == "" {
		return
	}
	if j.doneFile == nil {
		j.doneFile, _ = os.OpenFile(js.donePath(j.ID), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	}
	if j.doneFile != nil {
		line, _ := json.Marshal(map[string]any{"r": rel, "s": size})
		j.doneFile.Write(append(line, '\n'))
	}
}

// tick 定时把有变化的任务落盘，并更新速度。
func (js *Jobs) tick() {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-js.e.done:
			js.shutdown()
			return
		case <-t.C:
			using := map[string]bool{}
			for _, j := range js.snapshot() {
				j.mu.Lock()
				dirty := j.dirty
				if j.From != "" && (j.running || j.State == StateConflict) {
					using[j.From] = true
				}
				j.mu.Unlock()
				if dirty {
					js.save(j)
				}
			}
			js.e.reapPeers(func(key string) bool { return using[key] })
		}
	}
}

// shutdown 在端点结束时停下所有任务并落盘。没跑完的留在盘上，下一个文件会话接着管。
func (js *Jobs) shutdown() {
	for _, j := range js.snapshot() {
		j.mu.Lock()
		if j.cancel != nil {
			j.cancel()
		}
		j.mu.Unlock()
	}
	// 等正在传的停下来、各自记好写到了哪，再落最后一次盘。
	stopped := make(chan struct{})
	go func() { js.wg.Wait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
	}
	for _, j := range js.snapshot() {
		j.mu.Lock()
		unfinished := j.State != StateDone && j.State != StateCanceled
		j.mu.Unlock()
		if unfinished {
			js.save(j)
		}
	}
	js.mu.Lock()
	js.closed = true
	js.mu.Unlock()
	close(js.settled)
}

func (js *Jobs) snapshot() []*Job {
	js.mu.Lock()
	defer js.mu.Unlock()
	return append([]*Job(nil), js.list...)
}

func (js *Jobs) get(id string) *Job {
	js.mu.Lock()
	defer js.mu.Unlock()
	for _, j := range js.list {
		if j.ID == id {
			return j
		}
	}
	return nil
}

// busyChanged 重新算一遍"有没有自己在跑的任务"，变了就通知。
func (js *Jobs) busyChanged() {
	busy := false
	for _, j := range js.snapshot() {
		j.mu.Lock()
		if j.Kind == "copy" && j.running {
			busy = true
		}
		j.mu.Unlock()
	}
	js.mu.Lock()
	changed := busy != js.busy
	js.busy = busy
	js.mu.Unlock()
	if changed && js.opt.OnBusy != nil {
		js.opt.OnBusy(busy)
	}
}

// Busy 报告有没有不靠浏览器也在跑的任务。有的话文件会话不该被回收。
func (js *Jobs) Busy() bool {
	js.mu.Lock()
	defer js.mu.Unlock()
	return js.busy
}

// view 返回任务此刻的样子，给接口用。
func (j *Job) view() map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	state, bytesDone, filesDone := j.State, j.BytesDone, j.FilesDone
	if j.Kind == "upload" {
		// 上传任务的进度是算出来的：传完的，加上没传完的各自确认写下的长度。
		bytesDone, filesDone = 0, int64(len(j.done))
		for _, s := range j.done {
			bytesDone += s
		}
		for _, p := range j.Parts {
			bytesDone += p.Safe
		}
		if state == StateRunning && time.Since(j.active) > uploadIdle {
			state = StateWaiting
		}
	} else if j.running {
		bytesDone = j.bytes.Load()
	}
	speed := int64(0)
	if state == StateRunning {
		speed = j.rate.sample(time.Now(), bytesDone)
	}
	return map[string]any{
		"id": j.ID, "kind": j.Kind, "name": j.Name, "sources": j.Sources, "dest": j.Dest, "policy": j.Policy,
		"from": j.From, "fromName": j.FromName,
		"state": state, "message": j.Message, "scanning": j.Scanning,
		"filesTotal": j.FilesTotal, "filesDone": filesDone, "filesSkipped": j.FilesSkipped, "filesFailed": j.FilesFailed,
		"bytesTotal": j.BytesTotal, "bytesDone": bytesDone, "speed": speed, "current": j.Current,
		"conflicts": append([]Conflict{}, j.Conflicts...), "conflictCount": j.ConflictCount,
		"failures":  append([]Failure{}, j.Failures...),
		"createdAt": j.CreatedAt, "finishedAt": j.FinishedAt,
	}
}

func validPolicy(p string) bool {
	return p == "ask" || p == "overwrite" || p == "skip" || p == "rename"
}

// create 新建一个任务。copy 任务随即开始跑。
func (js *Jobs) create(in *Job, from string, localOK bool) (*Job, error) {
	if in.Kind != "copy" && in.Kind != "upload" {
		return nil, errBad
	}
	if in.Policy == "" {
		in.Policy = "ask"
	}
	if !validPolicy(in.Policy) || in.Dest == "" {
		return nil, errBad
	}
	dest := js.e.clean(in.Dest)
	fi, err := js.e.sftp.Stat(dest)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, &Error{Status: http.StatusBadRequest, Code: "FILE_NOT_DIR", Message: "目的地不是目录"}
	}
	js.mu.Lock()
	js.seq++
	id := strconv.FormatInt(time.Now().UnixMilli(), 36) + strconv.Itoa(js.seq)
	js.mu.Unlock()
	j := &Job{ID: id, Kind: in.Kind, Name: in.Name, Key: js.opt.Key, Owner: js.opt.Owner, Dest: dest, Policy: in.Policy,
		State: StateRunning, CreatedAt: time.Now().UnixMilli(), Parts: map[string]*PartMeta{}, Decisions: map[string]string{}, Renamed: map[string]string{},
		done: map[string]int64{}, active: time.Now()}
	if in.Kind == "copy" {
		if len(in.Sources) == 0 {
			return nil, errBad
		}
		if in.From != "" {
			// 来源在别的端点上：要先连着它。主进程收到这个错误会去连，然后重发。
			j.From, j.FromName = in.From, in.FromName
			if err := js.needPeer(j, localOK); err != nil {
				return nil, err
			}
		}
		for _, s := range in.Sources {
			if j.From != "" {
				if !strings.HasPrefix(s, "/") {
					return nil, errBad
				}
				j.Sources = append(j.Sources, path.Clean(s))
				continue
			}
			s = js.e.clean(s)
			if dest == s || strings.HasPrefix(dest, strings.TrimSuffix(s, "/")+"/") {
				return nil, &Error{Status: http.StatusBadRequest, Code: "FILE_INTO_ITSELF", Message: "不能把目录复制到它自己里面"}
			}
			j.Sources = append(j.Sources, s)
		}
		if j.Name == "" {
			j.Name = path.Base(j.Sources[0])
			if len(j.Sources) > 1 {
				j.Name += fmt.Sprintf(" 等 %d 项", len(j.Sources))
			}
		}
	} else {
		j.FilesTotal, j.BytesTotal = in.FilesTotal, in.BytesTotal
	}
	js.mu.Lock()
	js.list = append(js.list, j)
	js.mu.Unlock()
	js.save(j)
	if j.Kind == "copy" {
		attrs := []any{"job", j.ID, "sources", strings.Join(j.Sources, " "), "dest", j.Dest, "policy", j.Policy, "from", from}
		if j.From != "" {
			attrs = append(attrs, "source", j.FromName)
			js.peerLog(j).Info("文件被复制到别的机器：任务开始", "job", j.ID, "sources", strings.Join(j.Sources, " "), "to", js.opt.Name, "dest", j.Dest, "from", from)
		}
		js.log.Info("复制任务开始", attrs...)
		js.start(j)
	} else {
		js.log.Info("上传任务开始", "job", j.ID, "name", j.Name, "dest", j.Dest, "files", j.FilesTotal, "bytes", j.BytesTotal, "from", from)
	}
	return j, nil
}

// action 是对任务的一次操作。
type action struct {
	Action string `json:"action"`
	// resolve：对 Rel 这一个（All 为真时对所有等着的，并且之后的也这样）怎么办。
	Choice string `json:"choice"`
	Rel    string `json:"rel"`
	All    bool   `json:"all"`
	// 上传任务由浏览器报数：重新开始时的总数，结束时跳过和失败的。
	FilesTotal   int64     `json:"filesTotal"`
	BytesTotal   int64     `json:"bytesTotal"`
	FilesSkipped int64     `json:"filesSkipped"`
	Failures     []Failure `json:"failures"`
}

func (js *Jobs) act(j *Job, a action, from string, localOK bool) error {
	finished := func(s string) bool { return s == StateDone || s == StateCanceled }
	if a.Action == "resume" || a.Action == "retry" || a.Action == "resolve" {
		// 这几种操作会让复制接着跑：来源在别的端点上时要先连着它。
		j.mu.Lock()
		over := finished(j.State)
		j.mu.Unlock()
		if !over {
			if err := js.needPeer(j, localOK); err != nil {
				return err
			}
		}
	}
	switch a.Action {
	case "pause":
		j.mu.Lock()
		if finished(j.State) || j.State == StateFailed {
			j.mu.Unlock()
			return nil
		}
		j.stopAs = StatePaused
		if j.cancel != nil {
			j.cancel()
		}
		if !j.running {
			j.State = StatePaused
		}
		j.mu.Unlock()
		js.log.Info("任务已暂停", "job", j.ID, "name", j.Name, "from", from)
	case "resume", "retry":
		j.mu.Lock()
		if finished(j.State) {
			j.mu.Unlock()
			return &Error{Status: http.StatusConflict, Code: "FILE_JOB_GONE", Message: "这个任务已经结束"}
		}
		j.Message, j.FinishedAt, j.stopAs = "", 0, ""
		j.Failures, j.FilesFailed = nil, 0
		if j.Kind == "upload" {
			j.State, j.active = StateRunning, time.Now()
			if a.FilesTotal > 0 {
				j.FilesTotal, j.BytesTotal = a.FilesTotal, a.BytesTotal
			}
			j.FilesSkipped = 0
		}
		j.mu.Unlock()
		js.log.Info("任务继续", "job", j.ID, "name", j.Name, "from", from)
		if j.Kind == "copy" {
			js.start(j)
		}
	case "cancel":
		j.mu.Lock()
		if finished(j.State) {
			j.mu.Unlock()
			return nil
		}
		j.stopAs = StateCanceled
		if j.cancel != nil {
			j.cancel()
		}
		running := j.running
		j.mu.Unlock()
		js.log.Info("任务已取消", "job", j.ID, "name", j.Name, "from", from)
		if !running {
			js.finish(j)
		}
	case "resolve":
		if a.Choice != "overwrite" && a.Choice != "skip" && a.Choice != "rename" {
			return errBad
		}
		j.mu.Lock()
		if a.All {
			for _, c := range j.Conflicts {
				j.Decisions[c.Rel] = a.Choice
			}
			j.Policy = a.Choice
			j.Conflicts, j.ConflictCount = nil, 0
		} else {
			keep := j.Conflicts[:0]
			for _, c := range j.Conflicts {
				if c.Rel == a.Rel {
					j.Decisions[c.Rel] = a.Choice
					j.ConflictCount--
				} else {
					keep = append(keep, c)
				}
			}
			j.Conflicts = keep
		}
		j.dirty = true
		j.mu.Unlock()
		js.log.Info("同名文件的处理", "job", j.ID, "choice", a.Choice, "all", a.All, "rel", a.Rel, "from", from)
		if j.Kind == "copy" {
			js.start(j)
		}
	case "finish":
		// 上传任务：浏览器说它这边都送完了。
		if j.Kind != "upload" {
			return errBad
		}
		j.mu.Lock()
		j.stopAs = ""
		j.FilesSkipped = a.FilesSkipped
		j.Failures = a.Failures
		if len(j.Failures) > maxListed {
			j.Failures = j.Failures[:maxListed]
		}
		j.FilesFailed = int64(len(a.Failures))
		j.mu.Unlock()
		js.finish(j)
	default:
		return errBad
	}
	js.save(j)
	return nil
}

// remove 把一个任务从列表里拿掉。还在跑的先取消。
func (js *Jobs) remove(j *Job, from string) {
	js.act(j, action{Action: "cancel"}, from, false)
	js.mu.Lock()
	for i, x := range js.list {
		if x == j {
			js.list = append(js.list[:i], js.list[i+1:]...)
			break
		}
	}
	js.mu.Unlock()
	js.forget(j)
}

// start 开始（或重新开始）跑一个复制任务。已经在跑时，让它跑完这一轮再来一轮。
func (js *Jobs) start(j *Job) {
	j.mu.Lock()
	if j.running {
		j.rerun = true
		j.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	j.running, j.cancel, j.stopAs, j.State = true, cancel, "", StateRunning
	j.mu.Unlock()
	js.busyChanged()
	js.wg.Add(1)
	go func() {
		defer js.wg.Done()
		for {
			js.round(ctx, j)
			j.mu.Lock()
			again := j.rerun && ctx.Err() == nil
			j.rerun = false
			if !again {
				j.running, j.cancel = false, nil
				j.mu.Unlock()
				break
			}
			j.mu.Unlock()
		}
		cancel()
		js.finish(j)
		js.busyChanged()
	}()
}

// finish 在一轮跑完（或被停下）之后定下任务的状态。
func (js *Jobs) finish(j *Job) {
	var orphans []string
	j.mu.Lock()
	j.Scanning, j.Current, j.Speed = false, "", 0
	if j.Kind == "copy" {
		j.BytesDone = j.bytes.Load()
	}
	interrupted := false
	select {
	case <-js.e.done:
		interrupted = true
	default:
	}
	peerLost := j.peer != nil && !j.peer.alive()
	j.peer = nil
	switch {
	case j.stopAs == StateCanceled:
		j.State = StateCanceled
		for p := range j.Parts {
			orphans = append(orphans, p+PartSuffix)
		}
		j.Parts = map[string]*PartMeta{}
	case interrupted:
		j.State, j.Message = StateInterrupted, "到主机的连接中断"
	case peerLost:
		j.State, j.Message = StateInterrupted, "到来源（"+j.FromName+"）的连接中断"
	case j.stopAs == StatePaused:
		j.State = StatePaused
	case len(j.Conflicts) > 0:
		j.State = StateConflict
	case j.FilesFailed > 0:
		j.State = StateFailed
	default:
		j.State = StateDone
	}
	state := j.State
	if state == StateDone || state == StateFailed || state == StateCanceled {
		j.FinishedAt = time.Now().UnixMilli()
	}
	attrs := []any{"job", j.ID, "name", j.Name, "kind", j.Kind, "done", len(j.done), "skipped", j.FilesSkipped, "failed", j.FilesFailed}
	j.mu.Unlock()
	switch state {
	case StateDone:
		js.log.Info("任务完成", attrs...)
	case StateFailed:
		js.log.Warn("任务结束，有文件没有传成", attrs...)
	case StateInterrupted:
		js.log.Warn("任务中断", attrs...)
	}
	// 取消就是不要了：传了一半的也清掉。
	for _, p := range orphans {
		js.e.sftp.Remove(p)
	}
	if state == StateDone || state == StateCanceled {
		js.forget(j)
	} else {
		js.save(j)
	}
}

// ---- 复制 ----

type item struct {
	src, rel string
	size     int64
	mtime    time.Time
	mode     fs.FileMode
	link     bool
}

// round 把任务从头走一遍：扫描来源，已经传完的跳过，没传完的接着传。
func (js *Jobs) round(ctx context.Context, j *Job) {
	j.mu.Lock()
	j.Scanning = true
	j.FilesTotal, j.FilesDone, j.FilesSkipped, j.FilesFailed, j.BytesTotal, j.BytesDone = 0, 0, 0, 0, 0, 0
	j.Failures, j.Conflicts, j.ConflictCount = nil, nil, 0
	j.bytes.Store(0)
	j.rate = rate{}
	sources := append([]string(nil), j.Sources...)
	j.peer = nil
	if j.From != "" {
		if j.peer = js.e.peer(j.From); j.peer == nil {
			// 来源没连着（开始之前检查过，这里是刚好又断了）：算作中断。
			j.Scanning = false
			j.peer = &Peer{Key: j.From, Name: j.FromName, done: closedChan}
			j.mu.Unlock()
			return
		}
	}
	j.mu.Unlock()

	items := make(chan item, 256)
	var wg sync.WaitGroup
	for range Workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range items {
				if ctx.Err() == nil {
					js.copyOne(ctx, j, it)
				}
			}
		}()
	}
	for _, src := range sources {
		js.walk(ctx, j, src, path.Base(src), items)
	}
	j.mu.Lock()
	j.Scanning = false
	j.mu.Unlock()
	close(items)
	wg.Wait()
}

// gone 报告是不是该停手了：任务被停下，或者到主机的连接断了。这时出的错不算文件的失败。
func (js *Jobs) gone(ctx context.Context, j *Job) bool {
	if ctx.Err() != nil {
		return true
	}
	if p := j.peer; p != nil && !p.alive() {
		return true
	}
	select {
	case <-js.e.done:
		return true
	default:
		return false
	}
}

// errShort 表示来源读到的内容比它的大小少。
var errShort = errors.New("来源没有读完整（连接中断，或者文件在复制过程中变小了）")

var closedChan = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// source 返回这一轮从哪读：别的端点，或者就是这个端点。
func (js *Jobs) source(j *Job) *sftp.Client {
	if j.peer != nil {
		return j.peer.sftp
	}
	return js.e.sftp
}

// needPeer 检查任务的来源是不是连着。没连着时返回 FILE_PEER_NEEDED，主进程据此去连。
// 来源是本机磁盘时，发请求的浏览器还得有用本机终端的权限。
func (js *Jobs) needPeer(j *Job, localOK bool) error {
	if j.Kind != "copy" || j.From == "" {
		return nil
	}
	if j.From == PeerLocal && !localOK {
		return &Error{Status: http.StatusForbidden, Code: "LOCAL_SHELL_DISABLED", Message: "这个浏览器不能访问 Agent 所在机器的文件"}
	}
	if js.e.peer(j.From) == nil {
		return &Error{Status: http.StatusConflict, Code: "FILE_PEER_NEEDED", Message: "还没有连上来源", Extra: map[string]any{"peer": j.From}}
	}
	return nil
}

// peerLog 返回记在来源那台机器名下的日志：按机器查日志时，从它那里读走了什么也查得到。
func (js *Jobs) peerLog(j *Job) *slog.Logger {
	id := strings.TrimPrefix(strings.TrimPrefix(j.From, PeerAsset), PeerNode)
	if j.From == PeerLocal {
		id = logx.MachineLocal
	}
	return logx.Machine(js.log, id, j.FromName)
}

func (js *Jobs) fail(ctx context.Context, j *Job, p string, err error) {
	if js.gone(ctx, j) {
		return
	}
	msg := toError(err).Message
	j.mu.Lock()
	j.FilesFailed++
	if len(j.Failures) < maxListed {
		j.Failures = append(j.Failures, Failure{Path: p, Message: msg})
	}
	j.dirty = true
	j.mu.Unlock()
	js.log.Warn("复制失败", "job", j.ID, "path", p, "err", msg)
}

// walk 扫描一个来源：目录在目的端建好再往里走，文件和链接交给传输的那几个协程。
func (js *Jobs) walk(ctx context.Context, j *Job, src, rel string, items chan<- item) {
	if js.gone(ctx, j) {
		return
	}
	c, from := js.e.sftp, js.source(j)
	fi, err := from.Lstat(src)
	if err != nil {
		js.fail(ctx, j, src, err)
		return
	}
	emit := func(it item) {
		j.mu.Lock()
		j.FilesTotal++
		j.BytesTotal += it.size
		j.mu.Unlock()
		select {
		case items <- it:
		case <-ctx.Done():
		}
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		// 软链接不跟进，在目的端重建。
		emit(item{src: src, rel: rel, link: true, mtime: fi.ModTime()})
	case fi.IsDir():
		dst := path.Join(j.Dest, rel)
		if dfi, err := c.Lstat(dst); err == nil {
			if !dfi.IsDir() {
				js.fail(ctx, j, src, errors.New("目的地有一个同名的文件，放不下这个目录"))
				return
			}
		} else if err := c.Mkdir(dst); err != nil {
			js.fail(ctx, j, src, err)
			return
		} else {
			c.Chmod(dst, fi.Mode().Perm())
		}
		infos, err := from.ReadDir(src)
		if err != nil {
			js.fail(ctx, j, src, err)
			return
		}
		for _, child := range infos {
			js.walk(ctx, j, path.Join(src, child.Name()), path.Join(rel, child.Name()), items)
		}
	case fi.Mode().IsRegular():
		emit(item{src: src, rel: rel, size: fi.Size(), mtime: fi.ModTime(), mode: fi.Mode().Perm()})
	default:
		// 设备、管道这类特殊文件不复制。
		j.mu.Lock()
		j.FilesSkipped++
		j.mu.Unlock()
	}
}

// freeName 给 dst 找一个还没被占用的名字：a.txt → a (1).txt。
func (e *Endpoint) freeName(dst string) string {
	dir, base := path.Split(dst)
	ext := path.Ext(base)
	if ext == base { // 像 .bashrc 这样的
		ext = ""
	}
	stem := strings.TrimSuffix(base, ext)
	for i := 1; i < 10000; i++ {
		cand := dir + stem + " (" + strconv.Itoa(i) + ")" + ext
		_, err1 := e.sftp.Lstat(cand)
		_, err2 := e.sftp.Lstat(cand + PartSuffix)
		if err1 != nil && err2 != nil {
			return cand
		}
	}
	return dst
}

// ctxReader 让一次读取能被取消，并且数着读了多少。
type ctxReader struct {
	ctx context.Context
	r   io.Reader
	n   *atomic.Int64
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func (js *Jobs) copyOne(ctx context.Context, j *Job, it item) {
	c, from := js.e.sftp, js.source(j)
	j.mu.Lock()
	if size, ok := j.done[it.rel]; ok {
		// 之前已经传完的。
		j.FilesDone++
		j.rate.bytes += size
		j.mu.Unlock()
		j.bytes.Add(size)
		return
	}
	decision := j.Decisions[it.rel]
	if decision == "" {
		decision = j.Policy
	}
	renamed := j.Renamed[it.rel]
	j.Current = it.rel
	j.mu.Unlock()

	dst := path.Join(j.Dest, it.rel)
	if dst == it.src && j.From == "" {
		// 复制到原地：另起一个名字。
		decision = "rename"
	}
	if renamed != "" {
		// 上次已经挑好了新名字，传到一半断了：接着往那个名字传。
		dst = renamed
	} else if dfi, err := c.Lstat(dst); err == nil {
		if dfi.IsDir() {
			js.fail(ctx, j, it.src, errors.New("目的地有一个同名的目录"))
			return
		}
		switch decision {
		case "overwrite":
		case "skip":
			j.mu.Lock()
			j.FilesSkipped++
			j.mu.Unlock()
			js.log.Info("跳过同名文件", "job", j.ID, "path", dst)
			return
		case "rename":
			dst = js.e.freeName(dst)
			j.mu.Lock()
			j.Renamed[it.rel] = dst
			j.dirty = true
			j.mu.Unlock()
		default:
			j.mu.Lock()
			j.ConflictCount++
			if len(j.Conflicts) < maxListed {
				j.Conflicts = append(j.Conflicts, Conflict{Rel: it.rel, Dst: dst, SrcSize: it.size, SrcMTime: it.mtime.UnixMilli(),
					DstSize: dfi.Size(), DstMTime: dfi.ModTime().UnixMilli()})
			}
			j.mu.Unlock()
			return
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		js.fail(ctx, j, it.src, err)
		return
	}

	began := time.Now()
	if it.link {
		target, err := from.ReadLink(it.src)
		if err == nil {
			c.Remove(dst)
			err = c.Symlink(target, dst)
		}
		if err != nil {
			js.fail(ctx, j, it.src, err)
			return
		}
		js.markDone(j, it.rel, 0)
		j.mu.Lock()
		j.FilesDone++
		j.mu.Unlock()
		js.log.Info("复制完成", "job", j.ID, "path", it.src, "to", dst, "link", target)
		if j.From != "" {
			js.peerLog(j).Info("文件被复制到别的机器", "job", j.ID, "path", it.src, "to", js.opt.Name, "dest", dst, "link", target)
		}
		return
	}

	// 接着上次的传：来源没变，就从确认写下的长度开始。
	part := dst + PartSuffix
	offset := int64(0)
	mtime := it.mtime.UnixMilli()
	j.mu.Lock()
	if pm := j.Parts[dst]; pm != nil && pm.Size == it.size && pm.MTime == mtime {
		offset = pm.Safe
	}
	j.mu.Unlock()
	if offset > 0 {
		if pfi, err := c.Lstat(part); err != nil || pfi.Size() < offset {
			offset = 0
		}
	}
	pm := &PartMeta{Size: it.size, MTime: mtime, Safe: offset}
	j.mu.Lock()
	j.Parts[dst] = pm
	j.dirty = true
	j.mu.Unlock()

	err := func() error {
		in, err := from.Open(it.src)
		if err != nil {
			return err
		}
		defer in.Close()
		if _, err := in.Seek(offset, io.SeekStart); err != nil {
			return err
		}
		flags := os.O_WRONLY | os.O_CREATE
		if offset == 0 {
			flags |= os.O_TRUNC
		}
		out, err := c.OpenFile(part, flags)
		if err != nil {
			return err
		}
		if _, err := out.Seek(offset, io.SeekStart); err != nil {
			out.Close()
			return err
		}
		j.bytes.Add(offset)
		j.mu.Lock()
		j.rate.bytes += offset // 接着传的那一截不算进速度
		j.mu.Unlock()
		// 读的一头攒大块再取，写的一头一段一段地确认。
		rd := ctxReader{ctx: ctx, r: bufio.NewReaderSize(in, 1<<20), n: &j.bytes}
		for {
			n, err := out.ReadFrom(io.LimitReader(rd, segment))
			if err != nil {
				// 这一段没有全部确认写下（写是并发发出去的，返回的长度在出错时不可靠，
				// 中间还可能有空洞）：续传的位置留在这一段的开头。
				out.Close()
				return err
			}
			j.mu.Lock()
			pm.Safe += n
			j.dirty = true
			j.mu.Unlock()
			if n < segment {
				break
			}
		}
		if err := out.Close(); err != nil {
			return err
		}
		j.mu.Lock()
		got := pm.Safe
		j.mu.Unlock()
		if got != it.size {
			// 读到的没有扫描时看到的那么多。连接断开时读的一头不一定报错，可能只是
			// 提前说"读完了"：绝不能把这样的文件当成传完了。
			return errShort
		}
		return nil
	}()
	if errors.Is(err, errShort) {
		// 多半是来源的连接刚断：等它被认出来，这样算作中断而不是这个文件的失败。
		var peerDone <-chan struct{}
		if j.peer != nil {
			peerDone = j.peer.done
		}
		select {
		case <-peerDone:
		case <-js.e.done:
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}
	if err != nil {
		js.fail(ctx, j, it.src, err)
		return
	}
	if err := js.e.Rename(part, dst, true); err != nil {
		js.fail(ctx, j, it.src, err)
		return
	}
	c.Chmod(dst, it.mode)
	c.Chtimes(dst, it.mtime, it.mtime)
	j.mu.Lock()
	delete(j.Parts, dst)
	j.FilesDone++
	j.dirty = true
	j.mu.Unlock()
	js.markDone(j, it.rel, it.size)
	attrs := []any{"job", j.ID, "path", it.src, "to", dst, "size", it.size, "resumedFrom", offset, "took", time.Since(began)}
	if j.From != "" {
		attrs = append(attrs, "source", j.FromName)
		js.peerLog(j).Info("文件被复制到别的机器", "job", j.ID, "path", it.src, "to", js.opt.Name, "dest", dst, "size", it.size)
	}
	js.log.Info("复制完成", attrs...)
}

// ---- 上传任务的记账 ----

// uploadJob 找到一次上传请求指的那个任务。
func (js *Jobs) uploadJob(id string) (*Job, error) {
	j := js.get(id)
	if j == nil || j.Kind != "upload" {
		return nil, &Error{Status: http.StatusConflict, Code: "FILE_JOB_GONE", Message: "这个上传任务已经不在了"}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.State == StateCanceled || j.State == StateDone {
		return nil, &Error{Status: http.StatusConflict, Code: "FILE_JOB_GONE", Message: "这个上传任务已经结束"}
	}
	j.active = time.Now()
	return j, nil
}

// rel 返回 p 相对于任务目的目录的路径。
func (j *Job) relOf(p string) string {
	return strings.TrimPrefix(strings.TrimPrefix(p, j.Dest), "/")
}

// ---- HTTP ----

func (js *Jobs) routes(h func(pattern string, fn func(w http.ResponseWriter, r *http.Request) error)) {
	from := func(r *http.Request) string { return r.Header.Get("X-WebSSH-From") }
	// 主进程替发请求的浏览器说明：它能不能访问 Agent 所在机器的文件。
	localOK := func(r *http.Request) bool { return r.Header.Get("X-WebSSH-Local") == "1" }
	find := func(r *http.Request) (*Job, error) {
		if j := js.get(r.PathValue("job")); j != nil {
			return j, nil
		}
		return nil, &Error{Status: http.StatusNotFound, Code: "FILE_JOB_GONE", Message: "没有这个任务"}
	}
	h("GET /jobs", func(w http.ResponseWriter, r *http.Request) error {
		out := []map[string]any{}
		for _, j := range js.snapshot() {
			out = append(out, j.view())
		}
		return writeJSON(w, map[string]any{"jobs": out})
	})
	h("POST /jobs", func(w http.ResponseWriter, r *http.Request) error {
		in := &Job{}
		if err := json.NewDecoder(r.Body).Decode(in); err != nil {
			return errBad
		}
		j, err := js.create(in, from(r), localOK(r))
		if err != nil {
			return err
		}
		return writeJSON(w, map[string]any{"job": j.view()})
	})
	h("PATCH /jobs/{job}", func(w http.ResponseWriter, r *http.Request) error {
		j, err := find(r)
		if err != nil {
			return err
		}
		var a action
		if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
			return errBad
		}
		if err := js.act(j, a, from(r), localOK(r)); err != nil {
			return err
		}
		return writeJSON(w, map[string]any{"job": j.view()})
	})
	h("DELETE /jobs/{job}", func(w http.ResponseWriter, r *http.Request) error {
		j, err := find(r)
		if err != nil {
			return err
		}
		js.remove(j, from(r))
		return writeJSON(w, map[string]any{"ok": true})
	})
}
