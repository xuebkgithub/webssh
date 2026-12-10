package webapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/xuebkgithub/webssh/internal/hold"
	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/session"
)

// 主进程一侧的内部接口：会话进程连上来之后，这里把它包成 session.Terminal，
// 其余代码（会话管理、浏览器的终端流）不知道终端其实在另一个进程里。
// 约定见 docs/日志与会话持久化方案.md 第 3 节。

const (
	// 会话进程启动后要在这么久之内连上来。
	holderStartTimeout = 15 * time.Second
	// 连接断开后等会话进程重连这么久，等不到就当它已经不在了。
	holderGoneAfter = 20 * time.Second
	// 主进程替会话进程攒着、还没被会话管理读走的输出上限。超过就不再读内部连接，
	// 压力经套接字传回会话进程。
	holderBuffer = 512 << 10
	ticketTTL    = 20 * time.Second
)

var errHolderLost = errors.New("webapi: 会话进程失去联系")

// internalState 是内部接口的状态。
type internalState struct {
	once   sync.Once
	err    error
	ln     net.Listener
	socket string
	secret []byte

	mu      sync.Mutex
	links   map[string]*holderLink
	proxies map[string]*proxyLink // 本机作为出口节点时，替别人持有连接的会话进程
	tickets map[string]net.Conn
	// ended 记住本次运行里已经关闭的会话。它的会话进程当时若正好没连着，
	// 之后连回来时要让它退出，而不是当成上次运行留下的会话接回来。
	ended map[string]bool
}

// ListenInternal 开始监听内部接口。主进程启动时调用它，这样上一次运行留下的会话进程
// 能马上连回来；没有调用过时，在第一次建立会话时自动监听。
func (s *Server) ListenInternal() error {
	in := &s.internal
	in.once.Do(func() {
		in.links, in.tickets, in.ended = map[string]*holderLink{}, map[string]net.Conn{}, map[string]bool{}
		in.proxies = map[string]*proxyLink{}
		if in.secret, in.err = ipc.LoadSecret(s.cfg.Dir()); in.err != nil {
			return
		}
		in.socket = ipc.SocketPath(s.cfg.Dir())
		// 上次运行留下的套接字文件已经没有人在听，删掉才能重新绑定。
		os.Remove(in.socket)
		if in.ln, in.err = net.Listen("unix", in.socket); in.err != nil {
			in.err = fmt.Errorf("内部接口无法监听 %s: %w", in.socket, in.err)
			return
		}
		os.Chmod(in.socket, 0o600)
		mux := http.NewServeMux()
		mux.HandleFunc("GET "+ipc.PathSession, s.handleInternalSession)
		mux.HandleFunc("GET "+ipc.PathDial, s.handleInternalDial)
		mux.Handle(ipc.PathAdmin+"/", s.adminHandler())
		go (&http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}).Serve(in.ln)
		s.sessLog.Info("内部接口已监听", "socket", in.socket)
	})
	return in.err
}

func (s *Server) closeInternal() {
	in := &s.internal
	in.once.Do(func() { in.err = errors.New("已关闭") })
	if in.ln != nil {
		in.ln.Close()
		os.Remove(in.socket)
	}
	in.mu.Lock()
	for _, c := range in.tickets {
		c.Close()
	}
	in.tickets = map[string]net.Conn{}
	in.mu.Unlock()
}

// internalAuth 校验内部请求带的会话 ID 和令牌。
func (s *Server) internalAuth(r *http.Request) (id string, ok bool) {
	id = r.Header.Get("X-WebSSH-Session")
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return id, id != "" && ipc.CheckToken(s.internal.secret, id, token)
}

// handleInternalSession 是会话进程的控制与终端流。一个会话同时只有一条，新的顶替旧的。
func (s *Server) handleInternalSession(w http.ResponseWriter, r *http.Request) {
	id, ok := s.internalAuth(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	hctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	_, data, err := conn.Read(hctx)
	cancel()
	var hello ipc.Msg
	if err != nil || json.Unmarshal(data, &hello) != nil || hello.T != "hello" || hello.ID != id {
		return
	}
	if hello.Proto < ipc.MinProto || hello.Proto > ipc.Proto {
		s.sessLog.Warn("会话进程的接口版本不受支持", "session", id, "proto", hello.Proto)
		conn.Close(websocket.StatusCode(4400), "PROTO_UNSUPPORTED")
		return
	}

	if hello.Kind == ipc.KindProxy {
		s.serveProxyLink(r.Context(), conn, id, hello)
		return
	}

	in := &s.internal
	in.mu.Lock()
	link := in.links[id]
	adopt := false
	switch {
	case hello.State == ipc.StateNew:
		if link == nil || link.isStarted() {
			in.mu.Unlock()
			conn.Close(websocket.StatusCode(4404), "UNKNOWN_SESSION")
			return
		}
	case link == nil:
		if in.ended[id] {
			in.mu.Unlock()
			b, _ := json.Marshal(ipc.Msg{T: "close"})
			conn.Write(r.Context(), websocket.MessageText, b)
			conn.Close(websocket.StatusNormalClosure, "closed")
			return
		}
		// 主进程重启过：这个会话进程是上一次运行留下的，把它接回来。
		if hello.Meta == nil {
			in.mu.Unlock()
			return
		}
		link = newHolderLink(s, id)
		link.started, link.pid = true, hello.PID
		in.links[id] = link
		adopt = true
	}
	in.mu.Unlock()

	link.bind(conn, hello.PID)
	link.proto.Store(int32(hello.Proto))
	if adopt {
		created := hello.CreatedAt
		if created.IsZero() {
			created = time.Now()
		}
		sess := s.sessions.AddWithID(id, created, link, *hello.Meta)
		if hello.Meta.Peer != "" {
			// 接入着另一台 Agent 上的会话：本机在对方那里的角色由会话进程随后再说一遍。
			sess.SetUpstream(session.ControlState{})
		}
		s.sessLog.Info("已接回上次运行留下的会话", "session", id, "title", hello.Meta.Title, "pid", hello.PID, "bytes", hello.Total, "state", hello.State)
	}
	if hello.State != ipc.StateNew {
		link.send(ipc.Msg{T: "resume", From: link.received()})
	}
	link.readLoop(r.Context(), conn)
}

// handleInternalDial 把一条流交给会话进程。带 ticket 时是主进程已经拨好的那条；
// 带 node 和 resume 时，主进程重新拨到出口节点，接回那边还留着的连接。
func (s *Server) handleInternalDial(w http.ResponseWriter, r *http.Request) {
	id, ok := s.internalAuth(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var target net.Conn
	if attachID := r.URL.Query().Get("attach"); attachID != "" {
		from, _ := strconv.ParseInt(r.URL.Query().Get("from"), 10, 64)
		var status int
		var msg string
		if target, status, msg = s.attachDial(r.Context(), id, r.URL.Query().Get("node"), attachID, max(from, 0), r.URL.Query().Get("client")); target == nil {
			http.Error(w, msg, status)
			return
		}
	} else if resumeID := r.URL.Query().Get("resume"); resumeID != "" {
		var status int
		var msg string
		if target, status, msg = s.resumeDial(r.Context(), id, r.URL.Query().Get("node"), resumeID); target == nil {
			http.Error(w, msg, status)
			return
		}
	} else {
		ticket := r.URL.Query().Get("ticket")
		s.internal.mu.Lock()
		target = s.internal.tickets[ticket]
		delete(s.internal.tickets, ticket)
		s.internal.mu.Unlock()
		if target == nil {
			http.Error(w, "unknown ticket", http.StatusNotFound)
			return
		}
	}
	defer target.Close()
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	conn.SetReadLimit(-1)
	// 这条流的寿命和会话一样长，不跟随这次 HTTP 请求。
	nc := websocket.NetConn(context.Background(), conn, websocket.MessageBinary)
	done := make(chan struct{}, 2)
	go func() { io.Copy(nc, target); done <- struct{}{} }()
	go func() { io.Copy(target, nc); done <- struct{}{} }()
	<-done
	nc.Close()
	target.Close()
	<-done
}

// putTicket 登记一条拨好的流，返回取它用的票。没人来取时过一会儿自动关闭。
func (s *Server) putTicket(c net.Conn) string {
	b := make([]byte, 16)
	rand.Read(b)
	ticket := hex.EncodeToString(b)
	s.internal.mu.Lock()
	s.internal.tickets[ticket] = c
	s.internal.mu.Unlock()
	time.AfterFunc(ticketTTL, func() {
		s.internal.mu.Lock()
		stale := s.internal.tickets[ticket]
		delete(s.internal.tickets, ticket)
		s.internal.mu.Unlock()
		if stale != nil {
			stale.Close()
		}
	})
	return ticket
}

// spawnHolder 启动一个会话进程，等它连上内部接口。
func (s *Server) spawnHolder(ctx context.Context) (*holderLink, error) {
	if err := s.ListenInternal(); err != nil {
		return nil, &apiError{Status: http.StatusInternalServerError, Code: "INTERNAL", Message: err.Error()}
	}
	id := session.NewID()
	link := newHolderLink(s, id)
	in := &s.internal
	in.mu.Lock()
	in.links[id] = link
	in.mu.Unlock()

	launch := ipc.Launch{ID: id, Token: ipc.Token(in.secret, id), Socket: in.socket,
		KeepSeconds: max(s.cfg.Get().SessionKeepMinutes, 1) * 60}
	var err error
	if s.SpawnSession != nil {
		err = s.SpawnSession(launch)
	} else {
		// 没有可执行文件可用（测试、开发时直接跑）：会话进程的代码在本进程里运行，
		// 走的仍是同一套内部接口，只是不能在主进程重启后存活。
		go func() {
			if err := hold.Run(s.holdCtx, hold.Options{Launch: launch, DialDirect: func(ctx context.Context, addr string, d time.Duration) (net.Conn, error) {
				return s.dialDirect(ctx, addr, d)
			}}); err != nil {
				s.sessLog.Warn("会话进程异常结束", "session", id, "err", err)
			}
		}()
	}
	if err != nil {
		link.Close()
		s.sessLog.Error("启动会话进程失败", "err", err)
		return nil, &apiError{Status: http.StatusInternalServerError, Code: "INTERNAL", Message: "启动会话进程失败：" + err.Error()}
	}
	wctx, cancel := context.WithTimeout(ctx, holderStartTimeout)
	defer cancel()
	if err := link.waitBound(wctx); err != nil {
		link.Close()
		s.sessLog.Error("会话进程没有连上内部接口", "session", id, "err", err)
		return nil, &apiError{Status: http.StatusInternalServerError, Code: "INTERNAL", Message: "会话进程没有启动成功"}
	}
	return link, nil
}

// holderLink 是主进程眼里的一个会话进程，实现 session.Terminal 和 session.Detacher。
type holderLink struct {
	s  *Server
	id string

	mu      sync.Mutex
	cond    *sync.Cond
	conn    *websocket.Conn
	pid     int
	started bool // 终端已经开起来
	buf     []byte
	fed     int64 // 累计收到的输出字节数
	// origin 是这条链交出来的第 0 个字节在整个会话输出里的偏移：主进程重启后接回的会话，
	// 前面那些输出不在本进程里。见 session.Originer。第一次重放时定下来，之后不变。
	origin int64
	// replayed 表示已经收到过会话进程的第一次重放应答：在那之前 origin 还没定，
	// 按绝对偏移附着（其他 Agent 的接入）要等一等。
	replayed bool
	// 运行中和会话进程断开得太久、有一段输出丢了时，丢掉的字节数要在输出流里原来的位置上
	// 告诉会话（session.Skip）。local 是累计交进 buf 的字节数，taken 是已经被读走的，
	// gaps 是还没轮到的缺口：at 是它在 local 这个计数里的位置。
	local   int64
	taken   int64
	gaps    []linkGap
	exited  bool
	code    int
	exitErr error
	closed  bool
	gone    *time.Timer
	replies chan ipc.Msg
	// 文件会话用：调文件接口的客户端，和正在上传的文件（路径 -> 开始时间，记日志用）。
	fileHC  *http.Client
	uploads map[string]time.Time
	busy    atomic.Bool // 会话进程说它有传输任务在跑
	// rtt 是会话进程量到的、到目标主机的往返时间（纳秒）；没有量过为 0。
	rtt atomic.Int64
	// proto 是这个会话进程的接口版本：旧版本留下的进程不认得后来加的消息。
	proto atomic.Int32
	// peerMu 让"再连一台主机、登记成任务的来源"这一串消息一次只走一趟。
	peerMu sync.Mutex
}

// linkGap 是输出流里的一处缺口。
type linkGap struct {
	at int64
	n  int64
}

func newHolderLink(s *Server, id string) *holderLink {
	l := &holderLink{s: s, id: id, replies: make(chan ipc.Msg, 4)}
	l.cond = sync.NewCond(&l.mu)
	return l
}

func (l *holderLink) bind(conn *websocket.Conn, pid int) {
	l.mu.Lock()
	old := l.conn
	l.conn, l.pid = conn, pid
	if l.gone != nil {
		l.gone.Stop()
		l.gone = nil
	}
	l.cond.Broadcast()
	l.mu.Unlock()
	if old != nil {
		old.CloseNow()
	}
}

func (l *holderLink) waitBound(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		l.mu.Lock()
		l.cond.Broadcast()
		l.mu.Unlock()
	})
	defer stop()
	l.mu.Lock()
	defer l.mu.Unlock()
	for l.conn == nil && ctx.Err() == nil && !l.closed {
		l.cond.Wait()
	}
	if l.conn == nil {
		return errHolderLost
	}
	return nil
}

func (l *holderLink) isStarted() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.started
}

func (l *holderLink) markStarted() {
	l.mu.Lock()
	l.started = true
	l.mu.Unlock()
}

func (l *holderLink) received() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fed
}

func (l *holderLink) current() *websocket.Conn {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.conn
}

func (l *holderLink) send(m ipc.Msg) error {
	conn := l.current()
	if conn == nil {
		return errHolderLost
	}
	b, _ := json.Marshal(m)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, b)
}

// request 发一条命令并等它的应答（connect 等 result，start 等 started）。
func (l *holderLink) request(ctx context.Context, m ipc.Msg, want string) (ipc.Msg, error) {
	for len(l.replies) > 0 { // 丢掉上一次请求被取消后迟到的应答
		<-l.replies
	}
	if err := l.send(m); err != nil {
		return ipc.Msg{}, err
	}
	for {
		select {
		case <-ctx.Done():
			return ipc.Msg{}, ctx.Err()
		case r, ok := <-l.replies:
			if !ok {
				return ipc.Msg{}, errHolderLost
			}
			if r.T == want {
				return r, nil
			}
		}
	}
}

// readLoop 读一条连接上的全部内容，直到它断开。
func (l *holderLink) readLoop(ctx context.Context, conn *websocket.Conn) {
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		if typ == websocket.MessageBinary {
			if len(data) > 1 && data[0] == ipc.FrameData {
				l.feed(data[1:])
			}
			continue
		}
		var m ipc.Msg
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.T {
		case "result", "started", "peered":
			select {
			case l.replies <- m:
			default:
			}
		case "replay":
			l.mu.Lock()
			if m.Base > l.fed {
				// 断开期间的一部分输出已经被会话进程的缓冲覆盖。
				l.s.sessLog.Warn("接回会话时有一段输出已丢失", "session", l.id, "bytes", m.Base-l.fed)
				if !l.replayed && l.local == 0 {
					// 主进程重启后第一次接回：前面的输出本来就不在这个进程里，定下起点。
					l.origin = m.Base - l.fed
				} else {
					// 运行中丢的：等读到这个位置时告诉会话。
					l.gaps = append(l.gaps, linkGap{at: l.local, n: m.Base - l.fed})
				}
				l.fed = m.Base
			}
			l.replayed = true
			l.cond.Broadcast()
			l.mu.Unlock()
		case "exit":
			l.mu.Lock()
			l.exited, l.code = true, m.Code
			if m.Error != "" {
				l.exitErr = errors.New(m.Error)
			}
			l.cond.Broadcast()
			l.mu.Unlock()
		case "control":
			// 接入另一台 Agent 会话的会话进程报告：本机在对方那里的角色变了。
			if sess, err := l.s.sessions.Get(l.id); err == nil {
				sess.SetUpstream(session.ControlState{You: m.You, Held: m.Held})
			}
		case "size":
			if sess, err := l.s.sessions.Get(l.id); err == nil {
				sess.SetUpstreamSize(m.Cols, m.Rows)
			}
		case "busy":
			l.busy.Store(m.OK)
		case "stats":
			l.rtt.Store(m.RTTUs * int64(time.Microsecond))
		case "notice":
			// 会话进程报告的提示（续传中的断线等），转给附着着的浏览器。
			if sess, err := l.s.sessions.Get(l.id); err == nil {
				sess.SetNotice(m.Text)
			}
		case "log":
			store := l.s.Logs
			if m.Component == "files" && l.s.FileLogs != nil {
				store = l.s.FileLogs // 文件操作的日志单独放
			}
			if store != nil {
				t := m.Time
				if t.IsZero() {
					t = time.Now()
				}
				// 会话进程不知道自己的会话是关于哪台机器的，这里按会话补上。日志自己
				// 带着机器的（跨主机复制时记在来源名下的）照它说的。
				id, name := l.s.sessionMachine(l.id)
				if m.Machine != "" {
					id, name = m.Machine, m.MachineName
				}
				store.AddFor(t, logx.ParseLevel(m.Level), m.Component, m.Text, id, name)
			}
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn != conn {
		return // 已经被新的连接顶替
	}
	l.conn = nil
	if l.closed || l.exited {
		return
	}
	if !l.started {
		// 还在建立阶段：让正在等应答的请求立即失败。
		select {
		case l.replies <- ipc.Msg{T: "result", Err: &ipc.Error{Kind: "other", Message: "会话进程意外退出"}}:
		default:
		}
		return
	}
	l.s.sessLog.Warn("与会话进程的连接断开，等它重新连上", "session", l.id, "pid", l.pid)
	l.gone = time.AfterFunc(holderGoneAfter, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.conn == nil && !l.exited && !l.closed {
			l.exited, l.code, l.exitErr = true, -1, errors.New("会话进程已不在运行")
			l.cond.Broadcast()
			l.s.sessLog.Warn("会话进程没有再连上来，会话结束", "session", l.id, "pid", l.pid)
		}
	})
}

// feed 存下一段输出。攒得太多时阻塞，不再读内部连接。
func (l *holderLink) feed(p []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.buf) > holderBuffer && !l.closed {
		l.cond.Wait()
	}
	if l.closed {
		return
	}
	l.buf = append(l.buf, p...)
	l.fed += int64(len(p))
	l.local += int64(len(p))
	l.cond.Broadcast()
}

// ready 报告起点是否已经定下来。
func (l *holderLink) ready() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.replayed
}

// Read 实现 session.Terminal。
func (l *holderLink) Read(p []byte) (int, error) {
	l.mu.Lock()
	for {
		if len(l.gaps) > 0 && l.gaps[0].at == l.taken {
			// 读到了缺口的位置：先告诉会话丢了多少，再接着交后面的输出。不拿着锁调会话。
			g := l.gaps[0]
			l.gaps = l.gaps[1:]
			l.mu.Unlock()
			if sess, err := l.s.sessions.Get(l.id); err == nil {
				sess.Skip(g.n)
			}
			l.mu.Lock()
			continue
		}
		if len(l.buf) > 0 {
			break
		}
		if l.exited || l.closed {
			l.mu.Unlock()
			return 0, io.EOF
		}
		l.cond.Wait()
	}
	defer l.mu.Unlock()
	limit := len(l.buf)
	if len(l.gaps) > 0 {
		// 不越过下一处缺口。
		limit = int(min(int64(limit), l.gaps[0].at-l.taken))
	}
	n := copy(p, l.buf[:limit])
	l.buf = l.buf[n:]
	l.taken += int64(n)
	if len(l.buf) == 0 {
		l.buf = nil
	}
	l.cond.Broadcast()
	return n, nil
}

// Write 实现 session.Terminal：把键盘输入送到会话进程。
func (l *holderLink) Write(p []byte) (int, error) {
	conn := l.current()
	if conn == nil {
		return 0, errHolderLost
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageBinary, append([]byte{ipc.FrameData}, p...)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Resize 实现 session.Terminal。
// RTT 是会话进程量到的、到目标主机的往返时间。实现 session.RTTer。
func (l *holderLink) RTT() time.Duration { return time.Duration(l.rtt.Load()) }

// Origin 实现 session.Originer。
func (l *holderLink) Origin() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.origin
}

func (l *holderLink) Resize(cols, rows int) error {
	return l.send(ipc.Msg{T: "resize", Cols: cols, Rows: rows})
}

// Wait 实现 session.Terminal。
func (l *holderLink) Wait() (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for !l.exited && !l.closed {
		l.cond.Wait()
	}
	if !l.exited {
		return -1, nil
	}
	return l.code, l.exitErr
}

// Close 实现 session.Terminal：结束会话，会话进程随之退出。
func (l *holderLink) Close() {
	l.release(true)
}

// Detach 实现 session.Detacher：只断开联系，会话进程和它的终端继续运行。
func (l *holderLink) Detach() {
	l.release(false)
}

func (l *holderLink) release(terminate bool) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	conn := l.conn
	if l.gone != nil {
		l.gone.Stop()
	}
	l.cond.Broadcast()
	l.mu.Unlock()

	l.s.internal.mu.Lock()
	if l.s.internal.links[l.id] == l {
		delete(l.s.internal.links, l.id)
	}
	if terminate {
		l.s.internal.ended[l.id] = true
	}
	l.s.internal.mu.Unlock()
	if terminate {
		// 会话到此为止：拨号时为它记下的标签（relayreport.go）一并清掉。只是放下联系、
		// 会话还在跑的不清，接回来之后续传还要用。
		l.s.relayLabels.Delete(l.id)
	}
	if conn == nil {
		return
	}
	if terminate {
		b, _ := json.Marshal(ipc.Msg{T: "close"})
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		conn.Write(ctx, websocket.MessageText, b)
		cancel()
		// 给会话进程一点时间读到这条命令再断开。
		conn.Close(websocket.StatusNormalClosure, "close")
		return
	}
	conn.CloseNow()
}
