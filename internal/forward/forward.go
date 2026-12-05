// Package forward 实现端口转发：在本机监听一个端口，把进来的连接经出口节点送到
// 它所在网络里的目标。方案见 docs/端口转发与保险库中转方案.md 第 4 节。
//
// 这个包只管监听和搬运数据。哪些转发该在本机运行、目标是什么，由调用方（webapi）
// 从保险库里的资产算出来。
package forward

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// 转发的种类，和资产的 kind 相同。
const (
	KindTCP    = "tcp"
	KindUDP    = "udp"
	KindSOCKS5 = "socks5"
)

// 状态。
const (
	StateListening = "listening"
	StateError     = "error"
)

var (
	// ErrPortInUse 表示要监听的端口已经被占用。
	ErrPortInUse = errors.New("forward: 端口已被占用")
	// ErrPortDenied 表示没有权限监听这个端口。
	ErrPortDenied = errors.New("forward: 没有权限监听这个端口")
)

// PacketConn 是一条收发数据报的连接：经出口节点的 UDP 通道，或本机直接开的 UDP 套接字。
type PacketConn interface {
	ReadPacket(buf []byte) (int, error)
	WritePacket(b []byte) error
	Close() error
}

// Spec 是一条要运行的转发。两条 Spec 相等时不需要重启。
type Spec struct {
	ID       string // 资产 ID
	Name     string
	Kind     string
	Target   string // host:port；SOCKS5 为空
	ExitNode string
	Port     int  // 本机监听的端口
	LAN      bool // 绑 0.0.0.0，否则绑 127.0.0.1
	// SOCKS5 的用户名和密码，都不为空时要求客户端认证。
	Username, Password string
}

// Addr 返回监听的地址。
func (s Spec) Addr() string {
	host := "127.0.0.1"
	if s.LAN {
		host = "0.0.0.0"
	}
	return net.JoinHostPort(host, strconv.Itoa(s.Port))
}

// Status 是一条运行中的转发此刻的情况。
type Status struct {
	ID        string    `json:"id"`
	State     string    `json:"state"`
	Kind      string    `json:"kind"`
	Listen    string    `json:"listen"`
	Port      int       `json:"port"`
	LAN       bool      `json:"lan"`
	ExitNode  string    `json:"exitNode"`
	Conns     int       `json:"conns"`     // 当前的连接数（UDP 是来源地址数）
	Total     int64     `json:"total"`     // 累计
	BytesUp   int64     `json:"bytesUp"`   // 本机 → 目标
	BytesDown int64     `json:"bytesDown"` // 目标 → 本机
	Since     time.Time `json:"since"`     // 开始监听的时间
	LastError string    `json:"lastError"` // 最近一次失败的原因
	LastErrAt time.Time `json:"lastErrorAt"`
	// Ready 表示最近一次经出口节点的拨号成功了；刚启动还没试过时为假。
	Ready bool `json:"ready"`
}

// Manager 管理本机运行中的转发。
type Manager struct {
	// DialTCP 经出口节点（或本机直接）连到 addr。
	DialTCP func(ctx context.Context, spec Spec, addr string) (net.Conn, error)
	// DialUDP 经出口节点（或本机直接）往 addr 收发数据报。
	DialUDP func(ctx context.Context, spec Spec, addr string) (PacketConn, error)
	// Probe 在转发启动后调用一次，用来提前建好到出口节点的隧道；返回的错误记进状态。可为 nil。
	Probe func(ctx context.Context, spec Spec) error
	// Describe 把拨号的错误写成给人看的原因。为 nil 时用 err.Error()。
	Describe func(err error) string
	// LogFor 返回记某一条转发的日志用的 Logger。为 nil 时不记。
	LogFor func(spec Spec) *slog.Logger

	mu      sync.Mutex
	running map[string]*runner
}

type runner struct {
	spec   Spec
	m      *Manager
	log    *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc
	ln     net.Listener   // TCP、SOCKS5
	pc     net.PacketConn // UDP
	since  time.Time
	wg     sync.WaitGroup

	conns     atomic.Int32
	total     atomic.Int64
	up, down  atomic.Int64
	ready     atomic.Bool
	mu        sync.Mutex
	open      map[io.Closer]struct{}
	lastErr   string
	lastErrAt time.Time
}

func (m *Manager) logFor(spec Spec) *slog.Logger {
	if m.LogFor != nil {
		if l := m.LogFor(spec); l != nil {
			return l
		}
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func (m *Manager) describe(err error) string {
	if m.Describe != nil {
		return m.Describe(err)
	}
	return err.Error()
}

// listenError 把绑端口的错误归成"被占用"和"没有权限"两类。
func listenError(err error) error {
	switch {
	case errors.Is(err, syscall.EADDRINUSE):
		return ErrPortInUse
	case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EACCES):
		return ErrPortDenied
	}
	// Windows 上的错误码不在 syscall 的这两个常量里。
	if isWindowsAddrInUse(err) {
		return ErrPortInUse
	}
	return err
}

// Start 启动一条转发。同一个 ID 已经在运行时先停掉旧的。绑不上端口时返回错误，不换端口。
func (m *Manager) Start(spec Spec) error {
	if spec.Port < 1 || spec.Port > 65535 {
		return fmt.Errorf("forward: 端口 %d 无效", spec.Port)
	}
	m.Stop(spec.ID)
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{spec: spec, m: m, log: m.logFor(spec), ctx: ctx, cancel: cancel, since: time.Now(), open: map[io.Closer]struct{}{}}
	var err error
	if spec.Kind == KindUDP {
		r.pc, err = net.ListenPacket("udp", spec.Addr())
	} else {
		r.ln, err = net.Listen("tcp", spec.Addr())
	}
	if err != nil {
		cancel()
		err = listenError(err)
		r.log.Warn("端口转发启动失败：绑不上端口", "listen", spec.Addr(), "err", err)
		return err
	}
	m.mu.Lock()
	if m.running == nil {
		m.running = map[string]*runner{}
	}
	m.running[spec.ID] = r
	m.mu.Unlock()
	level := slog.LevelInfo
	if spec.LAN {
		level = slog.LevelWarn // 开给局域网的要显眼
	}
	r.log.Log(ctx, level, "端口转发已启动", "kind", spec.Kind, "listen", spec.Addr(), "target", spec.Target, "exit", spec.ExitNode, "lan", spec.LAN)

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		switch spec.Kind {
		case KindUDP:
			r.serveUDP()
		default:
			r.serveTCP()
		}
	}()
	if m.Probe != nil {
		go func() {
			pctx, cancel := context.WithTimeout(ctx, 25*time.Second)
			defer cancel()
			if err := m.Probe(pctx, spec); err != nil && ctx.Err() == nil {
				r.fail(err)
				return
			}
			r.ready.Store(true)
		}()
	}
	return nil
}

// Stop 停止一条转发，断开它上面所有的连接。没有在运行时什么都不做。
func (m *Manager) Stop(id string) bool {
	m.mu.Lock()
	r := m.running[id]
	delete(m.running, id)
	m.mu.Unlock()
	if r == nil {
		return false
	}
	r.stop()
	r.log.Info("端口转发已停止", "listen", r.spec.Addr(), "connections", r.total.Load(), "up", r.up.Load(), "down", r.down.Load())
	return true
}

// Close 停止所有转发。
func (m *Manager) Close() {
	m.mu.Lock()
	all := m.running
	m.running = nil
	m.mu.Unlock()
	for _, r := range all {
		r.stop()
	}
}

// Spec 返回一条运行中的转发的设置。
func (m *Manager) Spec(id string) (Spec, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.running[id]; r != nil {
		return r.spec, true
	}
	return Spec{}, false
}

// Running 返回运行中的转发的 ID。
func (m *Manager) Running() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]string, 0, len(m.running))
	for id := range m.running {
		ids = append(ids, id)
	}
	return ids
}

// Count 返回运行中的转发的条数。
func (m *Manager) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.running)
}

// Status 返回一条运行中的转发的情况。
func (m *Manager) Status(id string) (Status, bool) {
	m.mu.Lock()
	r := m.running[id]
	m.mu.Unlock()
	if r == nil {
		return Status{}, false
	}
	return r.status(), true
}

func (r *runner) status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := Status{
		ID: r.spec.ID, State: StateListening, Kind: r.spec.Kind, Listen: r.spec.Addr(), Port: r.spec.Port, LAN: r.spec.LAN,
		ExitNode: r.spec.ExitNode, Conns: int(r.conns.Load()), Total: r.total.Load(), BytesUp: r.up.Load(), BytesDown: r.down.Load(),
		Since: r.since, LastError: r.lastErr, LastErrAt: r.lastErrAt, Ready: r.ready.Load(),
	}
	return st
}

func (r *runner) stop() {
	r.cancel()
	if r.ln != nil {
		r.ln.Close()
	}
	if r.pc != nil {
		r.pc.Close()
	}
	r.mu.Lock()
	for c := range r.open {
		c.Close()
	}
	r.mu.Unlock()
	r.wg.Wait()
}

// track 记住一条打开的连接，停止转发时一并关掉。转发已经停了时返回 false。
func (r *runner) track(c io.Closer) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		return false
	}
	r.open[c] = struct{}{}
	return true
}

func (r *runner) untrack(c io.Closer) {
	r.mu.Lock()
	delete(r.open, c)
	r.mu.Unlock()
}

// fail 记下一次失败。同样的原因 30 秒内只记一条日志，免得目标不通时刷屏。
func (r *runner) fail(err error) {
	msg := r.m.describe(err)
	r.ready.Store(false)
	r.mu.Lock()
	repeat := msg == r.lastErr && time.Since(r.lastErrAt) < 30*time.Second
	if !repeat {
		r.lastErrAt = time.Now()
	}
	r.lastErr = msg
	r.mu.Unlock()
	if !repeat {
		r.log.Warn("端口转发的连接没有建成", "listen", r.spec.Addr(), "target", r.spec.Target, "reason", msg)
	}
}

func (r *runner) ok() {
	if r.ready.Swap(true) {
		return
	}
	r.mu.Lock()
	had := r.lastErr != ""
	r.lastErr, r.lastErrAt = "", time.Time{}
	r.mu.Unlock()
	if had {
		r.log.Info("端口转发恢复正常", "listen", r.spec.Addr())
	}
}

func (r *runner) serveTCP() {
	for {
		c, err := r.ln.Accept()
		if err != nil {
			if r.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			r.handleTCP(c)
		}()
	}
}

func (r *runner) handleTCP(c net.Conn) {
	defer c.Close()
	if !r.track(c) {
		return
	}
	defer r.untrack(c)
	r.conns.Add(1)
	defer r.conns.Add(-1)
	r.total.Add(1)

	target := r.spec.Target
	var reply func(ok bool)
	if r.spec.Kind == KindSOCKS5 {
		var err error
		c.SetDeadline(time.Now().Add(30 * time.Second))
		target, reply, err = socksHandshake(c, r.spec.Username, r.spec.Password)
		if err != nil {
			r.log.Debug("SOCKS5 握手失败", "from", c.RemoteAddr().String(), "err", err)
			return
		}
		c.SetDeadline(time.Time{})
	}
	ctx, cancel := context.WithTimeout(r.ctx, 30*time.Second)
	up, err := r.m.DialTCP(ctx, r.spec, target)
	cancel()
	if err != nil {
		if reply != nil {
			reply(false)
		}
		if r.ctx.Err() == nil {
			r.fail(err)
		}
		return
	}
	defer up.Close()
	if !r.track(up) {
		return
	}
	defer r.untrack(up)
	r.ok()
	if reply != nil {
		reply(true)
	}
	r.log.Debug("端口转发的连接已建立", "from", c.RemoteAddr().String(), "target", target)
	// 一个方向读到头时只关对面的写方向，让另一个方向把剩下的送完；30 秒还没完就一起关。
	done := make(chan struct{}, 2)
	half := func(dst, src net.Conn, n *atomic.Int64) {
		r.copy(dst, src, n)
		if cw, ok := dst.(interface{ CloseWrite() error }); !ok || cw.CloseWrite() != nil {
			dst.Close()
		}
		done <- struct{}{}
	}
	go half(up, c, &r.up)
	go half(c, up, &r.down)
	<-done
	select {
	case <-done:
	case <-time.After(30 * time.Second):
	case <-r.ctx.Done():
	}
	c.Close()
	up.Close()
}

func (r *runner) copy(dst io.Writer, src io.Reader, n *atomic.Int64) {
	buf := make([]byte, 32<<10)
	for {
		nr, err := src.Read(buf)
		if nr > 0 {
			if _, werr := dst.Write(buf[:nr]); werr != nil {
				return
			}
			n.Add(int64(nr))
		}
		if err != nil {
			return
		}
	}
}

// isRefused 报告错误是不是对端回的"连接被拒绝"（UDP 上是端口不可达）。
func isRefused(err error) bool {
	return err != nil && errors.Is(err, syscall.ECONNREFUSED)
}
