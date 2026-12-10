package tunnel

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// textConn 是除了字节流之外还能收发文本帧的连接：到 Relay 的中转连接。隧道的数据走
// 二进制帧，文本帧留给 Agent 和 Relay 之间说话（会话上报，见 report.go）。
// 经 Tailscale 的连接不是它，那里没有 Relay。
type textConn interface {
	// SendText 发一个文本帧。
	SendText(ctx context.Context, data []byte) error
	// OnText 登记收到文本帧时的回调，换掉上一个；nil 表示丢弃。回调在读帧的协程里调用，
	// 不能在里面等：它不返回，这条连接上后面的帧就读不进来。
	OnText(fn func(data []byte))
}

// wsNetConn 把 WebSocket 包成字节流：二进制帧首尾相接就是流，每次 Write 是一帧。
// Close 立即断开，不等对端的关闭握手。
//
// 没有用 websocket.NetConn：它读到不是二进制的帧就把连接关掉，而 Relay 会在这条连接上
// 发文本帧。另一处不同：NetConn 把读上限关掉了，这里保留拨号时设的 1 MiB（Relay 转发的
// 一帧本来就不超过它），超过的帧会让连接出错。
func wsNetConn(c *websocket.Conn) net.Conn {
	ctx, cancel := context.WithCancel(context.Background())
	w := &wsConn{ws: c, ctx: ctx, cancel: cancel, frames: make(chan []byte), done: make(chan struct{})}
	w.rdl.init()
	go w.readLoop()
	return w
}

type wsConn struct {
	ws     *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc

	// 一条 WebSocket 只能有一个协程在读：readLoop。它把二进制帧一个个交到 frames 上
	// （不带缓冲：没人读字节流时它停在这里，背压和原来一样），文本帧交给 onText。
	frames  chan []byte
	done    chan struct{} // readLoop 结束时关闭，之后 readErr 不再变
	readErr error
	onText  atomic.Pointer[func([]byte)]

	rmu  sync.Mutex // 同一时刻只有一个 Read
	rest []byte     // 上一帧里还没被读走的部分
	rdl  deadline

	wmu sync.Mutex // 保护 wdl
	wdl time.Time
}

func (c *wsConn) readLoop() {
	defer close(c.done)
	for {
		typ, data, err := c.ws.Read(c.ctx)
		if err != nil {
			switch websocket.CloseStatus(err) {
			case websocket.StatusNormalClosure, websocket.StatusGoingAway:
				err = io.EOF
			}
			c.readErr = err
			return
		}
		if typ == websocket.MessageText {
			if fn := c.onText.Load(); fn != nil {
				(*fn)(data)
			}
			continue
		}
		if len(data) == 0 {
			continue
		}
		select {
		case c.frames <- data:
		case <-c.ctx.Done():
			c.readErr = net.ErrClosed
			return
		}
	}
}

func (c *wsConn) Read(p []byte) (int, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	// 截止时间已经过了就是超时，即使有数据等着（和标准库的连接一样）。
	select {
	case <-c.rdl.wait():
		return 0, os.ErrDeadlineExceeded
	default:
	}
	if len(c.rest) == 0 {
		if len(p) == 0 {
			return 0, nil
		}
		select {
		case c.rest = <-c.frames:
		case <-c.done:
			return 0, c.readErr
		case <-c.rdl.wait():
			return 0, os.ErrDeadlineExceeded
		}
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

func (c *wsConn) Write(p []byte) (int, error) {
	c.wmu.Lock()
	dl := c.wdl
	c.wmu.Unlock()
	ctx := c.ctx
	if !dl.IsZero() {
		if !time.Now().Before(dl) {
			return 0, os.ErrDeadlineExceeded // 已经过了：不碰连接
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, dl)
		defer cancel()
	}
	if err := c.ws.Write(ctx, websocket.MessageBinary, p); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, os.ErrDeadlineExceeded
		}
		return 0, err
	}
	return len(p), nil
}

func (c *wsConn) SendText(ctx context.Context, data []byte) error {
	if c.ctx.Err() != nil {
		return net.ErrClosed
	}
	return c.ws.Write(ctx, websocket.MessageText, data)
}

func (c *wsConn) OnText(fn func([]byte)) {
	if fn == nil {
		c.onText.Store(nil)
		return
	}
	c.onText.Store(&fn)
}

func (c *wsConn) Close() error {
	c.cancel()
	return c.ws.CloseNow()
}

func (c *wsConn) LocalAddr() net.Addr  { return wsAddr{} }
func (c *wsConn) RemoteAddr() net.Addr { return wsAddr{} }

func (c *wsConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}

func (c *wsConn) SetReadDeadline(t time.Time) error {
	c.rdl.set(t)
	return nil
}

// SetWriteDeadline 对之后开始的 Write 生效。写超时之后这条连接不能再用（底下的库在
// 写到一半被打断时会关掉连接），和原来一样。
func (c *wsConn) SetWriteDeadline(t time.Time) error {
	c.wmu.Lock()
	c.wdl = t
	c.wmu.Unlock()
	return nil
}

type wsAddr struct{}

func (wsAddr) Network() string { return "websocket" }
func (wsAddr) String() string  { return "websocket/unknown-addr" }

// deadline 是一个可以反复重设的截止时间，做法和标准库 net.Pipe 的一样：到期时关闭
// wait 返回的通道，重设时换一个新的。
type deadline struct {
	mu     sync.Mutex
	timer  *time.Timer
	cancel chan struct{}
}

func (d *deadline) init() { d.cancel = make(chan struct{}) }

func (d *deadline) set(t time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.timer != nil && !d.timer.Stop() {
		<-d.cancel // 定时器已经触发：等它把通道关上
	}
	d.timer = nil
	closed := false
	select {
	case <-d.cancel:
		closed = true
	default:
	}
	if t.IsZero() {
		if closed {
			d.cancel = make(chan struct{})
		}
		return
	}
	if dur := time.Until(t); dur > 0 {
		if closed {
			d.cancel = make(chan struct{})
		}
		ch := d.cancel
		d.timer = time.AfterFunc(dur, func() { close(ch) })
		return
	}
	if !closed {
		close(d.cancel)
	}
}

func (d *deadline) wait() chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cancel
}
