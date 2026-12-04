package resume

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// pair 是一对端点。和实际使用时一样，由发起方一侧负责供应载体：一条断了就再接一条，
// 同一时间只握手一条。cut 切断当前的载体；pause 之后不再接新的，直到 resume。
type pair struct {
	t    *testing.T
	a, b *Conn

	mu     sync.Mutex
	cur    [2]net.Conn
	paused bool
	wake   chan struct{}
}

func newPair(t *testing.T) *pair {
	p := &pair{t: t, a: NewInitiator(), b: NewAcceptor("stream-1"), paused: true, wake: make(chan struct{}, 1)}
	t.Cleanup(func() { p.a.Close(); p.b.Close(); p.resume() })
	go func() {
		for {
			p.mu.Lock()
			paused := p.paused
			p.mu.Unlock()
			if paused {
				select {
				case <-p.wake:
				case <-p.a.Done():
					return
				}
				continue
			}
			ca, cb := net.Pipe()
			p.mu.Lock()
			p.cur = [2]net.Conn{ca, cb}
			p.mu.Unlock()
			go p.b.Serve(cb)
			p.a.Serve(ca)
			select {
			case <-p.a.Done():
				return
			default:
			}
		}
	}()
	return p
}

// link 开始供应载体。
func (p *pair) link() { p.resume() }

func (p *pair) resume() {
	p.mu.Lock()
	p.paused = false
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// pause 切断当前的载体，并且先不接新的。
func (p *pair) pause() {
	p.mu.Lock()
	p.paused = true
	p.mu.Unlock()
	p.cut()
	for p.a.DetachedFor() == 0 || p.b.DetachedFor() == 0 {
		time.Sleep(time.Millisecond)
	}
}

// cut 切断当前的载体。
func (p *pair) cut() {
	p.mu.Lock()
	cur := p.cur
	p.mu.Unlock()
	for _, c := range cur {
		if c != nil {
			c.Close()
		}
	}
}

func waitAttached(t *testing.T, c *Conn) {
	t.Helper()
	select {
	case <-c.Attached():
	case <-time.After(5 * time.Second):
		t.Fatal("载体没有接上")
	}
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func TestTransferBothWays(t *testing.T) {
	p := newPair(t)
	p.link()
	up, down := randomBytes(3<<20), randomBytes(5<<20)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); p.a.Write(up) }()
	go func() { defer wg.Done(); p.b.Write(down) }()
	gotUp, gotDown := make([]byte, len(up)), make([]byte, len(down))
	wg.Add(2)
	go func() { defer wg.Done(); io.ReadFull(p.b, gotUp) }()
	go func() { defer wg.Done(); io.ReadFull(p.a, gotDown) }()
	wg.Wait()
	if !bytes.Equal(up, gotUp) || !bytes.Equal(down, gotDown) {
		t.Fatal("传输的内容不一致")
	}
	if p.a.ID() != "stream-1" {
		t.Fatalf("发起方没有拿到流的名字: %q", p.a.ID())
	}
}

// 传输过程中反复切断载体：两个方向的内容都必须完整、不重复。
func TestSurvivesCarrierLoss(t *testing.T) {
	p := newPair(t)
	p.link()
	up, down := randomBytes(6<<20), randomBytes(6<<20)
	go p.a.Write(up)
	go p.b.Write(down)

	// 每读走一段就切断一次载体，切断的时机因此落在传输中途。
	var cuts atomic.Int32
	recut := func() {
		p.cut()
		cuts.Add(1)
	}

	sum := func(c *Conn, n int, out chan<- [32]byte) {
		h := sha256.New()
		buf := make([]byte, 64<<10)
		sinceCut := 0
		for n > 0 {
			k, err := c.Read(buf[:min(len(buf), n)])
			if err != nil {
				t.Errorf("读失败: %v", err)
				break
			}
			h.Write(buf[:k])
			n -= k
			if sinceCut += k; sinceCut >= 700<<10 {
				sinceCut = 0
				recut()
			}
		}
		var s [32]byte
		copy(s[:], h.Sum(nil))
		out <- s
	}
	gotUp, gotDown := make(chan [32]byte, 1), make(chan [32]byte, 1)
	go sum(p.b, len(up), gotUp)
	go sum(p.a, len(down), gotDown)
	for i, want := range [][]byte{up, down} {
		ch := gotUp
		if i == 1 {
			ch = gotDown
		}
		select {
		case got := <-ch:
			if got != sha256.Sum256(want) {
				t.Fatalf("方向 %d 的内容在断线重接后不一致", i)
			}
		case <-time.After(60 * time.Second):
			t.Fatalf("方向 %d 没有传完", i)
		}
	}
	if cuts.Load() < 10 {
		t.Fatalf("只切断了 %d 次，测试没有覆盖到续传", cuts.Load())
	}
}

// 载体断开期间写入的数据，接上之后补发。
func TestWriteWhileDetached(t *testing.T) {
	p := newPair(t)
	p.link()
	p.a.Write([]byte("one "))
	buf := make([]byte, 4)
	io.ReadFull(p.b, buf)
	p.pause()
	p.a.Write([]byte("two "))
	p.b.Write([]byte("reply"))
	p.link()
	io.ReadFull(p.b, buf)
	if string(buf) != "two " {
		t.Fatalf("%q", buf)
	}
	reply := make([]byte, 5)
	io.ReadFull(p.a, reply)
	if string(reply) != "reply" {
		t.Fatalf("%q", reply)
	}
}

// 拿不出令牌的载体被拒绝，而且不影响正在用的那条。
func TestWrongKeyRejected(t *testing.T) {
	p := newPair(t)
	p.link()
	waitAttached(t, p.a)
	waitAttached(t, p.b)

	intruder := NewInitiator()
	defer intruder.Close()
	ca, cb := net.Pipe()
	go p.b.Serve(cb)
	if err := intruder.Serve(ca); !errors.Is(err, ErrRejected) {
		t.Fatalf("应被拒绝，实际 %v", err)
	}
	p.a.Write([]byte("still"))
	buf := make([]byte, 5)
	if _, err := io.ReadFull(p.b, buf); err != nil || string(buf) != "still" {
		t.Fatalf("原来的载体受到了影响: %q %v", buf, err)
	}
}

// 一端不再写：已经写入的数据（包括断线后补发的）送达之后，对方读到结束。
func TestCloseWrite(t *testing.T) {
	p := newPair(t)
	p.link()
	waitAttached(t, p.b)
	p.pause()
	p.b.Write([]byte("last words"))
	p.b.CloseWrite()
	p.link()
	got, err := io.ReadAll(p.a)
	if err != nil || string(got) != "last words" {
		t.Fatalf("%q %v", got, err)
	}
}

// 一端放弃：对方的读写随之失败。
func TestCloseResetsPeer(t *testing.T) {
	p := newPair(t)
	p.link()
	waitAttached(t, p.a)
	waitAttached(t, p.b)
	p.a.Close()
	select {
	case <-p.b.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("对方没有收到放弃的通知")
	}
	var reset *ResetError
	if _, err := p.b.Read(make([]byte, 1)); !errors.As(err, &reset) {
		t.Fatalf("应为 ResetError，实际 %v", err)
	}
	if _, err := p.a.Write([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("本端写应失败，实际 %v", err)
	}
}

func TestReadDeadline(t *testing.T) {
	p := newPair(t)
	p.a.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	started := time.Now()
	_, err := p.a.Read(make([]byte, 1))
	var ne net.Error
	if !errors.Is(err, os.ErrDeadlineExceeded) || !errors.As(err, &ne) || !ne.Timeout() || time.Since(started) > 2*time.Second {
		t.Fatalf("应超时，实际 %v（%v）", err, time.Since(started))
	}
}
