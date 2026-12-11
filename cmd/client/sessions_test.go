package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/peerwire"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

// remoteRig 起一个直连的 Gate，并在 dir 里准备一个带指定范围的已加入客户端。
func remoteRig(t *testing.T, scopes ...string) (*gateRig, string) {
	t.Helper()
	r := newGateRig(t)
	dir := t.TempDir()
	// Gate 在建立连接时才复制 Peer，所以监听之前先配好钩子，监听后只改 fake 的内容。
	return r, dir
}

func (r *gateRig) joinWith(t *testing.T, dir string, scopes ...string) {
	t.Helper()
	r.listen(t)
	_, key := r.joinedClient(t, dir, r.addr, nil, nil)
	r.allow(key.PublicKey(), clientID, scopes...)
}

// safeBuf 是能并发读写的缓冲。
type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *safeBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// fakeTTY 是测试用的终端：键盘是管道，原始模式的进出被计数。
type fakeTTY struct {
	tty      *ttyIO
	keys     *io.PipeWriter
	out      *safeBuf
	raw      atomic.Int32
	restored atomic.Int32
	cols     atomic.Int32
	rows     atomic.Int32
}

func newFakeTTY(t *testing.T) *fakeTTY {
	t.Helper()
	pr, pw := io.Pipe()
	f := &fakeTTY{keys: pw, out: &safeBuf{}}
	f.cols.Store(100)
	f.rows.Store(30)
	f.tty = &ttyIO{
		in:   pr,
		out:  f.out,
		size: func() (int, int) { return int(f.cols.Load()), int(f.rows.Load()) },
		raw: func() (func(), error) {
			f.raw.Add(1)
			return func() { f.restored.Add(1) }, nil
		},
	}
	old := openTTY
	openTTY = func() (*ttyIO, error) { return f.tty, nil }
	oldPoll := resizePoll
	resizePoll = 20 * time.Millisecond
	t.Cleanup(func() { openTTY = old; resizePoll = oldPoll; _ = pw.Close() })
	return f
}

// fakeSession 是 Agent 上的一个会话 s1：输出是固定的字节串，按偏移续发。
type fakeSession struct {
	mu       sync.Mutex
	output   []byte
	dropAt   int // 第一次接入发到这么多字节就断开；0 不断
	exitCode int
	exitWhen string // 空：输出发完就发 exit；"input"：收到输入 "ping" 之后才发
	offsets  []int64
	inputs   bytes.Buffer
	resizes  []peerwire.Size
	attached chan struct{} // 每次接入的第一帧发出后写一个
}

func newFakeSession(output string) *fakeSession {
	return &fakeSession{output: []byte(output), attached: make(chan struct{}, 8)}
}

func (f *fakeSession) hooks(r *gateRig) {
	r.g.Peer.List = func(from string) ([]byte, error) {
		return []byte(fmt.Sprintf(`[{"id":"s1","title":"web-1","kind":"local","createdAt":"2026-01-02T03:04:05Z","attached":1,"controlled":true,"from":%q}]`, from)), nil
	}
	r.g.Peer.Attach = func(req tunnel.AttachRequest) (func(net.Conn), error) {
		if req.ID != "s1" {
			return nil, tunnel.ErrSessionGone
		}
		return func(c net.Conn) { f.serve(c, req) }, nil
	}
}

func (f *fakeSession) serve(c net.Conn, req tunnel.AttachRequest) {
	defer func() { _ = c.Close() }()
	f.mu.Lock()
	f.offsets = append(f.offsets, req.Offset)
	first := len(f.offsets) == 1
	f.mu.Unlock()
	if err := peerwire.WriteJSON(c, peerwire.TypeHello, peerwire.Hello{Base: req.Offset, Control: true, Controlled: true, Cols: 80, Rows: 24}); err != nil {
		return
	}
	f.attached <- struct{}{}
	pinged := make(chan struct{})
	gone := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(gone)
		for {
			typ, payload, err := peerwire.Read(c)
			if err != nil {
				return
			}
			switch typ {
			case peerwire.Data:
				f.mu.Lock()
				f.inputs.Write(payload)
				got := strings.Contains(f.inputs.String(), "ping")
				f.mu.Unlock()
				if got {
					once.Do(func() { close(pinged) })
				}
			case peerwire.TypeResize:
				var s peerwire.Size
				_ = peerwire.Decode(payload, &s)
				f.mu.Lock()
				f.resizes = append(f.resizes, s)
				f.mu.Unlock()
			}
		}
	}()
	off := int(req.Offset)
	end := len(f.output)
	if first && f.dropAt > 0 {
		end = f.dropAt
	}
	for off < end {
		n := min(100, end-off)
		if peerwire.Write(c, peerwire.Data, f.output[off:off+n]) != nil {
			return
		}
		off += n
	}
	if first && f.dropAt > 0 {
		return // 断开载体
	}
	if f.exitWhen == "input" {
		select {
		case <-pinged:
		case <-time.After(10 * time.Second):
			return
		}
	}
	if f.exitWhen == "hold" {
		// 一直挂着，等客户端自己退出。
		<-gone
		return
	}
	_ = peerwire.WriteJSON(c, peerwire.TypeExit, peerwire.Exit{Code: f.exitCode})
	// 等客户端先走，别让通道在 exit 帧送达之前就关了。
	time.Sleep(200 * time.Millisecond)
}

func (f *fakeSession) snapshot() (offsets []int64, input string, resizes []peerwire.Size) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.offsets...), f.inputs.String(), append([]peerwire.Size(nil), f.resizes...)
}

type attachResult struct {
	code int
	out  string
	err  string
}

func runAttachAsync(dir string, id string) chan attachResult {
	ch := make(chan attachResult, 1)
	go func() {
		code, out, errs := runCmd("sessions", "attach", "-data", dir, id)
		ch <- attachResult{code, out, errs}
	}()
	return ch
}

func waitResult(t *testing.T, ch chan attachResult) attachResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(15 * time.Second):
		t.Fatal("等待 attach 结束超时")
		return attachResult{}
	}
}

func TestSessionsListAttach(t *testing.T) {
	r, dir := remoteRig(t)
	fs := newFakeSession("hello from s1\r\n")
	fs.exitWhen = "hold"
	fs.hooks(r)
	r.joinWith(t, dir, "node", "config", "sessions")

	code, out, errs := runCmd("sessions", "list", "-data", dir)
	if code != 0 || !strings.Contains(out, "s1") || !strings.Contains(out, "web-1") {
		t.Fatalf("list: code=%d out=%q err=%q", code, out, errs)
	}
	code, out, _ = runCmd("sessions", "list", "-json", "-data", dir)
	if code != 0 || !strings.Contains(out, `"id":"s1"`) || !strings.Contains(out, `"from":"`+clientID+`"`) {
		t.Fatalf("list -json: code=%d out=%q", code, out)
	}

	tt := newFakeTTY(t)
	res := runAttachAsync(dir, "s1")
	waitFor(t, func() bool { return strings.Contains(tt.out.String(), "hello from s1") })
	if tt.raw.Load() != 1 {
		t.Fatalf("应进入原始模式一次: %d", tt.raw.Load())
	}
	// 输入被收到。
	if _, err := tt.keys.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { _, in, _ := fs.snapshot(); return strings.Contains(in, "ping") })
	// 初始尺寸和随后的变化都作为 resize 帧到达。
	waitFor(t, func() bool {
		_, _, rs := fs.snapshot()
		return len(rs) > 0 && rs[0] == peerwire.Size{Cols: 100, Rows: 30}
	})
	tt.cols.Store(132)
	tt.rows.Store(43)
	waitFor(t, func() bool {
		_, _, rs := fs.snapshot()
		return len(rs) > 0 && rs[len(rs)-1] == peerwire.Size{Cols: 132, Rows: 43}
	})
	// Ctrl-] 再按 q 退出；这两个键不会被当作输入发出去。
	if _, err := tt.keys.Write([]byte{0x1d, 'q'}); err != nil {
		t.Fatal(err)
	}
	got := waitResult(t, res)
	if got.code != 0 {
		t.Fatalf("code=%d out=%q err=%q", got.code, got.out, got.err)
	}
	if _, in, _ := fs.snapshot(); strings.Contains(in, "\x1d") || strings.Contains(in, "q") {
		t.Fatalf("退出键不应发给对方: %q", in)
	}
	if tt.restored.Load() != 1 {
		t.Fatalf("原始模式应恢复一次: %d", tt.restored.Load())
	}
}

func TestSessionsAttachExit(t *testing.T) {
	r, dir := remoteRig(t)
	fs := newFakeSession("bye\r\n")
	fs.exitCode = 7
	fs.hooks(r)
	r.joinWith(t, dir, "sessions")
	tt := newFakeTTY(t)
	got := waitResult(t, runAttachAsync(dir, "s1"))
	if got.code != 7 || !strings.Contains(tt.out.String(), "bye") {
		t.Fatalf("code=%d err=%q out=%q", got.code, got.err, tt.out.String())
	}
	if tt.raw.Load() != 1 || tt.restored.Load() != 1 {
		t.Fatalf("raw=%d restored=%d", tt.raw.Load(), tt.restored.Load())
	}
}

func TestSessionsAttachUnknown(t *testing.T) {
	r, dir := remoteRig(t)
	newFakeSession("").hooks(r)
	r.joinWith(t, dir, "sessions")
	tt := newFakeTTY(t)
	got := waitResult(t, runAttachAsync(dir, "nope"))
	if got.code == 0 || !strings.Contains(got.err, "没有这个会话") {
		t.Fatalf("code=%d err=%q", got.code, got.err)
	}
	if tt.raw.Load() != tt.restored.Load() {
		t.Fatalf("原始模式进出不成对: %d/%d", tt.raw.Load(), tt.restored.Load())
	}
}

func TestSessionsAttachReconnect(t *testing.T) {
	r, dir := remoteRig(t)
	var sb strings.Builder
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&sb, "line %04d\r\n", i)
	}
	fs := newFakeSession(sb.String())
	fs.dropAt = 250 // 不是行边界，第一条载体在这里断开
	fs.hooks(r)
	r.joinWith(t, dir, "sessions")
	tt := newFakeTTY(t)
	got := waitResult(t, runAttachAsync(dir, "s1"))
	if got.code != 0 {
		t.Fatalf("code=%d err=%q", got.code, got.err)
	}
	offsets, _, _ := fs.snapshot()
	if len(offsets) != 2 || offsets[0] != 0 || offsets[1] != 250 {
		t.Fatalf("第二次接入应按已收偏移 250 续上: %v", offsets)
	}
	// 输出不重不丢：去掉中断时提示的那一行之后，和原输出一致。
	out := tt.out.String()
	if i := strings.Index(out, "\r\n\x1b[2m[到 Agent 的连接中断"); i >= 0 {
		j := strings.Index(out[i:], "]\x1b[0m\r\n")
		out = out[:i] + out[i+j+len("]\x1b[0m\r\n"):]
	}
	if out != sb.String() {
		t.Fatalf("续接后的输出和原输出不一致:\n got %q\nwant %q", out, sb.String())
	}
	if tt.restored.Load() != 1 {
		t.Fatalf("restored=%d", tt.restored.Load())
	}
}

func TestSessionsEnd(t *testing.T) {
	r, dir := remoteRig(t)
	var ended atomic.Value
	r.g.Peer.End = func(id, from string, _ bool) error {
		if id != "s1" {
			return tunnel.ErrSessionGone
		}
		ended.Store(from)
		return nil
	}
	r.joinWith(t, dir, "sessions")
	code, out, errs := runCmd("sessions", "end", "-data", dir, "s1")
	if code != 0 || !strings.Contains(out, "s1") || ended.Load() != clientID {
		t.Fatalf("code=%d out=%q err=%q from=%v", code, out, errs, ended.Load())
	}
	code, _, errs = runCmd("sessions", "end", "-data", dir, "nope")
	if code != 1 || !strings.Contains(errs, "没有这个会话") {
		t.Fatalf("code=%d err=%q", code, errs)
	}
}

func TestSessionsNoScope(t *testing.T) {
	r, dir := remoteRig(t)
	newFakeSession("x").hooks(r)
	r.joinWith(t, dir, "node", "config") // 没有 sessions
	tt := newFakeTTY(t)
	want := "这个令牌没有会话权限，请在 Agent 上重新签发"
	for _, args := range [][]string{
		{"sessions", "list", "-data", dir},
		{"sessions", "end", "-data", dir, "s1"},
	} {
		code, out, errs := runCmd(args...)
		if code != 1 || !strings.Contains(errs, want) {
			t.Fatalf("%v: code=%d out=%q err=%q", args, code, out, errs)
		}
	}
	got := waitResult(t, runAttachAsync(dir, "s1"))
	if got.code != 1 || !strings.Contains(got.err, want) {
		t.Fatalf("attach: code=%d err=%q", got.code, got.err)
	}
	if tt.raw.Load() != 0 {
		t.Fatalf("没有权限时不应进入原始模式: %d", tt.raw.Load())
	}
}

func TestSessionsUsage(t *testing.T) {
	if code, _, _ := runCmd("sessions"); code != 2 {
		t.Fatalf("code=%d", code)
	}
	if code, _, _ := runCmd("sessions", "bogus"); code != 2 {
		t.Fatalf("code=%d", code)
	}
	if code, _, _ := runCmd("sessions", "attach"); code != 2 {
		t.Fatalf("code=%d", code)
	}
}
