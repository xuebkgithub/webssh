package hold

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/xuebkgithub/webssh/internal/localterm"
	"github.com/xuebkgithub/webssh/internal/resume"
)

// 远程终端：终端在另一台 Agent 上，由那边的会话进程持有；这边的会话进程经续传流
// 和它通信。流里是下面这种帧，约定见 docs/接口与协议.md 第 9 节。
//
// 帧：1 字节类型，4 字节长度（大端），然后是内容。
const (
	wireData   = 1 // 终端的输入或输出
	wireResize = 2 // 窗口尺寸：列数、行数各 2 字节。只由打开终端的一方发
	wireExit   = 3 // shell 结束：退出码 4 字节（有符号）。只由持有终端的一方发
)

const wireMax = 64 << 10

func writeWire(w io.Writer, typ byte, payload []byte) error {
	buf := make([]byte, 5+len(payload))
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:], uint32(len(payload)))
	copy(buf[5:], payload)
	_, err := w.Write(buf)
	return err
}

func readWire(r io.Reader) (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n > wireMax {
		return 0, nil, fmt.Errorf("远程终端的帧太大（%d 字节）", n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return head[0], payload, nil
}

// remoteTerm 是打开终端的一方：把续传流包成 session.Terminal。
type remoteTerm struct {
	rc *resume.Conn

	wmu sync.Mutex // 一帧要完整写出

	mu      sync.Mutex
	pending []byte
	exited  bool
	code    int
	err     error
}

func newRemoteTerm(rc *resume.Conn) *remoteTerm { return &remoteTerm{rc: rc} }

func (t *remoteTerm) Read(p []byte) (int, error) {
	for {
		t.mu.Lock()
		if len(t.pending) > 0 {
			n := copy(p, t.pending)
			t.pending = t.pending[n:]
			t.mu.Unlock()
			return n, nil
		}
		if t.exited || t.err != nil {
			t.mu.Unlock()
			return 0, io.EOF
		}
		t.mu.Unlock()
		typ, payload, err := readWire(t.rc)
		t.mu.Lock()
		switch {
		case err != nil:
			// 没收到退出码流就结束了：连接中断。
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				err = errors.New("连接中断")
			}
			t.err = err
		case typ == wireData:
			t.pending = payload
		case typ == wireExit && len(payload) == 4:
			t.exited, t.code = true, int(int32(binary.BigEndian.Uint32(payload)))
		}
		t.mu.Unlock()
	}
}

func (t *remoteTerm) Write(p []byte) (int, error) {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	for rest := p; len(rest) > 0; {
		n := min(len(rest), 16<<10)
		if err := writeWire(t.rc, wireData, rest[:n]); err != nil {
			return 0, err
		}
		rest = rest[n:]
	}
	return len(p), nil
}

func (t *remoteTerm) Resize(cols, rows int) error {
	var b [4]byte
	binary.BigEndian.PutUint16(b[:], uint16(cols))
	binary.BigEndian.PutUint16(b[2:], uint16(rows))
	t.wmu.Lock()
	defer t.wmu.Unlock()
	return writeWire(t.rc, wireResize, b[:])
}

func (t *remoteTerm) Wait() (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.exited {
		return t.code, nil
	}
	if t.err != nil {
		return -1, errors.New(resetReason(t.err))
	}
	return -1, nil
}

func (t *remoteTerm) Close() { t.rc.Close() }

// resetReason 把续传流结束的原因说成用户看得懂的话。
func resetReason(err error) string {
	var reset *resume.ResetError
	if errors.As(err, &reset) {
		return "对端结束了终端"
	}
	if errors.Is(err, resume.ErrClosed) {
		return "连接已关闭"
	}
	return err.Error()
}

// serveShell 是持有终端的一方：把本机的终端接到续传流上，直到 shell 结束或流结束。
// 返回后终端已经关闭。
func serveShell(term localterm.Term, rc *resume.Conn) {
	var wmu sync.Mutex
	// 流 → 终端：输入和窗口尺寸。
	go func() {
		for {
			typ, payload, err := readWire(rc)
			if err != nil {
				term.Close()
				return
			}
			switch {
			case typ == wireData:
				term.Write(payload)
			case typ == wireResize && len(payload) == 4:
				term.Resize(int(binary.BigEndian.Uint16(payload)), int(binary.BigEndian.Uint16(payload[2:])))
			}
		}
	}()
	// 终端 → 流：输出，最后是退出码。
	buf := make([]byte, 16<<10)
	for {
		n, err := term.Read(buf)
		if n > 0 {
			wmu.Lock()
			werr := writeWire(rc, wireData, buf[:n])
			wmu.Unlock()
			if werr != nil {
				break
			}
		}
		if err != nil {
			break
		}
	}
	code, _ := term.Wait()
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(int32(code)))
	wmu.Lock()
	writeWire(rc, wireExit, b[:])
	wmu.Unlock()
	rc.CloseWrite()
	term.Close()
}
