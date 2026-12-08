package hold

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/xuebkgithub/webssh/internal/peerwire"
)

// 接入另一台 Agent 上正在运行的终端会话（接入的一方）。
//
// 终端在对方那里，由对方的主进程经隧道里的一条 attach@webssh 通道提供，上面是
// internal/peerwire 的帧。这条通道在对方主进程重启、更新，或者两台 Agent 之间的连接中断时
// 会断：peerTerm 发现后自己重新接上，带着已经收到的绝对偏移，对方从那里续发，所以输出
// 不丢不重（在对方保留的缓冲范围内）。中断期间的键盘输入直接丢弃，恢复后不补发。
// 约定见 docs/日志与会话持久化方案.md 第 4 节。

// peerDialer 取一条到对方会话的流，from 是从哪个绝对偏移开始要。
// 返回 *peerFinal 表示不必再试（对方的会话没了、对方不允许、对方版本不支持）。
type peerDialer func(ctx context.Context, from int64) (net.Conn, error)

// peerFinal 是不必再重试的失败，reason 会显示给用户。
type peerFinal struct{ reason string }

func (e *peerFinal) Error() string { return e.reason }

// peerEvents 是 peerTerm 向会话进程报告的事情：本机在对方那里的角色、终端的尺寸、提示。
type peerEvents struct {
	control func(you, held bool)
	size    func(cols, rows int)
	notice  func(text string)
}

const (
	// 断开后往终端里插的一行：重新接上时对方的缓冲已经越过了我们收到的位置。
	lostOutputMark  = "\r\n\x1b[2m[有一段输出已被覆盖]\x1b[0m\r\n"
	noticeRejoining = "到对方 Agent 的连接中断，正在重新接上"
	// 还没被读走的输出超过这么多就先不从对方读，压力传回对方。
	peerBufferLimit = 1 << 20
	peerDialTimeout = 25 * time.Second
	peerHelloWait   = 20 * time.Second
)

// peerTerm 把到对方会话的流包成 session.Terminal，并实现 session.Taker。
type peerTerm struct {
	dial peerDialer
	ev   peerEvents
	keep time.Duration // 一直接不上时最多坚持多久

	ctx    context.Context
	cancel context.CancelFunc

	wmu sync.Mutex // 一帧要完整写出

	mu       sync.Mutex
	cond     *sync.Cond
	conn     net.Conn // 现在这条流；没接上时为 nil
	buf      []byte   // 还没被读走的输出
	received int64    // 已经从对方收到的绝对偏移
	exited   bool
	code     int
	err      error
}

// newPeerTerm 接入对方的会话。第一次就接不上时返回错误；之后断开由它自己重新接上。
func newPeerTerm(dial peerDialer, ev peerEvents, keep time.Duration) (*peerTerm, error) {
	ctx, cancel := context.WithCancel(context.Background())
	t := &peerTerm{dial: dial, ev: ev, keep: keep, ctx: ctx, cancel: cancel}
	t.cond = sync.NewCond(&t.mu)
	conn, err := t.connect(true)
	if err != nil {
		cancel()
		return nil, err
	}
	go t.run(conn)
	return t, nil
}

// connect 拨一次并读对方的第一帧。成功后这条流就是当前的流。
func (t *peerTerm) connect(first bool) (net.Conn, error) {
	t.mu.Lock()
	from := t.received
	t.mu.Unlock()
	dctx, cancel := context.WithTimeout(t.ctx, peerDialTimeout)
	conn, err := t.dial(dctx, from)
	cancel()
	if err != nil {
		return nil, err
	}
	// 等第一帧的时候被关闭：把这条连接也关掉，不挂着等。
	unwatch := context.AfterFunc(t.ctx, func() { _ = conn.Close() })
	defer unwatch()
	_ = conn.SetReadDeadline(time.Now().Add(peerHelloWait))
	typ, payload, err := peerwire.Read(conn)
	_ = conn.SetReadDeadline(time.Time{})
	var h peerwire.Hello
	switch {
	case err != nil:
	case typ == peerwire.TypeGone:
		var g peerwire.Gone
		_ = peerwire.Decode(payload, &g)
		err = goneError(g.Reason)
		if err == nil {
			err = errors.New("对方暂时不提供这个会话")
		}
	case typ != peerwire.TypeHello:
		err = errors.New("对方的第一帧不是 hello")
	default:
		err = peerwire.Decode(payload, &h)
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	t.mu.Lock()
	if t.exited || t.ctx.Err() != nil {
		// 等第一帧的时候已经被关闭或结束了：这条连接不能再用起来。
		t.mu.Unlock()
		_ = conn.Close()
		return nil, context.Canceled
	}
	if h.Base < t.received {
		// 对方给的起点比我们要的还靠前：它那边的偏移还没对上（主进程刚接回会话）。
		// 用了的话，已经显示过的内容会再来一遍。放弃这一条，过一会儿再接。
		t.mu.Unlock()
		_ = conn.Close()
		return nil, errors.New("对方的偏移还没有对上")
	}
	if h.Base > t.received {
		// 第一次接入时这只是"从缓冲的开头看起"；重新接上时说明断开期间有输出已经被覆盖。
		if !first {
			t.buf = append(t.buf, lostOutputMark...)
			t.cond.Broadcast()
		}
		t.received = h.Base
	}
	t.conn = conn
	t.mu.Unlock()
	t.ev.control(h.Control, h.Controlled)
	t.ev.size(h.Cols, h.Rows)
	t.ev.notice(h.Notice)
	return conn, nil
}

// goneError 把对方给的原因变成结束会话的错误；可以重新接上的原因返回 nil。
func goneError(reason string) error {
	switch reason {
	case peerwire.ReasonDisabled:
		return &peerFinal{reason: "对方不再允许其他 Agent 接入它的会话"}
	case peerwire.ReasonSessionGone:
		return &peerFinal{reason: "对方的会话已不存在"}
	}
	return nil
}

// run 在当前的流上收，断了就重新接上，直到会话结束。
func (t *peerTerm) run(conn net.Conn) {
	joined := time.Now()
	for {
		done := t.receive(conn)
		_ = conn.Close()
		t.mu.Lock()
		t.conn = nil
		t.mu.Unlock()
		if done || t.ctx.Err() != nil {
			return
		}
		t.ev.notice(noticeRejoining)
		lost := time.Now()
		// 刚接上就又断了的（对方正在退出、正在启动），不要紧接着重拨。
		wait := time.Duration(0)
		if time.Since(joined) < time.Second {
			wait = 500 * time.Millisecond
		}
		for {
			select {
			case <-t.ctx.Done():
				return
			case <-time.After(wait):
			}
			next, err := t.connect(false)
			if err == nil {
				conn = next
				joined = time.Now()
				break
			}
			var final *peerFinal
			if errors.As(err, &final) {
				t.finish(-1, final)
				return
			}
			if time.Since(lost) > t.keep {
				t.finish(-1, errors.New("到对方 Agent 的连接中断太久，已放弃重新接上"))
				return
			}
			wait = min(max(wait*2, 500*time.Millisecond), 8*time.Second)
		}
	}
}

// receive 读一条流上的帧直到它断开。返回 true 表示会话已经结束，不用再接。
func (t *peerTerm) receive(conn net.Conn) (done bool) {
	for {
		typ, payload, err := peerwire.Read(conn)
		if err != nil {
			return false
		}
		switch typ {
		case peerwire.Data:
			t.mu.Lock()
			for len(t.buf) > peerBufferLimit && !t.exited {
				t.cond.Wait()
			}
			t.buf = append(t.buf, payload...)
			t.received += int64(len(payload))
			at := t.received
			t.cond.Broadcast()
			t.mu.Unlock()
			if t.send(conn, func() error { return peerwire.WriteJSON(conn, peerwire.TypeAck, peerwire.Ack{Offset: at}) }) != nil {
				return false
			}
		case peerwire.TypeControl:
			var c peerwire.Control
			if peerwire.Decode(payload, &c) == nil {
				t.ev.control(c.You, c.Held)
			}
		case peerwire.TypeSize:
			var s peerwire.Size
			if peerwire.Decode(payload, &s) == nil {
				t.ev.size(s.Cols, s.Rows)
			}
		case peerwire.TypeNotice:
			var n peerwire.Notice
			if peerwire.Decode(payload, &n) == nil {
				t.ev.notice(n.Text)
			}
		case peerwire.TypeExit:
			var e peerwire.Exit
			_ = peerwire.Decode(payload, &e)
			var err error
			if e.Error != "" {
				err = errors.New(e.Error)
			}
			t.finish(e.Code, err)
			return true
		case peerwire.TypeGone:
			var g peerwire.Gone
			_ = peerwire.Decode(payload, &g)
			if err := goneError(g.Reason); err != nil {
				t.finish(-1, err)
				return true
			}
			return false
		}
	}
}

func (t *peerTerm) finish(code int, err error) {
	t.mu.Lock()
	if !t.exited {
		t.exited, t.code, t.err = true, code, err
	}
	t.cond.Broadcast()
	t.mu.Unlock()
	t.ev.notice("")
}

func (t *peerTerm) send(conn net.Conn, write func() error) error {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	return write()
}

// current 返回现在这条流，没接上时为 nil。
func (t *peerTerm) current() net.Conn {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.conn
}

func (t *peerTerm) Read(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for len(t.buf) == 0 && !t.exited {
		t.cond.Wait()
	}
	if len(t.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(p, t.buf)
	t.buf = t.buf[n:]
	t.cond.Broadcast()
	return n, nil
}

// Write 把键盘输入发给对方。没接上时直接丢弃：恢复之后再补发一条隔了不知多久的命令，
// 比丢掉它危险。
func (t *peerTerm) Write(p []byte) (int, error) {
	conn := t.current()
	if conn == nil {
		return len(p), nil
	}
	_ = t.send(conn, func() error {
		for rest := p; len(rest) > 0; {
			n := min(len(rest), 16<<10)
			if err := peerwire.Write(conn, peerwire.Data, rest[:n]); err != nil {
				return err
			}
			rest = rest[n:]
		}
		return nil
	})
	return len(p), nil
}

func (t *peerTerm) Resize(cols, rows int) error {
	if conn := t.current(); conn != nil {
		_ = t.send(conn, func() error {
			return peerwire.WriteJSON(conn, peerwire.TypeResize, peerwire.Size{Cols: cols, Rows: rows})
		})
	}
	return nil
}

// TakeControl 实现 session.Taker：向对方要控制权。给不给由对方经 control 帧告知。
func (t *peerTerm) TakeControl() {
	if conn := t.current(); conn != nil {
		_ = t.send(conn, func() error { return peerwire.Write(conn, peerwire.Take, nil) })
	}
}

func (t *peerTerm) Wait() (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.code, t.err
}

// Close 结束这次接入。对方的会话不受影响：那边只是少了一个订阅者。
func (t *peerTerm) Close() {
	t.cancel()
	t.mu.Lock()
	conn := t.conn
	if !t.exited {
		t.exited, t.code = true, -1
	}
	t.cond.Broadcast()
	t.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}
