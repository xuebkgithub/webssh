// Package hold 是会话进程：一个进程持有一个终端会话（到目标主机的 SSH 连接、输出缓冲），
// 主动连到主进程的内部接口，由主进程把浏览器的输入输出转给它。主进程重启、更新期间
// 它继续运行，主进程回来后自己重新连上并从断点续发。
// 约定见 docs/日志与会话持久化方案.md 第 3 节。
package hold

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/localterm"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/resume"
	"github.com/xuebkgithub/webssh/internal/session"
	"github.com/xuebkgithub/webssh/internal/sshx"
)

const (
	// 终端结束后，结果最多等主进程这么久。
	exitLinger = time.Minute
	// 没有指定保留时长时的默认值。
	defaultKeep = 30 * time.Minute
)

// Options 是会话进程的启动参数。
type Options struct {
	Launch ipc.Launch
	// DialDirect 直连目标地址，默认 sshx.DialTCP。
	DialDirect func(ctx context.Context, addr string, timeout time.Duration) (net.Conn, error)
	// StartLocal 启动本机的 shell，默认 localterm.Start。
	StartLocal func(cols, rows int) (localterm.Term, error)
}

// Run 运行会话进程，直到会话结束、主进程要求关闭，或长时间连不上主进程。
func Run(ctx context.Context, opt Options) error {
	if opt.DialDirect == nil {
		opt.DialDirect = sshx.DialTCP
	}
	if opt.StartLocal == nil {
		opt.StartLocal = localterm.Start
	}
	keep := time.Duration(opt.Launch.KeepSeconds) * time.Second
	if keep <= 0 {
		keep = defaultKeep
	}
	h := &holder{opt: opt, keep: keep, logq: make(chan ipc.Msg, 256)}
	store, _ := logx.Open("", nil)
	store.Tap = func(e logx.Entry) {
		select {
		case h.logq <- ipc.Msg{T: "log", Level: e.Level, Component: e.Component, Text: e.Msg, Time: e.Time}:
		default: // 主进程不在时攒不下的日志丢掉
		}
	}
	h.log = logx.Component(store.Logger(), "session")
	if opt.Launch.Kind == ipc.KindProxy {
		return runProxy(ctx, opt, keep, logx.Component(store.Logger(), "tunnel"), h.logq)
	}
	defer h.terminate("会话进程退出")

	lastSeen := time.Now()
	backoff := 200 * time.Millisecond
	for ctx.Err() == nil {
		dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		conn, err := ipc.Dial(dctx, opt.Launch.Socket, ipc.PathSession, nil, opt.Launch.ID, opt.Launch.Token)
		cancel()
		if err != nil {
			sess, exitedAt := h.state()
			switch {
			case sess == nil:
				return errors.New("连不上主进程的内部接口: " + err.Error())
			case !exitedAt.IsZero() && time.Since(exitedAt) > exitLinger:
				return nil
			case time.Since(lastSeen) > keep:
				h.log.Warn("长时间连不上主进程，结束会话", "waited", time.Since(lastSeen))
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 3*time.Second)
			continue
		}
		backoff = 200 * time.Millisecond
		done := h.serve(ctx, conn)
		conn.CloseNow()
		lastSeen = time.Now()
		if done {
			return nil
		}
		if sess, _ := h.state(); sess == nil {
			return errors.New("主进程在会话建立之前断开了")
		}
	}
	return nil
}

type holder struct {
	opt  Options
	keep time.Duration
	log  *slog.Logger
	logq chan ipc.Msg

	mu       sync.Mutex
	pending  *ssh.Client // 已连上目标、还没开终端
	sess     *session.Session
	exitedAt time.Time
	notice   string // 会话还没建立时先记在这里

	// 经出口节点的会话：到出口端会话进程的续传流，和出口节点的 ID。
	rc     *resume.Conn
	rcNode string
}

// setNotice 设置或消除会话的提示。
func (h *holder) setNotice(text string) {
	h.mu.Lock()
	h.notice = text
	sess := h.sess
	h.mu.Unlock()
	if sess != nil {
		sess.SetNotice(text)
	}
}

// state 返回会话（还没开终端时为 nil）和终端结束的时间（还在运行时为零值）。
func (h *holder) state() (*session.Session, time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sess != nil && h.exitedAt.IsZero() && h.sess.Info().Exited {
		h.exitedAt = time.Now()
	}
	return h.sess, h.exitedAt
}

// terminate 结束终端并断开到目标的连接。
func (h *holder) terminate(reason string) {
	h.mu.Lock()
	pending, sess := h.pending, h.sess
	rc, node := h.rc, h.rcNode
	h.pending, h.rc = nil, nil
	h.mu.Unlock()
	// 这时到出口端没有载体的话，结束的消息发不出去，要另外告诉它一声。
	orphan := rc != nil && rc.ID() != "" && rc.Err() == nil && rc.DetachedFor() > 0
	if pending != nil {
		pending.Close()
	}
	if sess != nil {
		sess.Close(reason)
	}
	if orphan {
		h.farewell(rc, node)
	}
}

// farewell 在连接中断期间结束会话时，尽力通知出口端释放它那边的连接；通知不到时，
// 出口端等保留时长到了自己释放。
func (h *holder) farewell(rc *resume.Conn, node string) {
	rc.Close()
	var err error
	// 隧道多半正在重建，试几次。
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		var ws *websocket.Conn
		ws, err = ipc.Dial(ctx, h.opt.Launch.Socket, ipc.PathDial, url.Values{"node": {node}, "resume": {rc.ID()}}, h.opt.Launch.ID, h.opt.Launch.Token)
		if err == nil {
			ws.SetReadLimit(-1)
			err = rc.Farewell(websocket.NetConn(ctx, ws, websocket.MessageBinary), "发起端已关闭会话")
		}
		cancel()
		if err == nil || errors.Is(err, ipc.ErrGone) {
			return
		}
	}
	h.log.Info("没能通知出口节点释放连接，它会在保留时长到了之后自己释放", "node", node, "err", err)
}

// link 是一条到主进程的连接。
type link struct {
	conn *websocket.Conn
	ctx  context.Context
}

func (l *link) send(m ipc.Msg) error {
	b, _ := json.Marshal(m)
	return l.conn.Write(l.ctx, websocket.MessageText, b)
}

func (l *link) data(p []byte) error {
	frame := make([]byte, 0, 1+session.ChunkSize)
	for len(p) > 0 {
		n := min(len(p), session.ChunkSize)
		frame = append(frame[:0], ipc.FrameData)
		frame = append(frame, p[:n]...)
		// 不设超时：主进程读得慢说明浏览器来不及画，这里阻塞就是流量控制。连接断开时 ctx 结束。
		if err := l.conn.Write(l.ctx, websocket.MessageBinary, frame); err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

// serve 在一条连接上服务，直到连接断开或会话结束。返回 true 表示进程应当退出。
func (h *holder) serve(ctx context.Context, conn *websocket.Conn) (done bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := &link{conn: conn, ctx: ctx}

	sess, _ := h.state()
	hello := ipc.Msg{T: "hello", Proto: ipc.Proto, Kind: ipc.KindTerminal, ID: h.opt.Launch.ID, PID: os.Getpid(), State: ipc.StateNew}
	if sess != nil {
		info := sess.Info()
		hello.State, hello.Meta, hello.CreatedAt, hello.Total = ipc.StateRunning, &info.Meta, info.CreatedAt, sess.Total()
		if info.Exited {
			hello.State = ipc.StateExited
		}
	}
	if err := l.send(hello); err != nil {
		return false
	}

	// 读：键盘输入和窗口尺寸直接处理；其余命令交给下面的主循环。
	cmds := make(chan ipc.Msg, 8)
	closed := make(chan struct{})
	go func() {
		defer close(cmds)
		defer cancel()
		for {
			typ, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			cur, _ := h.state()
			if typ == websocket.MessageBinary {
				if len(data) > 1 && data[0] == ipc.FrameData && cur != nil {
					cur.Write(data[1:])
				}
				continue
			}
			var m ipc.Msg
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			switch m.T {
			case "resize":
				if cur != nil {
					cur.Resize(m.Cols, m.Rows)
				}
			case "close":
				// 主循环可能正阻塞在写数据上，所以在这里直接处理。
				h.terminate("主进程要求关闭")
				close(closed)
				return
			default:
				select {
				case cmds <- m:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	wasClosed := func() bool {
		select {
		case <-closed:
			return true
		default:
			return false
		}
	}

	// 建立阶段：按主进程的要求逐条路径去连，连上后开终端。
	for sess == nil {
		m, ok := <-cmds
		if !ok {
			return wasClosed()
		}
		switch m.T {
		case "connect":
			presented, err := h.attempt(ctx, m)
			reply := ipc.Msg{T: "result", OK: err == nil, Presented: presented}
			if err != nil {
				reply.Err = ipc.EncodeError(err)
			}
			if l.send(reply) != nil {
				return false
			}
		case "start":
			var err error
			sess, err = h.start(m)
			reply := ipc.Msg{T: "started", OK: err == nil}
			if err != nil {
				reply.Err = &ipc.Error{Kind: "other", Message: err.Error()}
			}
			if l.send(reply) != nil {
				return false
			}
		}
	}

	// 运行阶段：等主进程说从哪里续，然后重放缓冲里的输出，再转发实时输出。
	var from int64
	for {
		m, ok := <-cmds
		if !ok {
			return wasClosed()
		}
		if m.T == "resume" {
			from = m.From
			break
		}
	}
	sub, replay, base, err := sess.AttachFrom(from)
	if err != nil {
		return true
	}
	defer sub.Detach()
	if l.send(ipc.Msg{T: "replay", Base: base}) != nil {
		return false
	}
	var sent int64
	push := func(p []byte) bool {
		if l.data(p) != nil {
			return false
		}
		sent += int64(len(p))
		sub.Ack(sent)
		return true
	}
	if !push(replay) {
		return wasClosed()
	}
	for {
		select {
		case <-ctx.Done():
			return wasClosed()
		case _, ok := <-cmds:
			if !ok {
				return wasClosed()
			}
		case m := <-h.logq:
			if l.send(m) != nil {
				return wasClosed()
			}
		case ev := <-sub.C:
			switch {
			case ev.Data != nil:
				if !push(ev.Data) {
					return wasClosed()
				}
			case ev.Notice != nil:
				if l.send(ipc.Msg{T: "notice", Text: *ev.Notice}) != nil {
					return wasClosed()
				}
			case ev.Exit != nil:
				h.flushLogs(l)
				if l.send(ipc.Msg{T: "exit", Code: ev.Exit.ExitCode, Error: ev.Exit.ExitError}) != nil {
					return false
				}
				// 正常关闭握手，确保结果送到了主进程。
				conn.Close(websocket.StatusNormalClosure, "exit")
				return true
			case ev.Kicked:
				// 主进程读得太慢被断开：重新连接，从它已经收到的位置续发。
				return false
			}
		}
	}
}

func (h *holder) flushLogs(l *link) {
	for {
		select {
		case m := <-h.logq:
			if l.send(m) != nil {
				return
			}
		default:
			return
		}
	}
}

// attempt 按主进程给的路径连一次目标，完成 SSH 握手和登录。凭据用完即弃，不保留。
func (h *holder) attempt(ctx context.Context, m ipc.Msg) (presented string, err error) {
	h.mu.Lock()
	old := h.pending
	h.pending = nil
	h.mu.Unlock()
	if old != nil {
		old.Close()
	}
	var conn net.Conn
	if m.Ticket != "" {
		// 经出口节点：流由主进程拨好，这里凭票取来。它的寿命独立于这条控制连接。
		ws, derr := ipc.Dial(ctx, h.opt.Launch.Socket, ipc.PathDial, url.Values{"ticket": {m.Ticket}}, h.opt.Launch.ID, h.opt.Launch.Token)
		if derr != nil {
			return "", errors.New("取不到主进程拨好的连接: " + derr.Error())
		}
		ws.SetReadLimit(-1)
		conn = websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
		if m.Resumable {
			// 票对应的是到出口端会话进程的载体。在它上面跑续传协议，SSH 用的是那条
			// 断了能接着用的流。
			rc := resume.NewInitiator()
			go h.carry(rc, m.Node, conn)
			select {
			case <-rc.Attached():
			case <-rc.Done():
				return "", fmt.Errorf("%w: 和出口节点握手失败（%v）", sshx.ErrUnreachable, rc.Err())
			case <-ctx.Done():
				rc.Close()
				return "", ctx.Err()
			}
			conn = rc
		}
	} else {
		conn, err = h.opt.DialDirect(ctx, m.Addr, time.Duration(m.TimeoutMs)*time.Millisecond)
		if err != nil {
			return "", err
		}
	}
	client, presented, err := sshx.Connect(ctx, conn, m.Addr, sshx.Target{User: m.User, Password: m.Password,
		PrivateKey: m.PrivateKey, Passphrase: m.Passphrase, KnownHostKey: m.KnownHostKey, AcceptFingerprint: m.AcceptFingerprint})
	if err != nil {
		return presented, err
	}
	h.mu.Lock()
	h.pending = client
	h.mu.Unlock()
	return presented, nil
}

// start 在刚连好的连接上开终端，会话从此开始。
func (h *holder) start(m ipc.Msg) (*session.Session, error) {
	h.mu.Lock()
	client := h.pending
	h.pending = nil
	h.mu.Unlock()
	var shell session.Terminal
	if m.Remote {
		if client != nil {
			client.Close()
		}
		// 终端在另一台 Agent 上：票对应的是到那边会话进程的载体。
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		ws, err := ipc.Dial(ctx, h.opt.Launch.Socket, ipc.PathDial, url.Values{"ticket": {m.Ticket}}, h.opt.Launch.ID, h.opt.Launch.Token)
		if err != nil {
			return nil, errors.New("取不到主进程拨好的连接: " + err.Error())
		}
		ws.SetReadLimit(-1)
		rc := resume.NewInitiator()
		go h.carry(rc, m.Node, websocket.NetConn(context.Background(), ws, websocket.MessageBinary))
		select {
		case <-rc.Attached():
		case <-rc.Done():
			return nil, fmt.Errorf("和对端握手失败（%v）", rc.Err())
		case <-ctx.Done():
			rc.Close()
			return nil, errors.New("和对端握手超时")
		}
		term := newRemoteTerm(rc)
		term.Resize(m.Cols, m.Rows)
		shell = term
	} else if m.Local {
		if client != nil {
			client.Close()
		}
		term, err := h.opt.StartLocal(m.Cols, m.Rows)
		if err != nil {
			return nil, err
		}
		shell = term
	} else {
		if client == nil {
			return nil, errors.New("还没有连上目标")
		}
		sh, err := sshx.StartShell(client, m.Cols, m.Rows)
		if err != nil {
			client.Close()
			return nil, err
		}
		shell = sh
	}
	meta := session.Meta{Cols: m.Cols, Rows: m.Rows}
	if m.Meta != nil {
		meta = *m.Meta
	}
	sess := session.New(h.opt.Launch.ID, time.Now(), shell, meta, h.log)
	h.mu.Lock()
	h.sess = sess
	notice := h.notice
	h.mu.Unlock()
	if notice != "" {
		sess.SetNotice(notice)
	}
	return sess, nil
}

// carry 给一条续传流供应载体：先用主进程拨好的那条，断了就向主进程要新的，
// 直到这条流结束，或者断开的时间超过了保留时长。
func (h *holder) carry(rc *resume.Conn, node string, first net.Conn) {
	h.mu.Lock()
	h.rc, h.rcNode = rc, node
	h.mu.Unlock()
	err := rc.Serve(first)
	if rc.ID() == "" {
		// 第一次握手都没有完成。
		rc.Abort(err)
		return
	}
	backoff := 500 * time.Millisecond
	reason := "正在重新接上"
	announced := false
	for {
		select {
		case <-rc.Done():
			h.setNotice("")
			return
		default:
		}
		lost := rc.DetachedFor()
		if lost > h.keep {
			h.log.Warn("到出口节点的连接中断太久，放弃", "node", node, "lost", lost.Round(time.Second))
			rc.Abort(errors.New("到出口节点的连接中断太久"))
			h.setNotice("")
			return
		}
		if !announced {
			announced = true
			h.log.Warn("到出口节点的连接中断，会话保留，正在重新接上", "node", node, "err", err)
		}
		h.setNotice("到出口节点的连接中断，" + reason + "…（会话还在，接上后继续）")
		select {
		case <-rc.Done():
			continue
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 5*time.Second)

		dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		ws, derr := ipc.Dial(dctx, h.opt.Launch.Socket, ipc.PathDial, url.Values{"node": {node}, "resume": {rc.ID()}}, h.opt.Launch.ID, h.opt.Launch.Token)
		cancel()
		if derr != nil {
			var de *ipc.DialError
			switch {
			case errors.Is(derr, ipc.ErrGone):
				h.log.Warn("出口端已经没有这条连接，无法续传", "node", node)
				rc.Abort(errors.New("出口节点上的连接已不存在（它重启过，或保留时间已过）"))
				h.setNotice("")
				return
			case errors.As(derr, &de):
				reason = de.Message + "，稍后重试"
			default:
				reason = "等待 Agent 主进程"
			}
			err = derr
			continue
		}
		ws.SetReadLimit(-1)
		started := time.Now()
		go func() {
			select {
			case <-rc.Attached():
				h.log.Info("到出口节点的连接已重新接上，会话继续", "node", node, "lost", lost.Round(time.Millisecond))
				h.setNotice("")
			case <-time.After(20 * time.Second):
			}
		}()
		err = rc.Serve(websocket.NetConn(context.Background(), ws, websocket.MessageBinary))
		if time.Since(started) > 10*time.Second {
			backoff, announced = 500*time.Millisecond, false
		}
		reason = "正在重新接上"
	}
}
