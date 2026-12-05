package forward

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// UDP 转发：本机端口上每个来源地址对应一条到出口节点的数据报通道。数据报是装在可靠的
// 字节流里送的，所以发不动的时候丢包，不排队等。

var (
	// udpFlowIdle 是一个来源地址没有数据多久后关闭它的通道。
	udpFlowIdle = 60 * time.Second
	// udpMaxFlows 是一条转发同时服务的来源地址上限，超了丢弃新来源的包。
	udpMaxFlows = 256
)

const (
	udpQueue      = 128
	udpMaxPayload = 65507
)

type udpFlow struct {
	src   net.Addr
	queue chan []byte
	last  atomic.Int64
	done  chan struct{}
	once  sync.Once
	up    PacketConn // 拨通之后才有
}

func (f *udpFlow) close() {
	f.once.Do(func() { close(f.done) })
}

func (r *runner) serveUDP() {
	var mu sync.Mutex
	flows := map[string]*udpFlow{}
	var wg sync.WaitGroup
	defer wg.Wait()

	buf := make([]byte, udpMaxPayload)
	for {
		n, src, err := r.pc.ReadFrom(buf)
		if err != nil {
			if r.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		key := src.String()
		mu.Lock()
		f := flows[key]
		if f == nil {
			if len(flows) >= udpMaxFlows {
				mu.Unlock()
				continue
			}
			f = &udpFlow{src: src, queue: make(chan []byte, udpQueue), done: make(chan struct{})}
			flows[key] = f
			r.conns.Add(1)
			r.total.Add(1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				r.runFlow(f)
				mu.Lock()
				delete(flows, key)
				mu.Unlock()
				r.conns.Add(-1)
			}()
		}
		mu.Unlock()
		f.last.Store(time.Now().UnixNano())
		select {
		case f.queue <- append([]byte(nil), buf[:n]...):
		default: // 通道发不动：丢
		}
	}
}

// runFlow 替一个来源地址开通道并来回搬数据报，直到空闲超时、通道断开或转发停止。
func (r *runner) runFlow(f *udpFlow) {
	f.last.Store(time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(r.ctx, 30*time.Second)
	up, err := r.m.DialUDP(ctx, r.spec, r.spec.Target)
	cancel()
	if err != nil {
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
	r.log.Debug("端口转发的 UDP 通道已建立", "from", f.src.String(), "target", r.spec.Target)

	// 目标 → 来源。
	go func() {
		defer f.close()
		buf := make([]byte, udpMaxPayload)
		for {
			n, err := up.ReadPacket(buf)
			if err != nil {
				return
			}
			f.last.Store(time.Now().UnixNano())
			if _, err := r.pc.WriteTo(buf[:n], f.src); err != nil {
				return
			}
			r.down.Add(int64(n))
		}
	}()
	tick := time.NewTicker(min(5*time.Second, udpFlowIdle/2))
	defer tick.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-f.done:
			return
		case <-tick.C:
			if time.Since(time.Unix(0, f.last.Load())) > udpFlowIdle {
				return
			}
		case b := <-f.queue:
			if err := up.WritePacket(b); err != nil {
				return
			}
			r.up.Add(int64(len(b)))
		}
	}
}

// DirectUDP 把本机直接开的 UDP 套接字包成 PacketConn（本机就是出口节点时用）。
func DirectUDP(c *net.UDPConn) PacketConn { return directUDP{c} }

type directUDP struct{ c *net.UDPConn }

func (d directUDP) ReadPacket(buf []byte) (int, error) {
	for {
		n, err := d.c.Read(buf)
		if err != nil && !errors.Is(err, net.ErrClosed) {
			// 连接了的 UDP 套接字会把"端口不可达"当读错误报上来，那不算断开。
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return 0, err
			}
			if isRefused(err) {
				continue
			}
		}
		return n, err
	}
}
func (d directUDP) WritePacket(b []byte) error {
	_, err := d.c.Write(b)
	if isRefused(err) {
		return nil
	}
	return err
}
func (d directUDP) Close() error { return d.c.Close() }
