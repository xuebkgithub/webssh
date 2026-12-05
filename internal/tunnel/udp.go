package tunnel

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// UDP 转发（隧道协议版本 5）。数据报装在 udp@webssh 通道里送：每个数据报是 2 字节长度
// （大端）加内容，双向相同。通道是可靠的字节流，一个包慢了后面的都要等，所以两头在
// 发不动的时候丢包，不排队。约定见 docs/端口转发与保险库中转方案.md 第 4.5 节。

const (
	// MaxDatagram 是一个数据报的最大长度。
	MaxDatagram = 65507
	// udpIdle 是出口端的一条 UDP 通道没有任何数据多久后关闭。比发起端的 60 秒长一点，
	// 正常情况下由发起端先关。
	udpIdle = 90 * time.Second
	// udpQueue 是等着发出去的数据报最多排多少个，满了就丢新来的。
	udpQueue = 128
)

// udpOpen 是 udp@webssh 通道的开通请求。
type udpOpen struct {
	Host string
	Port uint32
}

// DatagramConn 在一条字节流上收发数据报。
type DatagramConn struct {
	rwc io.ReadWriteCloser
	wmu sync.Mutex
}

// NewDatagramConn 把一条字节流包成收发数据报的连接。
func NewDatagramConn(rwc io.ReadWriteCloser) *DatagramConn { return &DatagramConn{rwc: rwc} }

// ReadPacket 读下一个数据报到 buf，返回长度。buf 装不下的数据报被丢弃，接着读下一个。
func (c *DatagramConn) ReadPacket(buf []byte) (int, error) {
	var head [2]byte
	for {
		if _, err := io.ReadFull(c.rwc, head[:]); err != nil {
			return 0, err
		}
		n := int(binary.BigEndian.Uint16(head[:]))
		if n > len(buf) {
			if _, err := io.CopyN(io.Discard, c.rwc, int64(n)); err != nil {
				return 0, err
			}
			continue
		}
		if _, err := io.ReadFull(c.rwc, buf[:n]); err != nil {
			return 0, err
		}
		return n, nil
	}
}

// WritePacket 发出一个数据报。
func (c *DatagramConn) WritePacket(b []byte) error {
	if len(b) > MaxDatagram {
		return errors.New("tunnel: 数据报过长")
	}
	frame := make([]byte, 2+len(b))
	binary.BigEndian.PutUint16(frame, uint16(len(b)))
	copy(frame[2:], b)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := c.rwc.Write(frame)
	return err
}

// Close 关闭底下的字节流。
func (c *DatagramConn) Close() error { return c.rwc.Close() }

// udp 处理一个 udp@webssh 通道：开一个连到目标的 UDP 套接字，两头互相转发数据报。
func (e *Exit) udp(nc ssh.NewChannel) {
	var open udpOpen
	if err := ssh.Unmarshal(nc.ExtraData(), &open); err != nil || open.Port == 0 || open.Port > 65535 {
		nc.Reject(ssh.ConnectionFailed, "请求格式错误")
		return
	}
	addr := net.JoinHostPort(open.Host, strconv.Itoa(int(open.Port)))
	ips, reason := e.targets(open.Host, int(open.Port))
	if reason != "" {
		e.Log.Warn("拒绝替对方转发 UDP", "target", addr, "reason", reason)
		nc.Reject(ssh.Prohibited, reason)
		return
	}
	target, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: ips[0], Port: int(open.Port)})
	if err != nil {
		e.Log.Warn("替对方转发 UDP 失败", "target", addr, "err", err)
		nc.Reject(ssh.ConnectionFailed, "连接被拒绝或不可达")
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		target.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	e.forwards.Add(1)
	defer e.forwards.Add(-1)
	started := time.Now()
	e.Log.Debug("开始替对方转发 UDP", "target", addr)
	defer func() { e.Log.Debug("UDP 转发已结束", "target", addr, "lasted", time.Since(started)) }()

	dc := NewDatagramConn(ch)
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	done := make(chan struct{})
	var once sync.Once
	stop := func() {
		once.Do(func() {
			close(done)
			target.Close()
			ch.Close()
		})
	}
	// 目标 → 通道。通道写不动时丢包：读套接字的循环不等写。
	queue := make(chan []byte, udpQueue)
	go func() {
		for {
			select {
			case <-done:
				return
			case b := <-queue:
				if dc.WritePacket(b) != nil {
					stop()
					return
				}
			}
		}
	}()
	go func() {
		buf := make([]byte, MaxDatagram)
		for {
			n, err := target.Read(buf)
			if err != nil {
				if isClosed(done) {
					return
				}
				if errors.Is(err, net.ErrClosed) {
					stop()
					return
				}
				// 对端回了"端口不可达"之类的错误不算结束，等发起端或空闲超时来关。
				time.Sleep(50 * time.Millisecond)
				continue
			}
			last.Store(time.Now().UnixNano())
			select {
			case queue <- append([]byte(nil), buf[:n]...):
			default:
			}
		}
	}()
	go func() {
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				if time.Since(time.Unix(0, last.Load())) > udpIdle {
					stop()
					return
				}
			}
		}
	}()
	// 通道 → 目标。
	buf := make([]byte, MaxDatagram)
	for {
		n, err := dc.ReadPacket(buf)
		if err != nil {
			break
		}
		last.Store(time.Now().UnixNano())
		target.Write(buf[:n])
	}
	stop()
}

func isClosed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}
