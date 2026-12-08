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
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/files"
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
	h := &holder{opt: opt, keep: keep, logq: make(chan ipc.Msg, 2048), busyCh: make(chan struct{}, 1), peerCh: make(chan struct{}, 1)}
	store, _ := logx.Open("", nil)
	store.Tap = func(e logx.Entry) {
		select {
		case h.logq <- ipc.Msg{T: "log", Level: e.Level, Component: e.Component, Text: e.Msg, Time: e.Time, Machine: e.Machine, MachineName: e.MachineName}:
		default: // 主进程不在时攒不下的日志丢掉
		}
	}
	h.log = logx.Component(store.Logger(), "session")
	h.flog = logx.Component(store.Logger(), "files")
	if opt.Launch.Kind == ipc.KindProxy {
		return runProxy(ctx, opt, keep, logx.Component(store.Logger(), "tunnel"), h.flog, h.logq)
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
			case h.busy.Load():
				// 有传输任务在跑：主进程不在也接着传，传完再按保留时长算。
				lastSeen = time.Now()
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

	// 文件会话：文件接口的监听，主进程交来的流都送进这里；ep 是它的端点。
	files *files.Listener
	ep    *files.Endpoint
	// 文件会话里有没有不靠浏览器也在跑的传输任务；变化时往 busyCh 里放一个信号。
	busy   atomic.Bool
	busyCh chan struct{}
	flog   *slog.Logger

	// 经出口节点的连接：到出口端会话进程的续传流，和各自的出口节点。文件会话为了
	// 跨主机复制再连别的主机时会有不止一条。
	rcs []carried

	// 接入另一台 Agent 上的会话时：终端，以及它最近报告的角色和尺寸。变化时往 peerCh 里放
	// 一个信号，由到主进程的那条连接转告；主进程重启后连回来时再说一遍。
	peer     *peerTerm
	peerCtl  [2]bool // 本机在对方那里是不是控制端、对方的会话有没有控制端
	peerSize [2]int
	peerCh   chan struct{}
}

// peerChanged 记下对方告知的状态并通知主进程。
func (h *holder) peerChanged(set func()) {
	h.mu.Lock()
	set()
	h.mu.Unlock()
	select {
	case h.peerCh <- struct{}{}:
	default:
	}
}

// startPeer 接入另一台 Agent 上的会话 m.Attach。流由主进程现拨，断了再向它要。
func (h *holder) startPeer(m ipc.Msg) (*peerTerm, error) {
	l := h.opt.Launch
	dial := func(ctx context.Context, from int64) (net.Conn, error) {
		q := url.Values{"node": {m.Node}, "attach": {m.Attach}, "from": {strconv.FormatInt(from, 10)}, "client": {l.ID}}
		ws, err := ipc.Dial(ctx, l.Socket, ipc.PathDial, q, l.ID, l.Token)
		if err != nil {
			var de *ipc.DialError
			switch {
			case errors.Is(err, ipc.ErrGone):
				return nil, &peerFinal{reason: "对方的会话已不存在"}
			case errors.As(err, &de) && (de.Status == http.StatusForbidden || de.Status == http.StatusUpgradeRequired):
				return nil, &peerFinal{reason: de.Message}
			}
			return nil, err
		}
		ws.SetReadLimit(-1)
		return websocket.NetConn(context.Background(), ws, websocket.MessageBinary), nil
	}
	ev := peerEvents{
		control: func(you, held bool) { h.peerChanged(func() { h.peerCtl = [2]bool{you, held} }) },
		size:    func(cols, rows int) { h.peerChanged(func() { h.peerSize = [2]int{cols, rows} }) },
		notice:  h.setNotice,
	}
	term, err := newPeerTerm(dial, ev, h.keep)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.peer = term
	h.mu.Unlock()
	return term, nil
}

type carried struct {
	rc   *resume.Conn
	node string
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
	rcs := h.rcs
	h.pending, h.rcs = nil, nil
	h.mu.Unlock()
	// 这时到出口端没有载体的话，结束的消息发不出去，要另外告诉它一声。
	var orphans []carried
	for _, c := range rcs {
		if c.rc.ID() != "" && c.rc.Err() == nil && c.rc.DetachedFor() > 0 {
			orphans = append(orphans, c)
		}
	}
	if pending != nil {
		pending.Close()
	}
	if sess != nil {
		sess.Close(reason)
	}
	for _, c := range orphans {
		h.farewell(c.rc, c.node)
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
	if h.busy.Load() {
		// 主进程重启过：把"有任务在跑"再告诉它一遍。
		select {
		case h.busyCh <- struct{}{}:
		default:
		}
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
			case "take":
				h.mu.Lock()
				peer := h.peer
				h.mu.Unlock()
				if peer != nil {
					go peer.TakeControl()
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
	statsTick := time.NewTicker(2 * time.Second)
	defer statsTick.Stop()
	var lastRTT time.Duration
	h.mu.Lock()
	peering := h.peer != nil
	h.mu.Unlock()
	if peering {
		// 这条到主进程的连接是新的（刚接入，或主进程重启后连回来）：把角色和尺寸说一遍。
		select {
		case h.peerCh <- struct{}{}:
		default:
		}
	}
	for {
		select {
		case <-ctx.Done():
			return wasClosed()
		case <-h.peerCh:
			h.mu.Lock()
			ctl, size := h.peerCtl, h.peerSize
			h.mu.Unlock()
			if l.send(ipc.Msg{T: "control", You: ctl[0], Held: ctl[1]}) != nil {
				return wasClosed()
			}
			if size[0] > 0 && l.send(ipc.Msg{T: "size", Cols: size[0], Rows: size[1]}) != nil {
				return wasClosed()
			}
		case m, ok := <-cmds:
			if !ok {
				return wasClosed()
			}
			switch m.T {
			case "carrier":
				go h.fetchCarrier(m.Ticket)
			case "connect":
				// 文件会话为了跨主机复制再连一台主机。连接要花时间，不占着这个循环；
				// 主进程一次只发一条，连好的连接等着随后的 peer。
				go func() {
					presented, err := h.attempt(ctx, m)
					reply := ipc.Msg{T: "result", OK: err == nil, Presented: presented}
					if err != nil {
						reply.Err = ipc.EncodeError(err)
					}
					l.send(reply)
				}()
			case "peer":
				go func() {
					err := h.addPeer(m)
					reply := ipc.Msg{T: "peered", OK: err == nil}
					if err != nil {
						reply.Err = &ipc.Error{Kind: "other", Message: err.Error()}
					}
					l.send(reply)
				}()
			case "unpeer":
				h.mu.Lock()
				ep := h.ep
				h.mu.Unlock()
				if ep != nil {
					ep.DropPeer(m.Peer)
				}
			}
		case m := <-h.logq:
			if l.send(m) != nil {
				return wasClosed()
			}
		case <-h.busyCh:
			if l.send(ipc.Msg{T: "busy", OK: h.busy.Load()}) != nil {
				return wasClosed()
			}
		case <-statsTick.C:
			// 延迟变了才说。旧版本的主进程不认得这条消息，会忽略。
			if cur, _ := h.state(); cur != nil {
				if rtt := cur.Stats().RTT; rtt > 0 && rtt != lastRTT {
					lastRTT = rtt
					if l.send(ipc.Msg{T: "stats", RTTUs: rtt.Microseconds()}) != nil {
						return wasClosed()
					}
				}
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

// fetchCarrier 凭票向主进程取一条流，交给文件接口。主进程在这条流上发 HTTP 请求。
func (h *holder) fetchCarrier(ticket string) {
	h.mu.Lock()
	ln := h.files
	h.mu.Unlock()
	if ln == nil || ticket == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, err := ipc.Dial(ctx, h.opt.Launch.Socket, ipc.PathDial, url.Values{"ticket": {ticket}}, h.opt.Launch.ID, h.opt.Launch.Token)
	if err != nil {
		h.log.Warn("取不到主进程交来的流", "err", err)
		return
	}
	ws.SetReadLimit(-1)
	ln.Deliver(websocket.NetConn(context.Background(), ws, websocket.MessageBinary))
}

// addPeer 把刚连好的连接（或本机磁盘）登记成文件会话里传输任务的来源。
func (h *holder) addPeer(m ipc.Msg) error {
	h.mu.Lock()
	ep, client := h.ep, h.pending
	h.pending = nil
	h.mu.Unlock()
	if ep == nil {
		if client != nil {
			client.Close()
		}
		return errors.New("这不是文件会话")
	}
	if m.Local {
		if client != nil {
			client.Close()
		}
		return ep.AddLocalPeer(m.PeerName)
	}
	if m.Remote {
		// 来源是另一台 Agent 的磁盘。
		if client != nil {
			client.Close()
		}
		rc, err := h.remoteStream(m, "到来源（"+m.PeerName+"）的连接")
		if err != nil {
			return err
		}
		return ep.AddStreamPeer(m.Peer, m.PeerName, rc)
	}
	if client == nil {
		return errors.New("还没有连上来源")
	}
	return ep.AddPeer(m.Peer, m.PeerName, client)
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
			go h.carry(rc, m.Node, conn, "")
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
	var rc *resume.Conn
	if m.Remote {
		if client != nil {
			client.Close()
			client = nil
		}
		// 终端或磁盘在另一台 Agent 上：票对应的是到那边会话进程的载体。
		var err error
		if rc, err = h.remoteStream(m, ""); err != nil {
			return nil, err
		}
	}
	if m.Attach != "" {
		if client != nil {
			_ = client.Close()
		}
		// 终端是另一台 Agent 上正在运行的会话。
		term, err := h.startPeer(m)
		if err != nil {
			return nil, err
		}
		shell = term
	} else if m.Remote && !m.Files {
		term := newRemoteTerm(rc)
		term.Resize(m.Cols, m.Rows)
		shell = term
	} else if m.Local && !m.Files {
		if client != nil {
			client.Close()
		}
		term, err := h.opt.StartLocal(m.Cols, m.Rows)
		if err != nil {
			return nil, err
		}
		shell = term
	} else if m.Files {
		if client == nil && !m.Local && !m.Remote {
			return nil, errors.New("还没有连上目标")
		}
		fopt := files.Options{Log: h.flog, JobsDir: m.JobsDir, Key: m.JobKey, Owner: h.opt.Launch.ID, Adopt: m.Adopt,
			OnBusy: func(b bool) {
				h.busy.Store(b)
				select {
				case h.busyCh <- struct{}{}:
				default:
				}
			}}
		if m.Meta != nil {
			fopt.Name = m.Meta.Title
		}
		var ep *files.Endpoint
		var err error
		if m.Remote {
			// 另一台 Agent 的磁盘：那边在这条续传流上提供 SFTP 服务。
			fopt.Lost = "那台 Agent 结束了文件访问，或者到它的连接中断太久"
			ep, err = files.OpenStream(rc, fopt)
		} else if m.Local {
			// 本机磁盘：不经 SSH。
			if client != nil {
				client.Close()
			}
			ep, err = files.OpenLocal(fopt)
		} else if ep, err = files.Open(client, fopt); err != nil {
			client.Close()
		}
		if err != nil {
			return nil, err
		}
		// 文件接口跟着这个进程，不跟着某一条到主进程的连接：主进程重启后接着用。
		ln := files.NewListener()
		go (&http.Server{Handler: ep.Handler()}).Serve(ln)
		go func() {
			<-ep.Done()
			ln.Close()
		}()
		h.mu.Lock()
		h.files, h.ep = ln, ep
		h.mu.Unlock()
		shell = files.Term{E: ep}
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

// remoteStream 凭票取来主进程拨好的、到另一台 Agent 会话进程的载体，在上面建一条续传流。
// what 是这条连接在提示里的说法，空用"到出口节点的连接"。
func (h *holder) remoteStream(m ipc.Msg, what string) (*resume.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ws, err := ipc.Dial(ctx, h.opt.Launch.Socket, ipc.PathDial, url.Values{"ticket": {m.Ticket}}, h.opt.Launch.ID, h.opt.Launch.Token)
	if err != nil {
		return nil, errors.New("取不到主进程拨好的连接: " + err.Error())
	}
	ws.SetReadLimit(-1)
	rc := resume.NewInitiator()
	go h.carry(rc, m.Node, websocket.NetConn(context.Background(), ws, websocket.MessageBinary), what)
	select {
	case <-rc.Attached():
	case <-rc.Done():
		return nil, fmt.Errorf("和对端握手失败（%v）", rc.Err())
	case <-ctx.Done():
		rc.Close()
		return nil, errors.New("和对端握手超时")
	}
	return rc, nil
}

// carry 给一条续传流供应载体：先用主进程拨好的那条，断了就向主进程要新的，
// 直到这条流结束，或者断开的时间超过了保留时长。
func (h *holder) carry(rc *resume.Conn, node string, first net.Conn, what string) {
	if what == "" {
		what = "到出口节点的连接"
	}
	h.mu.Lock()
	h.rcs = append(h.rcs, carried{rc, node})
	h.mu.Unlock()
	defer func() {
		// 这条流结束了，不用再记着。
		h.mu.Lock()
		for i, c := range h.rcs {
			if c.rc == rc {
				h.rcs = append(h.rcs[:i], h.rcs[i+1:]...)
				break
			}
		}
		h.mu.Unlock()
	}()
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
			h.log.Warn(what+"中断太久，放弃", "node", node, "lost", lost.Round(time.Second))
			rc.Abort(errors.New(what + "中断太久"))
			h.setNotice("")
			return
		}
		if !announced {
			announced = true
			h.log.Warn(what+"中断，会话保留，正在重新接上", "node", node, "err", err)
		}
		h.setNotice(what + "中断，" + reason + "…（会话还在，接上后继续）")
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
