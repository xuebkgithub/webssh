// Package session 保持终端会话：SSH 连接留在 Agent 进程里，浏览器通过
// 订阅附着上来，断开后可以重新附着并重放最近的输出。
package session

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/xuebkgithub/webssh/internal/logx"
)

// 默认参数，见 docs/接口与协议.md 第 4 节。
const (
	DefaultRingSize   = 2 << 20    // 每会话保留的输出
	DefaultFlowWindow = 1 << 20    // 未确认输出的上限
	ChunkSize         = 32<<10 - 1 // 加上 1 字节帧类型后不超过 32 KiB
	subscriberQueue   = 256
)

// ErrGone 表示会话不存在或已被回收。
var ErrGone = errors.New("session: 会话不存在")

// Terminal 是会话背后的终端，通常是一个 SSH shell。
type Terminal interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Resize(cols, rows int) error
	Wait() (int, error)
	Close()
}

// Meta 是创建会话时给定的描述信息。
type Meta struct {
	AssetID string `json:"assetId"`
	Title   string `json:"title"`
	Path    string `json:"path"` // "direct" 或出口节点 ID
	// PathName 是出口节点的名称，直连时为空。
	PathName string `json:"pathName,omitempty"`
	// Transport 是经出口节点时 Agent 之间的传输方式："tailscale" 或 "relay"，直连时为空。
	Transport string `json:"transport,omitempty"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
	// Kind 是终端的种类：空是 SSH 资产，"local" 是本机终端，"remote" 是另一台 Agent 的终端
	// （这时 Path 是那台 Agent 的节点 ID），"peer" 是接入着另一台 Agent 上正在运行的会话
	// （Path 是那台 Agent，Peer 是它那边的会话 ID）。
	Kind string `json:"kind,omitempty"`
	// Node 只用于文件会话：打开的是另一台 Agent 的磁盘时，是那台 Agent 的节点 ID
	// （Path 也是它）。
	Node string `json:"node,omitempty"`
	// Peer 不为空表示这个会话是接入着另一台 Agent（Path）上正在运行的会话，Peer 是它在那边的
	// 会话 ID。种类为 "peer" 的会话都有；种类为 "remote" 的，对方版本够新时也有（终端是对方
	// 的一个本机终端会话，由本机打开并接入），没有的是旧方式（对方的代理进程持有终端）。
	Peer string `json:"peer,omitempty"`
	// Opener 不为空表示这个本机终端会话是另一台 Agent 经隧道打开的，值是它自报的标识
	// （登记过的是节点 ID）。
	Opener string `json:"opener,omitempty"`
	// By 是谁打开的：空是浏览器，"cli" 是命令行（ls、cp）。命令行打开的不给浏览器看。
	By string `json:"by,omitempty"`
}

// Machine 返回这个会话操作的是哪台机器，日志按它归类：SSH 会话是资产，远程终端是
// 那台 Agent（节点 ID），本机终端是 logx.MachineLocal。
func (m Meta) Machine() (id, name string) {
	switch {
	case m.Kind == "remote" || m.Kind == "peer" || m.Node != "":
		return m.Path, m.PathName
	case m.Kind == "local" || m.Path == "local":
		return logx.MachineLocal, "本机"
	}
	return m.AssetID, m.Title
}

// Info 是会话的对外状态。
type Info struct {
	ID string `json:"id"`
	Meta
	CreatedAt time.Time `json:"createdAt"`
	Attached  int       `json:"attached"`
	Exited    bool      `json:"exited"`
	ExitCode  int       `json:"exitCode"`
	ExitError string    `json:"exitError,omitempty"`
	// ExitFinal 为真表示会话是被别人有意关掉的（CloseWith），不是连接中断：ExitError 是原因，
	// 界面不该替用户自动重新连接。
	ExitFinal bool `json:"exitFinal,omitempty"`
	// Notice 是会话当前的提示（例如"到出口节点的连接中断，正在重新接上"），没有时为空。
	Notice string `json:"notice,omitempty"`
	// Controlled 表示会话当前有没有控制端。
	Controlled bool `json:"controlled"`
}

// Size 是终端的尺寸。
type Size struct {
	Cols, Rows int
}

// Event 是发给订阅者的一条消息。几个字段只有一个有效。
type Event struct {
	Data []byte
	// Notice 是会话的提示发生了变化；指向空串表示提示已消除。
	Notice *string
	Exit   *Info // 远端进程结束或连接中断
	Kicked bool  // 订阅者处理太慢，已被断开，可重新附着
	// Size 是控制端改了终端尺寸，发给其余订阅者。
	Size *Size
	// Control 是这个订阅者的角色，或者会话有没有控制端，发生了变化。
	Control *ControlState
}

// ControlState 是从一个订阅者看过去的控制权状态。
type ControlState struct {
	You  bool // 这个订阅者是控制端
	Held bool // 会话有控制端（可能是别人）
}

// Subscriber 是一个附着上来的浏览器连接。
//
// 一个会话同一时刻至多有一个订阅者是控制端，其余是旁观端。只有控制端经 Subscriber 的
// Write、Resize 送来的键盘输入和尺寸才作用于终端。Session 自己的 Write、Resize 不看角色，
// 留给不分角色的调用者（会话进程里那一份会话只有主进程一个订阅者）。
type Subscriber struct {
	C chan Event
	s *Session
	// client 是附着时带的浏览器标签页标识，可以为空。
	client string
	// told 是这个订阅者最近一次得知的控制权状态，状态变了才再通知它。
	told  ControlState
	base  int64 // 附着时重放内容的起始偏移
	acked int64 // 该浏览器已渲染到的绝对偏移
	gone  bool
}

// Session 是一个存活的终端会话。
type Session struct {
	id      string
	created time.Time
	term    Terminal
	window  int64
	log     *slog.Logger

	mu      sync.Mutex
	cond    *sync.Cond
	meta    Meta
	ring    []byte
	ringPos int   // 下一次写入的位置
	total   int64 // 累计输出字节数
	// floor 之前的输出不在缓冲里了（见 Skip）。平时是 0。
	floor   int64
	written int64 // 累计输入字节数
	// interruptions 是提示出现过几次，也就是连接中断过几次。
	interruptions int
	subs          map[*Subscriber]struct{}
	// controller 是当前的控制端，没有时为 nil。它一定在 subs 里。
	controller *Subscriber
	// upstream 只用于"终端其实是另一台 Agent 上的会话"的情形：本机在对方那里的控制权状态。
	// 这时本机的订阅者要能输入，得既是本机的控制端，本机在对方那里又是控制端。普通会话为 nil。
	upstream *ControlState
	exited   bool
	exitCode int
	exitErr  string
	// closeWhy 是会话被别人关掉的原因（CloseWith），附着的一方在退出信息里看到它。
	closeWhy string
	notice   string
	closed   bool
	// released 为真表示已经用 Detach 放下了终端：终端归别的进程，此后不得再 Close 它。
	released   bool
	detachedAt time.Time
}

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

// NewID 生成一个会话 ID。
func NewID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func logMachine(log *slog.Logger, meta Meta) *slog.Logger {
	id, name := meta.Machine()
	return logx.Machine(log, id, name)
}

func newSession(id string, created time.Time, term Terminal, meta Meta, ringSize int, window int64, log *slog.Logger) *Session {
	if log == nil {
		log = discard
	}
	s := &Session{
		id: id, created: created, term: term, window: window, meta: meta, log: logMachine(log, meta).With("session", id),
		ring: make([]byte, ringSize), subs: map[*Subscriber]struct{}{}, detachedAt: time.Now(),
	}
	s.cond = sync.NewCond(&s.mu)
	go s.readLoop()
	return s
}

// New 创建一个不归 Manager 管的会话，会话进程用它持有自己的那一个终端。
func New(id string, created time.Time, term Terminal, meta Meta, log *slog.Logger) *Session {
	return newSession(id, created, term, meta, DefaultRingSize, DefaultFlowWindow, log)
}

// Close 结束会话。reason 写进日志。
func (s *Session) Close(reason string) { s.close(reason, false) }

// ID 返回会话 ID。
func (s *Session) ID() string { return s.id }

// Info 返回当前状态。
func (s *Session) Info() Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoLocked()
}

func (s *Session) infoLocked() Info {
	return Info{ID: s.id, Meta: s.meta, CreatedAt: s.created, Attached: len(s.subs),
		Exited: s.exited, ExitCode: s.exitCode, ExitError: s.exitErr, ExitFinal: s.exited && s.closeWhy != "",
		Notice: s.notice, Controlled: s.controlledLocked()}
}

// AttachedExcept 返回此刻附着的订阅者数，不算 skip 为真的那些。已经分离或被踢掉的订阅者
// 不在其中，所以不会被多减一次。
func (s *Session) AttachedExcept(skip func(*Subscriber) bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for sub := range s.subs {
		if !skip(sub) {
			n++
		}
	}
	return n
}

// SetNotice 设置或消除会话的提示，并通知所有附着者。会话本身不受影响。
func (s *Session) SetNotice(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.notice == text || s.closed {
		return
	}
	s.notice = text
	if text != "" {
		// 提示只在连接中断、正在重新接上时出现：出现一次算中断一次。
		s.interruptions++
	}
	for sub := range s.subs {
		s.sendLocked(sub, Event{Notice: &text})
	}
}

func (s *Session) readLoop() {
	buf := make([]byte, ChunkSize)
	for {
		if !s.waitForWindow() {
			break
		}
		n, err := s.term.Read(buf)
		if n > 0 {
			s.publish(buf[:n])
		}
		if err != nil {
			break
		}
	}
	code, err := s.term.Wait()
	s.mu.Lock()
	s.exited, s.exitCode = true, code
	if err != nil {
		s.exitErr = err.Error()
	}
	if s.closeWhy != "" {
		// 被别人关掉的（CloseWith）：告诉附着的一方是谁关的，不是终端自己报的错。
		s.exitErr = s.closeWhy
	}
	info := s.infoLocked()
	for sub := range s.subs {
		s.sendLocked(sub, Event{Exit: &info})
	}
	if len(s.subs) == 0 {
		s.detachedAt = time.Now()
	}
	closed, released, total := s.closed, s.released, s.total
	s.mu.Unlock()
	switch {
	case closed:
		// 本机主动关闭的，close 里已经记过。
	case err != nil:
		s.log.Warn("会话中断", "err", err, "lasted", time.Since(s.created), "bytes", total)
	default:
		s.log.Info("会话结束", "exitCode", code, "lasted", time.Since(s.created), "bytes", total)
	}
	if released {
		// 终端已经交还给持有它的进程，这里再 Close 会把它结束掉。
		return
	}
	s.term.Close()
}

// waitForWindow 在未确认的输出超过上限时阻塞，不再读取终端输出，
// 压力经 SSH 窗口传回远端。没有人附着时不阻塞：输出进入环形缓冲，旧的被覆盖。
func (s *Session) waitForWindow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for !s.closed && len(s.subs) > 0 && s.total-s.maxAckedLocked() > s.window {
		s.cond.Wait()
	}
	return !s.closed
}

// maxAckedLocked 取进度最快的订阅者。慢的订阅者不拖住其他人，积压过多时被断开。
func (s *Session) maxAckedLocked() int64 {
	var m int64
	for sub := range s.subs {
		m = max(m, sub.acked)
	}
	return m
}

func (s *Session) publish(p []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for rest := p; len(rest) > 0; {
		n := copy(s.ring[s.ringPos:], rest)
		rest = rest[n:]
		s.ringPos = (s.ringPos + n) % len(s.ring)
	}
	s.total += int64(len(p))
	if len(s.subs) == 0 {
		return
	}
	data := append([]byte(nil), p...)
	for sub := range s.subs {
		s.sendLocked(sub, Event{Data: data})
	}
}

// sendLocked 不阻塞地投递；队列满了就断开这个订阅者。
func (s *Session) sendLocked(sub *Subscriber, ev Event) {
	select {
	case sub.C <- ev:
	default:
		s.removeLocked(sub)
		s.log.Warn("浏览器处理输出太慢，已断开这个附着", "attached", len(s.subs))
		// 腾出一个位置放断开通知。
		select {
		case <-sub.C:
		default:
		}
		select {
		case sub.C <- Event{Kicked: true}:
		default:
		}
	}
}

func (s *Session) removeLocked(sub *Subscriber) {
	if sub.gone {
		return
	}
	sub.gone = true
	delete(s.subs, sub)
	if s.controller == sub {
		// 控制端离开：会话没有控制端了，不自动指定别人。
		s.setControllerLocked(nil, nil)
	}
	if len(s.subs) == 0 {
		s.detachedAt = time.Now()
	}
	s.cond.Broadcast()
}

// snapshotLocked 返回环形缓冲里现有的输出（按时间顺序）。
func (s *Session) snapshotLocked() []byte {
	// floor 之后写进来的还没绕过一圈时，它们从缓冲的开头顺着排。
	if n := s.total - s.floor; n <= int64(len(s.ring)) {
		return append([]byte(nil), s.ring[:n]...)
	}
	out := make([]byte, 0, len(s.ring))
	out = append(out, s.ring[s.ringPos:]...)
	return append(out, s.ring[:s.ringPos]...)
}

// Attach 附着到会话。返回订阅者、需要先重放的输出，以及重放内容之前是否有
// 输出已被覆盖。重放内容和之后的事件之间没有丢失或重复。
func (s *Session) Attach() (sub *Subscriber, replay []byte, truncated bool, err error) {
	sub, replay, base, err := s.AttachFrom(0)
	return sub, replay, base > 0, err
}

// AttachFrom 从累计输出的第 offset 个字节开始附着：重放内容是 offset 之后仍在缓冲里
// 的部分，base 是重放内容实际的起始偏移。base 大于 offset 说明中间有输出已被覆盖。
// 会话进程和主进程之间断线重连时用它续上，不重复也不多丢。
func (s *Session) AttachFrom(offset int64) (sub *Subscriber, replay []byte, base int64, err error) {
	return s.attach(offset, "")
}

// AttachAs 和 Attach 一样附着，另外决定这个订阅者的角色：会话没有控制端时它成为控制端，
// 否则是旁观端。client 是浏览器标签页的标识，可以为空。
func (s *Session) AttachAs(client string) (sub *Subscriber, replay []byte, truncated bool, err error) {
	sub, replay, base, err := s.attach(0, client)
	return sub, replay, base > 0, err
}

// Skip 记下输出里有 n 个字节再也拿不到了（终端在别的进程里，和它断开得太久，它的缓冲已经
// 越过了我们收到的位置）。这些字节仍然占着偏移，之后的输出接着往后数；缓冲里它之前的内容
// 不再重放：缺口两边接在一起没有意义。已经附着的订阅者的进度一起往后挪，不然这段没有人能
// 确认的输出会让流量控制一直停着。
func (s *Session) Skip(n int64) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total += n
	s.floor = s.total
	s.ringPos = 0
	for sub := range s.subs {
		sub.base += n
		sub.acked += n
	}
	s.cond.Broadcast()
}

// Originer 由"前面一段输出不在本进程里"的 Terminal 实现：Origin 是它交出来的第 0 个字节
// 在整个会话输出里的偏移。主进程重启后接回的会话是这样：会话进程一直在数，主进程从头数起。
type Originer interface {
	Origin() int64
}

// origin 返回本进程里的偏移和会话绝对偏移之间的差。
func (s *Session) origin() int64 {
	if o, ok := s.term.(Originer); ok {
		return o.Origin()
	}
	return 0
}

// AttachAsFrom 和 AttachAs 一样决定角色，但从会话输出的绝对偏移 offset 开始：重放的是 offset
// 之后仍在缓冲里的部分，base 是重放内容实际的绝对偏移。base 大于 offset 说明中间有输出
// 已经不在了（被覆盖，或者在本进程接回会话之前）。另一台 Agent 接入、断开后重新接上时用它：
// 绝对偏移跨主进程重启不变。
func (s *Session) AttachAsFrom(client string, offset int64) (sub *Subscriber, replay []byte, base int64, err error) {
	origin := s.origin()
	sub, replay, base, err = s.attach(max(offset-origin, 0), client)
	return sub, replay, base + origin, err
}

func (s *Session) attach(offset int64, client string) (sub *Subscriber, replay []byte, base int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, nil, 0, ErrGone
	}
	replay = s.snapshotLocked()
	base = s.total - int64(len(replay))
	if offset > s.total {
		offset = s.total
	}
	if offset > base {
		replay = replay[offset-base:]
		base = offset
	}
	sub = &Subscriber{C: make(chan Event, subscriberQueue), s: s, client: client}
	sub.base = base
	sub.acked = base
	s.subs[sub] = struct{}{}
	// 没有控制端：新来的就是。有控制端，而新来的和它是同一个浏览器标签页：多半是那个页面断线后
	// 重新连上来，旧的那条连接还没被发现已断，控制权跟着页面走。其余情况是旁观端。
	// 新来的从附着结果里知道自己的角色，不用另发事件。
	if c := s.controller; c == nil || (client != "" && c.client == client) {
		s.setControllerLocked(sub, sub)
	}
	sub.told = s.stateLocked(sub)
	if s.notice != "" {
		notice := s.notice
		sub.C <- Event{Notice: &notice}
	}
	if s.exited {
		info := s.infoLocked()
		sub.C <- Event{Exit: &info}
	}
	s.log.Info("已附着", "attached", len(s.subs), "replay", len(replay))
	return sub, replay, base, nil
}

// Total 返回累计输出的字节数。
func (s *Session) Total() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

// Ack 记录浏览器已渲染的累计字节数（从附着时的重放内容算起）。
func (sub *Subscriber) Ack(bytes int64) {
	s := sub.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if v := min(sub.base+bytes, s.total); v > sub.acked {
		sub.acked = v
		s.cond.Broadcast()
	}
}

// controlledLocked 报告会话有没有控制端。终端在另一台 Agent 上时，看的是对方那里有没有。
func (s *Session) controlledLocked() bool {
	if s.upstream != nil {
		return s.upstream.Held
	}
	return s.controller != nil
}

// stateLocked 是从一个订阅者看过去的控制权状态。
func (s *Session) stateLocked(sub *Subscriber) ControlState {
	local := s.controller == sub
	if s.upstream == nil {
		return ControlState{You: local, Held: s.controller != nil}
	}
	// 本机在对方那里是控制端、但本机没有哪个订阅者是控制端时，实际上没有人能输入。
	up := *s.upstream
	return ControlState{You: local && up.You, Held: up.Held && (!up.You || s.controller != nil)}
}

// syncLocked 把控制权状态通知给状态变了的订阅者。quiet 只记下不通知（可为 nil）。
// 通知时队列满的订阅者会被断开，那可能又改变控制权并递归到这里：每个订阅者的状态都是
// 轮到它时现算的，并和它最近得知的比较，所以不会有人最后拿到的是过期的状态。
func (s *Session) syncLocked(quiet *Subscriber) {
	for sub := range s.subs {
		st := s.stateLocked(sub)
		if st == sub.told {
			continue
		}
		sub.told = st
		if sub != quiet {
			s.sendLocked(sub, Event{Control: &st})
		}
	}
}

// setControllerLocked 把控制端换成 next（nil 表示没有控制端），并通知状态变了的订阅者。
// quiet 不通知（可为 nil）。返回 next 最后是不是成了控制端：它本来就是，或者通知它时
// 它的队列满了被当场断开，都不算。
func (s *Session) setControllerLocked(next, quiet *Subscriber) bool {
	if s.controller == next {
		return false
	}
	s.controller = next
	s.syncLocked(quiet)
	return s.controller == next
}

// Taker 由"终端其实是另一台 Agent 上的会话"的 Terminal 实现：向对方要控制权。
type Taker interface {
	TakeControl()
}

// SetUpstream 设置本机在对方那里的控制权状态（见 Session.upstream），并通知状态变了的订阅者。
func (s *Session) SetUpstream(st ControlState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.upstream != nil && *s.upstream == st {
		return
	}
	s.upstream = &st
	s.syncLocked(nil)
}

// SetUpstreamSize 记下对方告知的终端尺寸并通知所有订阅者。它不调整终端：尺寸是对方定的。
func (s *Session) SetUpstreamSize(cols, rows int) {
	if cols < 2 || rows < 1 || cols > 1000 || rows > 1000 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.meta.Cols == cols && s.meta.Rows == rows {
		return
	}
	s.meta.Cols, s.meta.Rows = cols, rows
	for sub := range s.subs {
		s.sendLocked(sub, Event{Size: &Size{Cols: cols, Rows: rows}})
	}
}

// Take 让这个订阅者成为控制端，原来的控制端变为旁观端（仍然附着）。返回有没有变化：
// 它本来就是控制端，或者已经分离，都没有变化。终端在另一台 Agent 上、本机在对方那里还不是
// 控制端时，另外向对方要控制权（也算有变化）；对方给了之后经 SetUpstream 生效。
func (sub *Subscriber) Take() bool {
	s := sub.s
	s.mu.Lock()
	if sub.gone || s.closed {
		s.mu.Unlock()
		return false
	}
	changed := s.setControllerLocked(sub, nil)
	ask := s.controller == sub && s.upstream != nil && !s.upstream.You
	s.mu.Unlock()
	if ask {
		if t, ok := s.term.(Taker); ok {
			t.TakeControl()
			changed = true
		}
	}
	return changed
}

// Controls 报告这个订阅者现在是不是控制端（它的键盘输入和尺寸生效）。
func (sub *Subscriber) Controls() bool {
	return sub.State().You
}

// State 返回从这个订阅者看过去的控制权状态。
func (sub *Subscriber) State() ControlState {
	sub.s.mu.Lock()
	defer sub.s.mu.Unlock()
	return sub.s.stateLocked(sub)
}

// Write 把这个订阅者的键盘输入送到终端。不是控制端时丢弃，不算出错。
func (sub *Subscriber) Write(p []byte) error {
	if !sub.Controls() {
		return nil
	}
	return sub.s.Write(p)
}

// Resize 按这个订阅者的窗口调整终端尺寸，并把新尺寸告诉其余订阅者。不是控制端时忽略。
func (sub *Subscriber) Resize(cols, rows int) error {
	if !sub.Controls() {
		return nil
	}
	s := sub.s
	if err := s.Resize(cols, rows); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// 上面调整尺寸时没有拿着锁（那是一次到终端的写）。这期间控制权被接管了的话，新的控制端
	// 会定自己的尺寸，这里就不广播了；广播的是会话现在记着的尺寸，不是这次的参数。
	if s.controller != sub {
		return nil
	}
	size := Size{Cols: s.meta.Cols, Rows: s.meta.Rows}
	for other := range s.subs {
		if other != sub {
			s.sendLocked(other, Event{Size: &size})
		}
	}
	return nil
}

// Detach 取消订阅。会话本身继续存活。
func (sub *Subscriber) Detach() {
	sub.s.mu.Lock()
	defer sub.s.mu.Unlock()
	if !sub.gone {
		sub.s.log.Info("浏览器已分离", "attached", len(sub.s.subs)-1)
	}
	sub.s.removeLocked(sub)
}

// Write 把键盘输入送到终端。
func (s *Session) Write(p []byte) error {
	s.mu.Lock()
	dead := s.exited || s.closed
	if !dead {
		s.written += int64(len(p))
	}
	s.mu.Unlock()
	if dead {
		return ErrGone
	}
	_, err := s.term.Write(p)
	return err
}

// RTTer 是能报告往返时间的终端：SSH 终端用保活请求量，主进程里的会话转述会话进程量到的。
type RTTer interface {
	RTT() time.Duration
}

// Stats 是会话的连接情况。
type Stats struct {
	BytesIn  int64 // 累计发往主机的字节数（键盘输入）
	BytesOut int64 // 累计从主机收到的字节数
	// RTT 是到主机的往返时间，含途经的出口节点；量不了（本机终端等）或还没量过时为 0。
	RTT time.Duration
	// Interruptions 是连接中断过几次（之后自己接上了）。
	Interruptions int
}

// Stats 返回会话的连接情况。
func (s *Session) Stats() Stats {
	s.mu.Lock()
	st := Stats{BytesIn: s.written, BytesOut: s.total, Interruptions: s.interruptions}
	s.mu.Unlock()
	if r, ok := s.term.(RTTer); ok {
		st.RTT = r.RTT()
	}
	return st
}

// Resize 调整窗口尺寸，以最后一次为准。尺寸没变时先改成少一列再改回来，
// 让全屏程序在重新附着后重绘。
func (s *Session) Resize(cols, rows int) error {
	if cols < 2 || rows < 1 || cols > 1000 || rows > 1000 {
		return errors.New("session: 窗口尺寸无效")
	}
	s.mu.Lock()
	same := s.meta.Cols == cols && s.meta.Rows == rows
	s.meta.Cols, s.meta.Rows = cols, rows
	dead := s.exited || s.closed
	s.mu.Unlock()
	if dead {
		return nil
	}
	if same {
		if err := s.term.Resize(cols-1, rows); err != nil {
			return err
		}
	}
	return s.term.Resize(cols, rows)
}

// Detacher 由“终端实际在别的进程里”的 Terminal 实现：Detach 只断开与那个进程的
// 联系，终端本身继续运行。主进程退出时用它，会话因此能在主进程重启后接回来。
type Detacher interface {
	Detach()
}

// close 结束会话并断开所有订阅者。reason 写进日志。detach 为 true 且终端支持时
// 只断开联系，不结束终端。
func (s *Session) close(reason string, detach bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	d, ok := s.term.(Detacher)
	ok = ok && detach
	s.closed = true
	// 和 closed 在同一次加锁里记下：读循环一看到 closed 就会收尾，那时必须已经知道不能 Close。
	s.released = ok
	exited, total := s.exited, s.total
	s.cond.Broadcast()
	s.mu.Unlock()
	if ok {
		s.log.Info("已与会话进程断开，会话继续运行", "reason", reason, "bytes", total)
		d.Detach()
		return
	}
	s.log.Info("会话已关闭", "reason", reason, "exited", exited, "lasted", time.Since(s.created), "bytes", total)
	s.term.Close()
}

// Manager 管理所有存活的会话，并回收无人附着的会话。
type Manager struct {
	RingSize   int
	FlowWindow int64
	// Keep 返回无人附着的会话保留多久。
	Keep func() time.Duration
	// Log 记录会话的生命周期，可为 nil。不记录终端内容。
	Log *slog.Logger
	// Busy 报告一个会话是不是还有事在做（文件会话的传输任务）；为真时不按"无人附着"回收。可为 nil。
	Busy func(id string) bool
	// LogFor 可以让某些会话的生命周期记到别处（文件会话记进文件操作日志）；返回 nil 时用 Log。
	LogFor func(Meta) *slog.Logger

	mu       sync.Mutex
	sessions map[string]*Session
	stop     chan struct{}
}

// NewManager 创建管理器并启动回收循环。
func NewManager(keep func() time.Duration) *Manager {
	m := &Manager{RingSize: DefaultRingSize, FlowWindow: DefaultFlowWindow, Keep: keep,
		sessions: map[string]*Session{}, stop: make(chan struct{})}
	go m.reapLoop()
	return m
}

// Add 用一个已就绪的终端创建会话。
func (m *Manager) Add(term Terminal, meta Meta) *Session {
	return m.AddWithID(NewID(), time.Now(), term, meta)
}

// AddWithID 用指定的 ID 和创建时间创建会话：主进程重启后把仍在运行的会话接回来时，
// 沿用原来的 ID，浏览器里的标签才能对上。
func (m *Manager) AddWithID(id string, created time.Time, term Terminal, meta Meta) *Session {
	log := m.Log
	if m.LogFor != nil {
		if l := m.LogFor(meta); l != nil {
			log = l
		}
	}
	s := newSession(id, created, term, meta, m.RingSize, m.FlowWindow, log)
	m.mu.Lock()
	m.sessions[s.id] = s
	m.mu.Unlock()
	s.log.Info("会话已创建", "title", meta.Title, "path", meta.Path, "transport", meta.Transport)
	return s
}

// Get 按 ID 取会话。
func (m *Manager) Get(id string) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return nil, ErrGone
	}
	return s, nil
}

// List 返回所有会话的状态，按创建时间排序。
func (m *Manager) List() []Info {
	m.mu.Lock()
	out := make([]Info, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, s.Info())
	}
	m.mu.Unlock()
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].CreatedAt.Before(out[j-1].CreatedAt); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// Active 返回尚未结束的会话数量。
func (m *Manager) Active() int {
	n := 0
	for _, i := range m.List() {
		if !i.Exited {
			n++
		}
	}
	return n
}

// Close 结束并移除一个会话（用户关闭）。
func (m *Manager) Close(id string) error { return m.remove(id, "用户关闭") }

// WillClose 记下这个会话马上要被别人关掉的原因。用在"关掉之前还有别的事要做、那件事
// 可能让终端先一步自己结束"的时候：先记原因，免得附着的一方只看到一个退出码。
func (s *Session) WillClose(reason string) {
	s.mu.Lock()
	if !s.exited {
		s.closeWhy = reason
	}
	s.mu.Unlock()
}

// CloseWith 结束一个不是用户自己关的会话。reason 除了写进日志，还会出现在附着的一方收到的
// 退出信息里（Info.ExitError），界面上据此说明会话为什么没了。
func (m *Manager) CloseWith(id, reason string) error {
	m.mu.Lock()
	s, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok {
		return ErrGone
	}
	s.WillClose(reason)
	return m.remove(id, reason)
}

func (m *Manager) remove(id, reason string) error {
	m.mu.Lock()
	s, ok := m.sessions[id]
	delete(m.sessions, id)
	m.mu.Unlock()
	if !ok {
		return ErrGone
	}
	s.close(reason, false)
	return nil
}

// Shutdown 停止回收循环并放下所有会话：终端在本进程里的直接结束；终端在会话进程里的
// 只断开联系，留给下一次启动的主进程接回。
func (m *Manager) Shutdown() {
	close(m.stop)
	m.mu.Lock()
	all := m.sessions
	m.sessions = map[string]*Session{}
	m.mu.Unlock()
	for _, s := range all {
		s.close("Agent 退出", true)
	}
}

func (m *Manager) reapLoop() {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
			m.Reap(time.Now())
		}
	}
}

// Reap 回收无人附着且超过保留时长的会话；已结束的会话只多留一分钟。
func (m *Manager) Reap(now time.Time) {
	keep := m.Keep()
	victims := map[string]string{}
	m.mu.Lock()
	for id, s := range m.sessions {
		s.mu.Lock()
		idle := now.Sub(s.detachedAt)
		switch {
		case len(s.subs) > 0:
		case s.exited && idle > time.Minute:
			victims[id] = "已结束，清理"
		case idle > keep:
			if m.Busy != nil && m.Busy(id) {
				s.detachedAt = now // 忙完之后重新计时
				break
			}
			victims[id] = "无人附着超过保留时长"
		}
		s.mu.Unlock()
	}
	m.mu.Unlock()
	for id, reason := range victims {
		m.remove(id, reason)
	}
}
