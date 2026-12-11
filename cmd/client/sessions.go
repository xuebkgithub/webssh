package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/xuebkgithub/webssh/internal/clientcfg"
	"github.com/xuebkgithub/webssh/internal/peerwire"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

func init() {
	register("sessions", command{"远程终端会话：list、attach <ID>、end <ID>", runSessions})
}

const (
	noSessionsScope = "这个令牌没有会话权限，请在 Agent 上重新签发"
	noFilesScope    = "这个令牌没有文件权限，请在 Agent 上重新签发"
)

// remoteClient 是连 Gate 用的一套东西：配置、身份、发起端和 Gate 的节点名。
type remoteClient struct {
	cfg  *clientcfg.Config
	d    *tunnel.Dialer
	node string
}

func (rc *remoteClient) close() { rc.d.Close() }

// loadRemote 读已加入的客户端配置并建好发起端。失败时已向 stderr 说明，code 是退出码。
func loadRemote(dataDir string, stderr io.Writer) (rc *remoteClient, code int) {
	dir, err := resolveDataDir(dataDir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return nil, 1
	}
	cfg, err := clientcfg.Load(dir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return nil, 1
	}
	if cfg.ClientID == "" {
		_, _ = fmt.Fprintln(stderr, "失败: 还没有加入 Agent，先执行 webssh-client join <令牌>")
		return nil, 1
	}
	key, err := clientcfg.LoadIdentity(dir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败: 读不到身份密钥，需要重新 join:", err)
		return nil, 1
	}
	return &remoteClient{cfg: cfg, d: newDialer(cfg, key), node: gateNode(cfg, "gate")}, 0
}

// reportRemoteErr 把远程操作的错误说给用户。令牌没有对应范围时 Gate 回的是"没有允许"。
func reportRemoteErr(stderr io.Writer, scope string, err error) {
	switch {
	case scope == "sessions" && errors.Is(err, tunnel.ErrSessionsDisabled):
		_, _ = fmt.Fprintln(stderr, noSessionsScope)
	case scope == "files" && errors.Is(err, tunnel.ErrShellDisabled):
		_, _ = fmt.Fprintln(stderr, noFilesScope)
	case errors.Is(err, tunnel.ErrSessionGone):
		_, _ = fmt.Fprintln(stderr, "失败: Agent 上没有这个会话")
	default:
		_, _ = fmt.Fprintln(stderr, "失败:", err)
	}
}

func runSessions(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "用法: webssh-client sessions list [-json] | attach <ID> | end <ID>")
		return 2
	}
	switch args[0] {
	case "list":
		return sessionsList(args[1:], stdout, stderr)
	case "attach":
		return sessionsAttach(args[1:], stdout, stderr)
	case "end":
		return sessionsEnd(args[1:], stdout, stderr)
	}
	_, _ = fmt.Fprintf(stderr, "未知的 sessions 子命令 %q，可用: list、attach、end\n", args[0])
	return 2
}

type sessionView struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Kind       string    `json:"kind"`
	PathName   string    `json:"pathName"`
	CreatedAt  time.Time `json:"createdAt"`
	Attached   int       `json:"attached"`
	Controlled bool      `json:"controlled"`
	Exited     bool      `json:"exited"`
}

func sessionsList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sessions list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := dataFlag(fs)
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rc, code := loadRemote(*dataDir, stderr)
	if rc == nil {
		return code
	}
	defer rc.close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	raw, err := rc.d.Sessions(ctx, rc.node, rc.cfg.ClientID)
	if err != nil {
		reportRemoteErr(stderr, "sessions", err)
		return 1
	}
	if *asJSON {
		_, _ = fmt.Fprintln(stdout, string(raw))
		return 0
	}
	var list []sessionView
	if err := json.Unmarshal(raw, &list); err != nil {
		_, _ = fmt.Fprintln(stderr, "失败: 看不懂 Agent 返回的会话列表:", err)
		return 1
	}
	if len(list) == 0 {
		_, _ = fmt.Fprintln(stdout, "没有可接入的会话")
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\t标题\t种类\t创建时间\t连接数\t状态")
	for _, s := range list {
		state := "运行中"
		if s.Exited {
			state = "已结束"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n", s.ID, s.Title, s.Kind, s.CreatedAt.Local().Format("2006-01-02 15:04:05"), s.Attached, state)
	}
	_ = tw.Flush()
	return 0
}

func sessionsEnd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sessions end", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintln(stderr, "用法: webssh-client sessions end [-data 目录] <ID>")
		return 2
	}
	rc, code := loadRemote(*dataDir, stderr)
	if rc == nil {
		return code
	}
	defer rc.close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := rc.d.EndSession(ctx, rc.node, fs.Arg(0), rc.cfg.ClientID); err != nil {
		reportRemoteErr(stderr, "sessions", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "已结束会话", fs.Arg(0))
	return 0
}

// ttyIO 是 attach 用的终端。测试里换成管道。
type ttyIO struct {
	in  io.Reader
	out io.Writer
	// size 返回终端现在的列数和行数，取不到时返回 0。
	size func() (cols, rows int)
	// raw 把终端切到原始模式，返回恢复函数。
	raw func() (restore func(), err error)
}

// openTTY 打开真的终端；测试替换它。
var openTTY = realTTY

func realTTY() (*ttyIO, error) {
	in, out := int(os.Stdin.Fd()), int(os.Stdout.Fd())
	if !term.IsTerminal(in) || !term.IsTerminal(out) {
		return nil, errors.New("接入会话需要在交互式终端里运行")
	}
	return &ttyIO{
		in:  os.Stdin,
		out: os.Stdout,
		size: func() (int, int) {
			c, r, err := term.GetSize(out)
			if err != nil {
				return 0, 0
			}
			return c, r
		},
		raw: func() (func(), error) {
			st, err := term.MakeRaw(in)
			if err != nil {
				return nil, err
			}
			return func() { _ = term.Restore(in, st) }, nil
		},
	}, nil
}

// 包变量：测试里调短。
var (
	attachKeep   = 10 * time.Minute // 一直接不上时最多坚持多久
	resizePoll   = 300 * time.Millisecond
	attachDialTO = 25 * time.Second
	attachHello  = 20 * time.Second
)

const (
	ctrlBracket = 0x1d // Ctrl-]
	lostMark    = "\r\n\x1b[2m[有一段输出已被覆盖]\x1b[0m\r\n"
)

func sessionsAttach(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sessions attach", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintln(stderr, "用法: webssh-client sessions attach [-data 目录] <ID>")
		return 2
	}
	tty, err := openTTY()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
	}
	rc, code := loadRemote(*dataDir, stderr)
	if rc == nil {
		return code
	}
	defer rc.close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var tag [8]byte
	_, _ = rand.Read(tag[:])
	a := &attach{
		d: rc.d, node: rc.node, id: fs.Arg(0), from: rc.cfg.ClientID, tag: "cli-" + hex.EncodeToString(tag[:]),
		out: tty.out, size: tty.size, poll: resizePoll,
	}
	code, msg := a.session(ctx, tty)
	if msg != "" {
		w := stdout
		if code != 0 {
			w = stderr
		}
		_, _ = fmt.Fprintln(w, msg)
	}
	return code
}

// attach 是一次接入：断线后按已经收到的偏移重新接上，和 internal/hold/peer.go 一致。
type attach struct {
	d              *tunnel.Dialer
	node, id, from string
	tag            string // 这一次接入的标识，重连时不变
	out            io.Writer
	size           func() (cols, rows int)
	poll           time.Duration // 看终端尺寸的间隔

	wmu sync.Mutex // 一帧要完整写出

	mu       sync.Mutex
	conn     net.Conn
	received int64
	hello    peerwire.Hello
}

// attachFinal 是不必再重试的失败。
type attachFinal struct {
	msg  string
	code int
}

func (e *attachFinal) Error() string { return e.msg }

// session 接入并一直运行到结束。返回退出码和要对用户说的话（可为空）。
// 终端的原始模式在每条退出路径上都会恢复。
func (a *attach) session(ctx context.Context, tty *ttyIO) (int, string) {
	conn, err := a.dial(ctx, true)
	if err != nil {
		var f *attachFinal
		if errors.As(err, &f) {
			return 1, f.msg
		}
		return 1, "失败: " + attachErrText(err)
	}
	restore, err := tty.raw()
	if err != nil {
		_ = conn.Close()
		return 1, "失败: 终端切不到原始模式: " + err.Error()
	}
	restored := false
	restoreOnce := func() {
		if !restored {
			restored = true
			restore()
		}
	}
	defer restoreOnce()

	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var quit bool
	var qmu sync.Mutex
	go func() { // 取消时把当前这条流关掉，让阻塞在读上的接收循环醒来。
		<-rctx.Done()
		a.closeConn()
	}()
	go a.pumpInput(rctx, tty.in, func() {
		qmu.Lock()
		quit = true
		qmu.Unlock()
		cancel()
	})
	go a.pumpResize(rctx)

	a.setConn(conn)
	a.sendSize()
	code, msg := a.loop(rctx, conn)
	qmu.Lock()
	q := quit
	qmu.Unlock()
	cancel()
	a.closeConn()
	restoreOnce()
	if q {
		return 0, "已退出，会话仍在 Agent 上运行"
	}
	if ctx.Err() != nil && msg == "" {
		return 1, "已中断，会话仍在 Agent 上运行"
	}
	return code, msg
}

func attachErrText(err error) string {
	switch {
	case errors.Is(err, tunnel.ErrSessionsDisabled):
		return noSessionsScope
	case errors.Is(err, tunnel.ErrSessionGone):
		return "Agent 上没有这个会话"
	}
	return err.Error()
}

// dial 拨一次并读对方的第一帧，成功后返回这条流（还没有设为当前流）。
func (a *attach) dial(ctx context.Context, first bool) (net.Conn, error) {
	a.mu.Lock()
	from := a.received
	a.mu.Unlock()
	dctx, cancel := context.WithTimeout(ctx, attachDialTO)
	conn, err := a.d.DialAttach(dctx, a.node, tunnel.AttachRequest{ID: a.id, Offset: from, Client: a.tag, From: a.from})
	cancel()
	switch {
	case err == nil:
	case errors.Is(err, tunnel.ErrSessionsDisabled):
		return nil, &attachFinal{msg: noSessionsScope, code: 1}
	case errors.Is(err, tunnel.ErrSessionGone):
		return nil, &attachFinal{msg: "Agent 上没有这个会话", code: 0}
	case errors.Is(err, tunnel.ErrSessionsUnsupported):
		return nil, &attachFinal{msg: "失败: " + err.Error(), code: 1}
	default:
		return nil, err
	}
	unwatch := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer unwatch()
	_ = conn.SetReadDeadline(time.Now().Add(attachHello))
	typ, payload, err := peerwire.Read(conn)
	_ = conn.SetReadDeadline(time.Time{})
	var h peerwire.Hello
	switch {
	case err != nil:
	case typ == peerwire.TypeGone:
		var g peerwire.Gone
		_ = peerwire.Decode(payload, &g)
		if f := goneFinal(g.Reason); f != nil {
			_ = conn.Close()
			return nil, f
		}
		err = errors.New("对方暂时不提供这个会话")
	case typ != peerwire.TypeHello:
		err = errors.New("对方的第一帧不是 hello")
	default:
		err = peerwire.Decode(payload, &h)
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if ctx.Err() != nil {
		_ = conn.Close()
		return nil, ctx.Err()
	}
	a.mu.Lock()
	if h.Base < a.received {
		// 对方的偏移还没有对上：用了会让已经显示过的内容再来一遍。
		a.mu.Unlock()
		_ = conn.Close()
		return nil, errors.New("对方的偏移还没有对上")
	}
	if h.Base > a.received {
		if !first {
			_, _ = io.WriteString(a.out, lostMark)
		}
		a.received = h.Base
	}
	a.hello = h
	a.mu.Unlock()
	return conn, nil
}

// goneFinal 把对方给的结束原因变成最终结果；可以重新接上的原因返回 nil。
func goneFinal(reason string) *attachFinal {
	switch reason {
	case peerwire.ReasonDisabled:
		return &attachFinal{msg: "对方不再允许接入它的会话", code: 1}
	case peerwire.ReasonSessionGone:
		return &attachFinal{msg: "会话已不存在", code: 0}
	}
	return nil
}

func (a *attach) setConn(c net.Conn) {
	a.mu.Lock()
	a.conn = c
	a.mu.Unlock()
}

func (a *attach) current() net.Conn {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.conn
}

func (a *attach) closeConn() {
	a.mu.Lock()
	c := a.conn
	a.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

// loop 在当前流上收，断了就重新接上，直到会话结束、被取消或放弃。
func (a *attach) loop(ctx context.Context, conn net.Conn) (int, string) {
	joined := time.Now()
	for {
		done, code, msg := a.receive(conn)
		_ = conn.Close()
		a.setConn(nil)
		if done {
			return code, msg
		}
		if ctx.Err() != nil {
			return 0, ""
		}
		_, _ = io.WriteString(a.out, "\r\n\x1b[2m[到 Agent 的连接中断，正在重新接上]\x1b[0m\r\n")
		lost := time.Now()
		wait := time.Duration(0)
		if time.Since(joined) < time.Second {
			wait = 500 * time.Millisecond
		}
		for {
			select {
			case <-ctx.Done():
				return 0, ""
			case <-time.After(wait):
			}
			next, err := a.dial(ctx, false)
			if err == nil {
				a.setConn(next)
				conn = next
				joined = time.Now()
				a.sendSize()
				break
			}
			var f *attachFinal
			if errors.As(err, &f) {
				return f.code, f.msg
			}
			if ctx.Err() != nil {
				return 0, ""
			}
			if time.Since(lost) > attachKeep {
				return 1, "到 Agent 的连接中断太久，已放弃重新接上"
			}
			wait = min(max(wait*2, 500*time.Millisecond), 8*time.Second)
		}
	}
}

// receive 读一条流上的帧直到它断开。done 为真表示会话已经结束，不用再接。
func (a *attach) receive(conn net.Conn) (done bool, code int, msg string) {
	notified := false
	for {
		typ, payload, err := peerwire.Read(conn)
		if err != nil {
			return false, 0, ""
		}
		switch typ {
		case peerwire.Data:
			if _, err := a.out.Write(payload); err != nil {
				return true, 1, "失败: 写终端出错: " + err.Error()
			}
			a.mu.Lock()
			a.received += int64(len(payload))
			at := a.received
			a.mu.Unlock()
			// ack 写不出去说明流已经断了：先把已经到达的帧读完，由读错误结束这一轮。
			_ = a.send(conn, func() error { return peerwire.WriteJSON(conn, peerwire.TypeAck, peerwire.Ack{Offset: at}) })
		case peerwire.TypeControl:
			var c peerwire.Control
			if peerwire.Decode(payload, &c) == nil && !c.You && !notified {
				notified = true
				_, _ = io.WriteString(a.out, "\r\n\x1b[2m[现在是只读，Ctrl-] 再按 t 接管控制]\x1b[0m\r\n")
			}
		case peerwire.TypeExit:
			var e peerwire.Exit
			_ = peerwire.Decode(payload, &e)
			if e.Error != "" {
				return true, 1, "会话中断: " + e.Error
			}
			return true, max(e.Code, 0), ""
		case peerwire.TypeGone:
			var g peerwire.Gone
			_ = peerwire.Decode(payload, &g)
			if f := goneFinal(g.Reason); f != nil {
				return true, f.code, f.msg
			}
			return false, 0, ""
		}
	}
}

func (a *attach) send(conn net.Conn, write func() error) error {
	a.wmu.Lock()
	defer a.wmu.Unlock()
	return write()
}

// sendSize 把本机终端现在的尺寸告诉对方。
func (a *attach) sendSize() {
	if a.size == nil {
		return
	}
	cols, rows := a.size()
	if cols <= 0 || rows <= 0 {
		return
	}
	if conn := a.current(); conn != nil {
		_ = a.send(conn, func() error {
			return peerwire.WriteJSON(conn, peerwire.TypeResize, peerwire.Size{Cols: cols, Rows: rows})
		})
	}
}

// pumpResize 定时看终端尺寸有没有变，变了就发 resize 帧。
func (a *attach) pumpResize(ctx context.Context) {
	if a.size == nil {
		return
	}
	lc, lr := a.size()
	t := time.NewTicker(a.poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if c, r := a.size(); (c != lc || r != lr) && c > 0 && r > 0 {
			lc, lr = c, r
			a.sendSize()
		}
	}
}

// pumpInput 把键盘输入发给对方。Ctrl-] 再按 q 退出（调用 quit），再按 t 接管控制，
// 再按 Ctrl-] 发送一个 Ctrl-]。没接上的时候输入直接丢弃：恢复后补发一条隔了不知多久的命令
// 比丢掉它危险。
func (a *attach) pumpInput(ctx context.Context, in io.Reader, quit func()) {
	buf := make([]byte, 4096)
	escaped := false
	for {
		n, err := in.Read(buf)
		if n > 0 {
			var data []byte
			for _, b := range buf[:n] {
				if escaped {
					escaped = false
					switch b {
					case 'q', 'Q':
						a.sendData(data)
						quit()
						return
					case 't', 'T':
						if conn := a.current(); conn != nil {
							_ = a.send(conn, func() error { return peerwire.Write(conn, peerwire.Take, nil) })
						}
					case ctrlBracket:
						data = append(data, ctrlBracket)
					default:
						data = append(data, ctrlBracket, b)
					}
					continue
				}
				if b == ctrlBracket {
					escaped = true
					continue
				}
				data = append(data, b)
			}
			a.sendData(data)
		}
		if err != nil || ctx.Err() != nil {
			return
		}
	}
}

func (a *attach) sendData(p []byte) {
	if len(p) == 0 {
		return
	}
	conn := a.current()
	if conn == nil {
		return
	}
	_ = a.send(conn, func() error {
		for rest := p; len(rest) > 0; {
			n := min(len(rest), 16<<10)
			if err := peerwire.Write(conn, peerwire.Data, rest[:n]); err != nil {
				return err
			}
			rest = rest[n:]
		}
		return nil
	})
}
