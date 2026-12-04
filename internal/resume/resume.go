// Package resume 是续传协议：一条能在载体断开后接着用的字节流。
//
// 经出口节点的会话里，它位于发起端的会话进程和出口端的会话进程之间。两者之间的
// 载体（主进程里的隧道，再往下是 Tailscale 或 Relay）断开时，这条流不报错，
// 而是等发起端重新拨一条载体过来，双方各自说明已经收到哪里，把对方没收到的补发，
// 然后继续。上面跑的是到目标主机的 SSH，它察觉不到中间断过。
//
// 约定见 docs/接口与协议.md 第 8 节。
package resume

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// Version 是续传协议的版本，写在握手里。
const Version = 1

const (
	// Window 是一个方向上对方还没取走的数据上限。到了上限发送方停下来等，
	// 所以它同时是流量控制的窗口和断线时需要补发的数据上限。
	Window = 1 << 20
	// maxChunk 是一个数据帧最多带的字节数。
	maxChunk = 32 << 10
	// maxFrame 是能接受的最大帧。
	maxFrame = 64 << 10
	// handshakeTimeout 是一条新载体上等对方握手的时间。
	handshakeTimeout = 15 * time.Second
)

// 帧的类型。帧的格式：1 字节类型，4 字节长度（大端），然后是内容。
const (
	frameHello = 1 // JSON，见 hello
	frameData  = 2 // 字节流里接下来的一段
	frameAck   = 3 // 8 字节：本端已经取走的累计字节数
	frameFin   = 4 // 本端不会再有数据（之前的数据都已发出）
	frameReset = 5 // 放弃这条流，内容是原因
)

var (
	// ErrClosed 表示这条流已经在本端关闭。
	ErrClosed = errors.New("resume: 连接已关闭")
	// ErrRejected 表示对方拒绝了握手：续传令牌不对，或版本不兼容。
	ErrRejected = errors.New("resume: 对方拒绝续传")
	// ErrReplaced 表示这条载体被更新的一条顶替了。
	ErrReplaced = errors.New("resume: 载体已被新的顶替")
)

// ResetError 表示对方放弃了这条流。
type ResetError struct{ Reason string }

func (e *ResetError) Error() string { return "resume: 对方结束了连接: " + e.Reason }

// hello 是每条载体上双方交换的第一帧。发起方先发，接受方核对令牌后应答。
type hello struct {
	V int `json:"v"`
	// Key 是续传令牌，只由发起方发送。第一条载体上由发起方给出，接受方记住；
	// 之后的每条载体都要出示同一个。
	Key string `json:"key,omitempty"`
	// ID 是接受方给这条流起的名字，发起方重新拨号时用它找到原来的那一个。
	ID string `json:"id,omitempty"`
	// Rcvd 是本端已经收到的累计字节数，对方从这里开始补发。
	Rcvd uint64 `json:"rcvd"`
	// Err 非空表示拒绝。
	Err string `json:"err,omitempty"`
}

// Conn 是一条可续传的字节流，实现 net.Conn。读写在载体断开期间阻塞而不报错。
type Conn struct {
	initiator bool

	mu   sync.Mutex
	cond *sync.Cond
	key  string
	id   string

	// 发送方向。txBuf 是对方还没取走的数据，从累计偏移 txBase 开始；
	// txSent 是在当前载体上已经发出的位置。
	txBuf  []byte
	txBase uint64
	txSent uint64
	txFin  bool // 本端不会再写

	// 接收方向。rxBuf 是收到了、本端还没读走的数据。
	rxBuf   []byte
	rxRcvd  uint64 // 累计收到
	rxRead  uint64 // 累计读走
	rxAcked uint64 // 已经告诉对方读走到哪里
	rxFin   bool   // 对方不会再有数据

	carrier  io.ReadWriteCloser
	gen      int // 每来一条新载体加一
	finSent  bool
	attached chan struct{} // 有载体时已关闭
	detached time.Time     // 没有载体是从什么时候开始的

	err  error // 结束的原因；非 nil 之后读写都失败
	done chan struct{}
	// resetSent 在"放弃"已经发给对方之后关闭。
	resetSent chan struct{}
	resetOnce sync.Once

	readDeadline time.Time
}

func newConn(initiator bool) *Conn {
	c := &Conn{initiator: initiator, attached: make(chan struct{}), detached: time.Now(), done: make(chan struct{}), resetSent: make(chan struct{})}
	c.cond = sync.NewCond(&c.mu)
	return c
}

// NewInitiator 创建发起方的一端。续传令牌在这里随机生成。
func NewInitiator() *Conn {
	c := newConn(true)
	b := make([]byte, 32)
	rand.Read(b)
	c.key = hex.EncodeToString(b)
	return c
}

// NewAcceptor 创建接受方的一端。id 是告诉发起方的名字。
func NewAcceptor(id string) *Conn {
	c := newConn(false)
	c.id = id
	return c
}

// ID 返回接受方给这条流起的名字。发起方在第一次握手之后才知道。
func (c *Conn) ID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.id
}

// Done 在这条流彻底结束（本端关闭、对方放弃）时关闭。
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err 返回结束的原因，还没结束时为 nil。
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// DetachedFor 返回已经连续多久没有载体；有载体时为 0。
func (c *Conn) DetachedFor() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.carrier != nil {
		return 0
	}
	return time.Since(c.detached)
}

// Idle 报告对方是否已经取走了本端写入的全部数据。
func (c *Conn) Idle() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.txBuf) == 0
}

func writeFrame(w io.Writer, typ byte, payload []byte) error {
	buf := make([]byte, 5+len(payload))
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:], uint32(len(payload)))
	copy(buf[5:], payload)
	_, err := w.Write(buf)
	return err
}

func readFrame(r io.Reader) (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n > maxFrame {
		return 0, nil, fmt.Errorf("resume: 帧太大（%d 字节）", n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return head[0], payload, nil
}

func writeHello(w io.Writer, h hello) error {
	h.V = Version
	b, _ := json.Marshal(h)
	return writeFrame(w, frameHello, b)
}

func readHello(r io.Reader) (hello, error) {
	var h hello
	typ, payload, err := readFrame(r)
	if err != nil {
		return h, err
	}
	if typ != frameHello || json.Unmarshal(payload, &h) != nil {
		return h, errors.New("resume: 握手格式不对")
	}
	return h, nil
}

// Serve 在一条新的载体上握手、补发，然后一直传到载体断开或这条流结束。
// 载体断开时返回它的错误，这条流本身不受影响，等下一条载体；流已经结束时返回
// 结束的原因。同一时间只有一条载体，新的顶替旧的。Serve 负责关闭 carrier。
func (c *Conn) Serve(carrier io.ReadWriteCloser) error {
	defer carrier.Close()
	// 握手期间对方不应答就放弃这条载体。
	timer := time.AfterFunc(handshakeTimeout, func() { carrier.Close() })
	defer timer.Stop()

	var peer hello
	var gen int
	var err error
	if c.initiator {
		// 发起方只在认为旧载体已经没用时才会拨新的，所以先作废旧的再握手。
		var rcvd uint64
		if gen, rcvd, err = c.supersede(); err != nil {
			return err
		}
		if err = writeHello(carrier, hello{Key: c.key, Rcvd: rcvd}); err == nil {
			peer, err = readHello(carrier)
		}
		if err == nil && peer.Err != "" {
			err = fmt.Errorf("%w: %s", ErrRejected, peer.Err)
		}
	} else {
		// 接受方先核对令牌：拿不出令牌的连接不能把正在用的载体顶掉。
		if peer, err = readHello(carrier); err == nil {
			c.mu.Lock()
			key := c.key
			c.mu.Unlock()
			reject := ""
			switch {
			case peer.V != Version:
				reject = "续传协议版本不兼容"
			case len(peer.Key) < 32:
				reject = "缺少续传令牌"
			case key != "" && subtle.ConstantTimeCompare([]byte(key), []byte(peer.Key)) != 1:
				reject = "续传令牌不对"
			}
			if reject != "" {
				writeHello(carrier, hello{Err: reject})
				return fmt.Errorf("%w: %s", ErrRejected, reject)
			}
			var rcvd uint64
			if gen, rcvd, err = c.supersede(); err != nil {
				return err
			}
			err = writeHello(carrier, hello{ID: c.id, Rcvd: rcvd})
		}
	}
	if err != nil {
		return err
	}
	timer.Stop()

	c.mu.Lock()
	switch {
	case c.err != nil:
		err = c.err
	case c.gen != gen:
		err = ErrReplaced
	case peer.Rcvd < c.txBase || peer.Rcvd > c.txBase+uint64(len(c.txBuf)):
		// 对方要的那一段本端已经没有了（或者它声称收到了本端没发过的）。
		c.mu.Unlock()
		c.fail(errors.New("resume: 对方收到的位置和本端对不上，无法续传"))
		return c.Err()
	}
	if err != nil {
		c.mu.Unlock()
		return err
	}
	if c.initiator {
		if c.id == "" {
			c.id = peer.ID
		}
	} else if c.key == "" {
		c.key = peer.Key
	}
	c.carrier = carrier
	// 对方收到的未必都取走了，所以只把发送位置拨回去，缓冲等确认帧再释放。
	c.txSent = peer.Rcvd
	c.finSent = false
	c.rxAcked = 0 // 重新告诉对方读到了哪里
	close(c.attached)
	c.cond.Broadcast()
	c.mu.Unlock()

	// 写的一半在另一个协程里，读的一半在这里。
	werr := make(chan error, 1)
	go func() { werr <- c.writeLoop(carrier, gen) }()
	rerr := c.readLoop(carrier, gen)
	carrier.Close()

	c.mu.Lock()
	replaced := c.gen != gen
	if !replaced {
		c.dropLocked()
	}
	c.cond.Broadcast()
	final := c.err
	c.mu.Unlock()
	<-werr
	switch {
	case final != nil:
		return final
	case replaced:
		return ErrReplaced
	}
	return rerr
}

// supersede 作废当前的载体，返回新载体的代号和此刻已经收到的位置。作废之后旧载体上
// 迟到的数据不再被接受，所以这个位置和对方即将补发的起点对得上。
func (c *Conn) supersede() (gen int, rcvd uint64, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return 0, 0, c.err
	}
	if old := c.carrier; old != nil {
		old.Close()
		c.dropLocked()
	}
	c.gen++
	c.cond.Broadcast()
	return c.gen, c.rxRcvd, nil
}

func (c *Conn) dropLocked() {
	if c.carrier == nil {
		return
	}
	c.carrier = nil
	c.detached = time.Now()
	c.attached = make(chan struct{})
}

// Attached 返回一个通道，有载体时它已经关闭。
func (c *Conn) Attached() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.attached
}

func (c *Conn) readLoop(carrier io.Reader, gen int) error {
	for {
		typ, payload, err := readFrame(carrier)
		if err != nil {
			return err
		}
		c.mu.Lock()
		if c.gen != gen || c.err != nil {
			c.mu.Unlock()
			return ErrReplaced
		}
		switch typ {
		case frameData:
			if len(c.rxBuf)+len(payload) > Window+maxFrame {
				c.mu.Unlock()
				c.fail(errors.New("resume: 对方发送的数据超出了窗口"))
				return c.Err()
			}
			c.rxBuf = append(c.rxBuf, payload...)
			c.rxRcvd += uint64(len(payload))
		case frameAck:
			if len(payload) == 8 {
				n := binary.BigEndian.Uint64(payload)
				if n > c.txBase && n <= c.txSent {
					c.txBuf = c.txBuf[n-c.txBase:]
					c.txBase = n
					if len(c.txBuf) == 0 {
						c.txBuf = nil
					}
				}
			}
		case frameFin:
			c.rxFin = true
		case frameReset:
			c.mu.Unlock()
			c.fail(&ResetError{Reason: string(payload)})
			return c.Err()
		}
		c.cond.Broadcast()
		c.mu.Unlock()
	}
}

func (c *Conn) writeLoop(carrier io.WriteCloser, gen int) error {
	var ack [8]byte
	for {
		c.mu.Lock()
		var typ byte
		var payload []byte
		for {
			if c.gen != gen || c.carrier == nil {
				c.mu.Unlock()
				return ErrReplaced
			}
			if c.err != nil {
				// 本端放弃：尽量告诉对方，然后结束。
				reason := c.err.Error()
				c.mu.Unlock()
				writeFrame(carrier, frameReset, []byte(reason))
				c.resetOnce.Do(func() { close(c.resetSent) })
				carrier.Close()
				return ErrClosed
			}
			end := c.txBase + uint64(len(c.txBuf))
			if c.rxRead != c.rxAcked {
				c.rxAcked = c.rxRead
				binary.BigEndian.PutUint64(ack[:], c.rxAcked)
				typ, payload = frameAck, ack[:]
				break
			}
			if c.txSent < end {
				chunk := c.txBuf[c.txSent-c.txBase:]
				if len(chunk) > maxChunk {
					chunk = chunk[:maxChunk]
				}
				typ, payload = frameData, append([]byte(nil), chunk...)
				c.txSent += uint64(len(chunk))
				break
			}
			if c.txFin && !c.finSent {
				c.finSent = true
				typ = frameFin
				break
			}
			c.cond.Wait()
		}
		c.mu.Unlock()
		if err := writeFrame(carrier, typ, payload); err != nil {
			carrier.Close() // 让读的一半也结束
			return err
		}
	}
}

// fail 让这条流以 err 结束。
func (c *Conn) fail(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
		close(c.done)
	}
	c.cond.Broadcast()
	c.mu.Unlock()
}

// Abort 以指定的原因放弃这条流（例如载体断开太久）。有载体时会通知对方。
func (c *Conn) Abort(err error) {
	c.mu.Lock()
	carrier := c.carrier
	c.mu.Unlock()
	c.fail(err)
	if carrier != nil {
		// 等"放弃"发出去再返回：调用方接下来很可能就退出进程了。
		select {
		case <-c.resetSent:
		case <-time.After(time.Second):
		}
		carrier.Close()
	}
}

// Farewell 在一条新载体上告诉对方这条流已经放弃，让它不用再等。用于发起方在没有
// 载体的时候结束了这条流：那时的"放弃"发不出去，对方要等到保留时长才知道。
// Farewell 负责关闭 carrier。
func (c *Conn) Farewell(carrier io.ReadWriteCloser, reason string) error {
	defer carrier.Close()
	timer := time.AfterFunc(handshakeTimeout, func() { carrier.Close() })
	defer timer.Stop()
	c.mu.Lock()
	key, rcvd := c.key, c.rxRcvd
	c.mu.Unlock()
	if err := writeHello(carrier, hello{Key: key, Rcvd: rcvd}); err != nil {
		return err
	}
	peer, err := readHello(carrier)
	if err != nil {
		return err
	}
	if peer.Err != "" {
		return fmt.Errorf("%w: %s", ErrRejected, peer.Err)
	}
	return writeFrame(carrier, frameReset, []byte(reason))
}

// Read 实现 net.Conn。没有数据时阻塞，载体断开期间也一样。
func (c *Conn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.rxBuf) == 0 {
		switch {
		case c.err != nil:
			return 0, c.err
		case c.rxFin:
			return 0, io.EOF
		case !c.readDeadline.IsZero() && !time.Now().Before(c.readDeadline):
			return 0, os.ErrDeadlineExceeded
		}
		c.cond.Wait()
	}
	n := copy(p, c.rxBuf)
	c.rxBuf = c.rxBuf[n:]
	if len(c.rxBuf) == 0 {
		c.rxBuf = nil
	}
	c.rxRead += uint64(n)
	c.cond.Broadcast()
	return n, nil
}

// Write 实现 net.Conn。对方还没取走的数据到达窗口上限时阻塞。
func (c *Conn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	written := 0
	for len(p) > 0 {
		for len(c.txBuf) >= Window && c.err == nil && !c.txFin {
			c.cond.Wait()
		}
		if c.err != nil {
			return written, c.err
		}
		if c.txFin {
			return written, ErrClosed
		}
		n := min(len(p), Window-len(c.txBuf))
		c.txBuf = append(c.txBuf, p[:n]...)
		p = p[n:]
		written += n
		c.cond.Broadcast()
	}
	return written, nil
}

// CloseWrite 表示本端不会再写。已经写入的数据照常送达（包括断线后补发）。
func (c *Conn) CloseWrite() {
	c.mu.Lock()
	c.txFin = true
	c.cond.Broadcast()
	c.mu.Unlock()
}

// Close 放弃这条流。有载体时通知对方，对方随之结束。
func (c *Conn) Close() error {
	c.Abort(ErrClosed)
	return nil
}

type addr struct{}

func (addr) Network() string { return "resume" }
func (addr) String() string  { return "resume" }

func (c *Conn) LocalAddr() net.Addr  { return addr{} }
func (c *Conn) RemoteAddr() net.Addr { return addr{} }

// SetReadDeadline 只在握手阶段有用：之后的读在载体断开期间本来就要一直等，
// 调用方不应再设期限。
func (c *Conn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	c.cond.Broadcast()
	c.mu.Unlock()
	if !t.IsZero() {
		time.AfterFunc(time.Until(t)+time.Millisecond, func() {
			c.mu.Lock()
			c.cond.Broadcast()
			c.mu.Unlock()
		})
	}
	return nil
}

func (c *Conn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }

// SetWriteDeadline 不起作用：写只在窗口满时阻塞。
func (c *Conn) SetWriteDeadline(time.Time) error { return nil }
