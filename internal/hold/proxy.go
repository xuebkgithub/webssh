package hold

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/xuebkgithub/webssh/internal/files"
	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/resume"
)

// 出口端的会话进程：替另一台 Agent 持有一条到目标主机的 TCP 连接。发起端的会话进程
// 经隧道和它之间跑续传协议；隧道断开、两边的主进程重启期间，这条 TCP 连接留着，
// 发起端回来后接着用。约定见 docs/日志与会话持久化方案.md 第 3.2 节。

const (
	// 目标连上之后，发起端的第一条载体要在这么久之内到。
	proxyFirstCarrier = 30 * time.Second
	// 目标主机断开、剩下的数据也都送到之后，再等发起端这么久就退出。
	proxyDrainLinger = 30 * time.Second
)

type proxy struct {
	opt  Options
	keep time.Duration
	log  *slog.Logger
	flog *slog.Logger // 文件操作的日志
	logq chan ipc.Msg

	mu      sync.Mutex
	rc      *resume.Conn
	target  net.Conn
	addr    string
	created time.Time
	// targetGone 是目标主机断开的时间，还连着时为零值。
	targetGone   time.Time
	attachedOnce bool
	// shell 表示持有的不是到目标主机的连接，而是本机的终端。
	shell bool
	// fserve 表示持有的是本机磁盘的 SFTP 服务（别的 Agent 在读写本机的文件）。
	fserve bool
	// client 表示这条连接是远程客户端要的，不是别的 Agent 要的。
	client bool
}

func runProxy(ctx context.Context, opt Options, keep time.Duration, log, flog *slog.Logger, logq chan ipc.Msg) error {
	p := &proxy{opt: opt, keep: keep, log: log, flog: flog, logq: logq}
	defer p.shutdown()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	lastSeen := time.Now()
	backoff := 200 * time.Millisecond
	for ctx.Err() == nil {
		dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
		conn, err := ipc.Dial(dctx, opt.Launch.Socket, ipc.PathSession, nil, opt.Launch.ID, opt.Launch.Token)
		dcancel()
		if err != nil {
			rc := p.conn()
			switch {
			case rc == nil:
				return errors.New("连不上主进程的内部接口: " + err.Error())
			case p.finished():
				return nil
			case time.Since(lastSeen) > keep:
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			case <-rc.Done():
				return nil
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 3*time.Second)
			continue
		}
		backoff = 200 * time.Millisecond
		done := p.serve(ctx, conn)
		conn.CloseNow()
		lastSeen = time.Now()
		if done {
			return nil
		}
		if p.conn() == nil {
			return errors.New("主进程在连接建立之前断开了")
		}
	}
	return nil
}

func (p *proxy) conn() *resume.Conn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rc
}

func (p *proxy) shutdown() {
	p.mu.Lock()
	rc, target := p.rc, p.target
	p.mu.Unlock()
	if rc != nil {
		rc.Close()
	}
	if target != nil {
		target.Close()
	}
}

// finished 判断这条连接是否已经没有保留的必要。
func (p *proxy) finished() bool {
	p.mu.Lock()
	rc, created, gone := p.rc, p.created, p.targetGone
	p.mu.Unlock()
	if rc == nil {
		return false
	}
	select {
	case <-rc.Done():
		return true
	default:
	}
	lost := rc.DetachedFor()
	switch {
	case lost > p.keep:
		p.log.Info("发起端没有再回来，结束代理的连接", "target", p.addr, "waited", lost.Round(time.Second))
		return true
	case !p.everAttached() && time.Since(created) > proxyFirstCarrier:
		p.log.Warn("发起端没有来取这条连接，结束", "target", p.addr)
		return true
	case !gone.IsZero() && lost == 0 && rc.Idle() && time.Since(gone) > proxyDrainLinger:
		return true
	}
	return false
}

func (p *proxy) everAttached() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.attachedOnce
}

// serve 在一条到主进程的连接上服务。返回 true 表示进程应当退出。
func (p *proxy) serve(ctx context.Context, conn *websocket.Conn) (done bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := &link{conn: conn, ctx: ctx}
	state := ipc.StateNew
	rc := p.conn()
	if rc != nil {
		state = ipc.StateRunning
	}
	p.mu.Lock()
	isShell, isFiles, isClient := p.shell, p.fserve, p.client
	p.mu.Unlock()
	if l.send(ipc.Msg{T: "hello", Proto: ipc.Proto, Kind: ipc.KindProxy, ID: p.opt.Launch.ID, PID: os.Getpid(), State: state, Local: isShell || isFiles, Files: isFiles, Client: isClient}) != nil {
		return false
	}

	msgs := make(chan ipc.Msg, 8)
	go func() {
		defer close(msgs)
		for {
			typ, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var m ipc.Msg
			if typ != websocket.MessageText || json.Unmarshal(data, &m) != nil {
				continue
			}
			select {
			case msgs <- m:
			case <-ctx.Done():
				return
			}
		}
	}()

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		var rcDone <-chan struct{}
		if rc = p.conn(); rc != nil {
			rcDone = rc.Done()
		}
		select {
		case <-ctx.Done():
			return false
		case <-rcDone:
			p.flush(l)
			return true
		case <-tick.C:
			if p.finished() {
				p.flush(l)
				return true
			}
		case m := <-p.logq:
			if l.send(m) != nil {
				return false
			}
		case m, ok := <-msgs:
			if !ok {
				return false
			}
			switch m.T {
			case "connect":
				err := p.connect(ctx, m)
				reply := ipc.Msg{T: "result", OK: err == nil}
				if err != nil {
					reply.Err = ipc.EncodeError(err)
				}
				if l.send(reply) != nil {
					return false
				}
			case "carrier":
				if rc := p.conn(); rc != nil {
					go p.carrier(rc, m.Ticket)
				}
			case "close":
				return true
			}
		}
	}
}

func (p *proxy) flush(l *link) {
	for {
		select {
		case m := <-p.logq:
			if l.send(m) != nil {
				return
			}
		default:
			return
		}
	}
}

// connect 连到目标主机。之后两个方向的数据都经续传流走。
func (p *proxy) connect(ctx context.Context, m ipc.Msg) error {
	if p.conn() != nil {
		return errors.New("已经连上目标")
	}
	if m.Local || m.Files {
		p.mu.Lock()
		p.client = m.Client
		p.mu.Unlock()
	}
	if m.Files {
		// 别的 Agent 要读写本机的磁盘：在续传流上提供 SFTP 服务。
		rc := resume.NewAcceptor(p.opt.Launch.ID)
		p.mu.Lock()
		p.rc, p.addr, p.created, p.fserve = rc, "本机磁盘", time.Now(), true
		p.mu.Unlock()
		go func() {
			err := files.Serve(rc, p.flog.With("by", "其他 Agent", "id", p.opt.Launch.ID))
			p.mu.Lock()
			p.targetGone = time.Now()
			p.mu.Unlock()
			if err != nil {
				p.log.Info("本机磁盘的文件服务结束", "err", err)
			}
		}()
		return nil
	}
	if m.Local {
		// 远程终端：打开的是本机的 shell。
		term, err := p.opt.StartLocal(m.Cols, m.Rows)
		if err != nil {
			return err
		}
		rc := resume.NewAcceptor(p.opt.Launch.ID)
		p.mu.Lock()
		p.rc, p.addr, p.created, p.shell = rc, "本机终端", time.Now(), true
		p.mu.Unlock()
		go func() {
			serveShell(term, rc)
			p.mu.Lock()
			p.targetGone = time.Now()
			p.mu.Unlock()
		}()
		return nil
	}
	timeout := time.Duration(m.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	target, err := p.opt.DialDirect(ctx, m.Addr, timeout)
	if err != nil {
		return err
	}
	rc := resume.NewAcceptor(p.opt.Launch.ID)
	p.mu.Lock()
	p.rc, p.target, p.addr, p.created = rc, target, m.Addr, time.Now()
	p.mu.Unlock()

	// 目标 → 发起端。目标断开后，已经读到的数据照常送达，然后告诉对方不会再有。
	go func() {
		_, err := io.Copy(rc, target)
		p.mu.Lock()
		p.targetGone = time.Now()
		p.mu.Unlock()
		select {
		case <-rc.Done():
		default:
			p.log.Info("目标主机断开了连接", "target", m.Addr, "err", err)
		}
		rc.CloseWrite()
	}()
	// 发起端 → 目标。
	go func() {
		io.Copy(target, rc)
		target.Close()
	}()
	return nil
}

// carrier 取来主进程交过来的一条载体，在上面服务到它断开。
func (p *proxy) carrier(rc *resume.Conn, ticket string) {
	dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	ws, err := ipc.Dial(dctx, p.opt.Launch.Socket, ipc.PathDial, url.Values{"ticket": {ticket}}, p.opt.Launch.ID, p.opt.Launch.Token)
	cancel()
	if err != nil {
		p.log.Warn("取不到主进程交来的连接", "err", err)
		return
	}
	ws.SetReadLimit(-1)
	p.mu.Lock()
	first := !p.attachedOnce
	p.mu.Unlock()
	go func() {
		select {
		case <-rc.Attached():
			p.mu.Lock()
			p.attachedOnce = true
			p.mu.Unlock()
			if !first {
				p.log.Info("发起端已重新接上，代理的连接继续", "target", p.addr)
			}
		case <-time.After(20 * time.Second):
		}
	}()
	err = rc.Serve(websocket.NetConn(context.Background(), ws, websocket.MessageBinary))
	select {
	case <-rc.Done():
	default:
		if !errors.Is(err, resume.ErrReplaced) {
			p.log.Info("到发起端的连接断开，保留到目标主机的连接等它回来", "target", p.addr, "err", err)
		}
	}
}
