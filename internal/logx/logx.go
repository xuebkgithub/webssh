// Package logx 是 Agent 的统一日志：每条日志写进文件（按大小轮转），最近的一段
// 同时留在内存里供界面读取。约定见 docs/日志与会话持久化方案.md 第 5 节。
package logx

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultMaxSize 是单个日志文件的上限，超过就轮转。
	DefaultMaxSize = 5 << 20
	// DefaultKeep 是保留的旧文件数量。
	DefaultKeep = 3
	// DefaultRing 是内存里保留的条数。
	DefaultRing = 5000
	// MaxBatch 是一次读取最多返回的条数。
	MaxBatch = 1000

	componentKey     = "component"
	defaultComponent = "agent"
)

// Entry 是一条日志。Msg 已经带上了附加的键值。
type Entry struct {
	Seq       int64     `json:"seq"`
	Time      time.Time `json:"time"`
	Level     string    `json:"level"` // debug / info / warn / error
	Component string    `json:"component"`
	Msg       string    `json:"msg"`
}

// Store 保存日志。零值不可用，用 Open 创建。
type Store struct {
	// MaxSize 和 Keep 控制文件轮转，在写第一条之前设置。
	MaxSize int64
	Keep    int
	// Tap 不为 nil 时，每条 Info 及以上的日志都交给它一份。会话进程用它把日志转给主进程。
	// 它在持锁时被调用，不能阻塞，也不能再写日志。
	Tap func(Entry)

	path    string
	console io.Writer
	verbose atomic.Bool

	mu    sync.Mutex
	file  *os.File
	size  int64
	ring  []Entry
	start int // 环里最旧一条的位置
	count int
	seq   int64
}

// Open 创建日志存储。path 为空时不写文件；console 不为 nil 时把 Info 及以上的日志
// 同时写给它（交互运行时的标准错误）。
func Open(path string, console io.Writer) (*Store, error) {
	s := &Store{MaxSize: DefaultMaxSize, Keep: DefaultKeep, path: path, console: console, ring: make([]Entry, DefaultRing)}
	if path == "" {
		return s, nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err == nil {
		s.size = fi.Size()
	}
	s.file = f
	return s, nil
}

// Path 返回日志文件的路径，不写文件时为空。
func (s *Store) Path() string { return s.path }

// Logger 返回写入这个存储的 slog.Logger。
func (s *Store) Logger() *slog.Logger { return slog.New(&handler{store: s}) }

// Component 返回带模块名的 Logger。
func Component(l *slog.Logger, name string) *slog.Logger { return l.With(componentKey, name) }

// SetVerbose 决定 Debug 级别的日志是否也留在内存里（界面上的“详细日志”）。
// 文件里始终记录全部级别。
func (s *Store) SetVerbose(on bool) { s.verbose.Store(on) }

// Verbose 返回详细日志是否打开。
func (s *Store) Verbose() bool { return s.verbose.Load() }

// Close 关闭日志文件。之后的日志只留在内存里。
func (s *Store) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
}

// Add 写入一条日志。其他进程交来的日志也走这里。
func (s *Store) Add(t time.Time, level slog.Level, component, msg string) {
	if component == "" {
		component = defaultComponent
	}
	name := levelName(level)
	line := t.Format("2006-01-02T15:04:05.000Z07:00") + " " + strings.ToUpper(name) + " [" + component + "] " + msg + "\n"

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file != nil {
		if s.size+int64(len(line)) > s.MaxSize && s.size > 0 {
			s.rotateLocked()
		}
		if s.file != nil {
			n, _ := s.file.WriteString(line)
			s.size += int64(n)
		}
	}
	if s.console != nil && level >= slog.LevelInfo {
		io.WriteString(s.console, line)
	}
	if level < slog.LevelInfo && !s.verbose.Load() {
		return
	}
	s.seq++
	e := Entry{Seq: s.seq, Time: t, Level: name, Component: component, Msg: msg}
	if s.Tap != nil && level >= slog.LevelInfo {
		s.Tap(e)
	}
	if s.count < len(s.ring) {
		s.ring[(s.start+s.count)%len(s.ring)] = e
		s.count++
	} else {
		s.ring[s.start] = e
		s.start = (s.start + 1) % len(s.ring)
	}
}

// rotateLocked 把当前文件改名为 .1，旧的依次后移，最老的删除。
func (s *Store) rotateLocked() {
	s.file.Close()
	s.file = nil
	if s.Keep <= 0 {
		os.Remove(s.path)
	} else {
		os.Remove(s.path + "." + strconv.Itoa(s.Keep))
		for i := s.Keep - 1; i >= 1; i-- {
			os.Rename(s.path+"."+strconv.Itoa(i), s.path+"."+strconv.Itoa(i+1))
		}
		os.Rename(s.path, s.path+".1")
	}
	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return // 写不了文件时日志仍然留在内存里
	}
	s.file, s.size = f, 0
}

// Since 返回序号大于 after 的日志，按时间顺序。minLevel 和 component 为空表示不筛选。
// 条数超过 MaxBatch 时只返回最新的那些。last 是当前最大的序号，下次读取用它作 after。
func (s *Store) Since(after int64, minLevel, component string) (entries []Entry, last int64) {
	min := levelRank(minLevel)
	s.mu.Lock()
	defer s.mu.Unlock()
	entries = []Entry{}
	for i := 0; i < s.count; i++ {
		e := s.ring[(s.start+i)%len(s.ring)]
		if e.Seq <= after || levelRank(e.Level) < min || (component != "" && e.Component != component) {
			continue
		}
		entries = append(entries, e)
	}
	if len(entries) > MaxBatch {
		entries = entries[len(entries)-MaxBatch:]
	}
	return entries, s.seq
}

// ParseLevel 把 Entry.Level 的写法还原成 slog 的级别。
func ParseLevel(name string) slog.Level {
	switch name {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	}
	return slog.LevelInfo
}

func levelName(l slog.Level) string {
	switch {
	case l < slog.LevelInfo:
		return "debug"
	case l < slog.LevelWarn:
		return "info"
	case l < slog.LevelError:
		return "warn"
	}
	return "error"
}

func levelRank(name string) int {
	switch name {
	case "info":
		return 1
	case "warn":
		return 2
	case "error":
		return 3
	}
	return 0
}

// handler 把 slog 的记录转成 Store 的一条日志。名为 component 的键是模块名，
// 其余键值接在内容后面。
type handler struct {
	store     *Store
	component string
	attrs     string // 已格式化的 " k=v k=v"
	prefix    string // WithGroup 累积的键前缀
}

func (h *handler) Enabled(context.Context, slog.Level) bool { return true }

func (h *handler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Message)
	b.WriteString(h.attrs)
	component := h.component
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == componentKey && h.prefix == "" {
			component = a.Value.String()
			return true
		}
		appendAttr(&b, h.prefix, a)
		return true
	})
	t := r.Time
	if t.IsZero() {
		t = time.Now()
	}
	h.store.Add(t, r.Level, component, b.String())
	return nil
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := *h
	var b strings.Builder
	b.WriteString(h.attrs)
	for _, a := range attrs {
		if a.Key == componentKey && h.prefix == "" {
			next.component = a.Value.String()
			continue
		}
		appendAttr(&b, h.prefix, a)
	}
	next.attrs = b.String()
	return &next
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	next := *h
	next.prefix = h.prefix + name + "."
	return &next
}

func appendAttr(b *strings.Builder, prefix string, a slog.Attr) {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		p := prefix
		if a.Key != "" {
			p += a.Key + "."
		}
		for _, g := range v.Group() {
			appendAttr(b, p, g)
		}
		return
	}
	if a.Key == "" {
		return
	}
	var text string
	switch v.Kind() {
	case slog.KindString:
		text = v.String()
	case slog.KindDuration:
		text = v.Duration().Round(time.Millisecond).String()
	case slog.KindTime:
		text = v.Time().Format(time.RFC3339)
	default:
		text = fmt.Sprint(v.Any())
	}
	if text == "" || strings.ContainsAny(text, " \t\n\"=") {
		text = strconv.Quote(text)
	}
	b.WriteByte(' ')
	b.WriteString(prefix)
	b.WriteString(a.Key)
	b.WriteByte('=')
	b.WriteString(text)
}
