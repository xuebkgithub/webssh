package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/xuebkgithub/webssh/internal/hold"
	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/session"
	"github.com/xuebkgithub/webssh/internal/sshx"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// 续传在主进程里的两半。约定见 docs/日志与会话持久化方案.md 第 3.2 节。
//
// 发起端：会话进程的载体断开后，向主进程要一条新的（resumeDial）。
// 出口端：目标连接交给一个会话进程持有（exitProxy），主进程只负责把隧道里的通道
// 转给它。主进程重启后，这些会话进程自己连回来（serveProxyLink）。

const (
	// 续传时出口端的会话进程可能还没连回刚重启的主进程，等它这么久。
	proxyAdoptWait = 8 * time.Second
	// 出口端的会话进程断开内部连接后，过这么久还不回来就当它不在了。
	proxyGoneAfter = 30 * time.Second
)

// resumeDial 替会话进程重新拨到出口节点，接回那边留着的连接。失败时 conn 为 nil，
// status 和 msg 是给会话进程的应答：410 表示不必再试，503 表示稍后再试，msg 会显示给用户。
func (s *Server) resumeDial(ctx context.Context, sessionID, nodeID, resumeID string) (conn net.Conn, status int, msg string) {
	if nodeID == "" {
		return nil, http.StatusBadRequest, "缺少出口节点"
	}
	// 重建隧道要用保险库里的账号隧道密钥。
	if _, err := s.account(); err != nil {
		if errors.Is(err, vault.ErrLocked) {
			return nil, http.StatusServiceUnavailable, "保险库已锁定，解锁后会自动接上"
		}
		return nil, http.StatusServiceUnavailable, "读不到出口节点的配置"
	}
	dctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	conn, err := s.dialer.Resume(tunnel.WithLabel(dctx, s.sessionLabel(sessionID)), nodeID, resumeID)
	clog := s.sessionLog(s.connLog, sessionID)
	if err == nil {
		clog.Info("已重新拨到出口节点，续传会话", "session", sessionID, "node", nodeID)
		return conn, 0, ""
	}
	if errors.Is(err, tunnel.ErrResumeGone) {
		clog.Warn("出口端已经没有要续传的连接", "session", sessionID, "node", nodeID)
		return nil, http.StatusGone, "出口端的连接已不存在"
	}
	e := s.toAPIError(err)
	clog.Debug("续传时拨不到出口节点", "session", sessionID, "node", nodeID, "code", e.Code, "err", err)
	return nil, http.StatusServiceUnavailable, strings.TrimSuffix(e.Message, "。")
}

// proxyLink 是出口端主进程眼里的一个会话进程。
type proxyLink struct {
	id string

	mu      sync.Mutex
	conn    *websocket.Conn
	pid     int
	bound   chan struct{} // 第一次连上时关闭
	gone    *time.Timer
	replies chan ipc.Msg
	// shell 表示它持有的是本机的终端（别的 Agent 打开的远程终端）或本机的磁盘，
	// 受"允许其他 Agent 打开本机终端"开关限制。files 表示是后一种。
	shell bool
	files bool
	// client 表示它是远程客户端要的，不是别的 Agent 要的：客户端只看令牌的范围，
	// 不受 Agent 之间的开关约束。主进程重启接回来时由会话进程的 hello 带回来。
	client bool
}

func (p *proxyLink) send(m ipc.Msg) error {
	p.mu.Lock()
	conn := p.conn
	p.mu.Unlock()
	if conn == nil {
		return errHolderLost
	}
	b, _ := json.Marshal(m)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, b)
}

func (p *proxyLink) connected() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conn != nil
}

// exitProxy 实现 tunnel.Exit.Proxy：新建时启动一个会话进程去连目标，续传时找到原来的那个。
// 返回的 attach 把隧道里的通道交给它；传 nil 表示通道没开成，新建的会话进程随之结束。
func (s *Server) exitProxy(ctx context.Context, req tunnel.ProxyRequest) (func(net.Conn), error) {
	if err := s.ListenInternal(); err != nil {
		return nil, err
	}
	in := &s.internal
	var p *proxyLink
	if req.Resume != "" {
		deadline := time.Now().Add(proxyAdoptWait)
		for {
			in.mu.Lock()
			p = in.proxies[req.Resume]
			in.mu.Unlock()
			if p != nil && p.connected() {
				break
			}
			if time.Now().After(deadline) || ctx.Err() != nil {
				return nil, tunnel.ErrResumeGone
			}
			time.Sleep(200 * time.Millisecond)
		}
	} else {
		var err error
		if p, err = s.startProxy(ctx, req); err != nil {
			return nil, err
		}
	}
	return func(ch net.Conn) {
		if ch == nil {
			if req.Resume == "" {
				p.send(ipc.Msg{T: "close"})
			}
			return
		}
		if err := p.send(ipc.Msg{T: "carrier", Ticket: s.putTicket(ch)}); err != nil {
			ch.Close()
		}
	}, nil
}

// startProxy 启动一个出口端的会话进程，让它连到目标。
func (s *Server) startProxy(ctx context.Context, req tunnel.ProxyRequest) (*proxyLink, error) {
	in := &s.internal
	id := session.NewID()
	p := &proxyLink{id: id, bound: make(chan struct{}), replies: make(chan ipc.Msg, 2), shell: req.Shell || req.Files, files: req.Files, client: req.Client}
	in.mu.Lock()
	in.proxies[id] = p
	in.mu.Unlock()
	fail := func() {
		p.send(ipc.Msg{T: "close"})
		in.mu.Lock()
		delete(in.proxies, id)
		in.mu.Unlock()
	}

	keep := req.Keep
	if keep <= 0 {
		keep = time.Duration(max(s.cfg.Get().SessionKeepMinutes, 1)) * time.Minute
	}
	keep = min(max(keep, time.Minute), 7*24*time.Hour)
	launch := ipc.Launch{ID: id, Token: ipc.Token(in.secret, id), Socket: in.socket, KeepSeconds: int(keep / time.Second), Kind: ipc.KindProxy}
	if s.SpawnSession != nil {
		if err := s.SpawnSession(launch); err != nil {
			fail()
			return nil, err
		}
	} else {
		go func() {
			if err := hold.Run(s.holdCtx, hold.Options{Launch: launch, DialDirect: func(ctx context.Context, addr string, d time.Duration) (net.Conn, error) {
				return s.dialDirect(ctx, addr, d)
			}}); err != nil {
				s.sessLog.Warn("出口端的会话进程异常结束", "id", id, "err", err)
			}
		}()
	}
	started := time.Now()
	select {
	case <-p.bound:
	case <-ctx.Done():
		fail()
		return nil, ctx.Err()
	case <-time.After(holderStartTimeout):
		fail()
		return nil, errors.New("出口端的会话进程没有启动成功")
	}
	if err := p.send(ipc.Msg{T: "connect", Addr: req.Addr, TimeoutMs: 5000, Local: req.Shell, Files: req.Files, Client: req.Client, Cols: req.Cols, Rows: req.Rows}); err != nil {
		fail()
		return nil, err
	}
	var reply ipc.Msg
	select {
	case reply = <-p.replies:
	case <-ctx.Done():
		fail()
		return nil, ctx.Err()
	case <-time.After(15 * time.Second):
		fail()
		return nil, &tunnel.TargetError{Reason: "连接超时"}
	}
	log := logx.Component(s.sessLog, "tunnel")
	if req.Files {
		if !reply.OK {
			fail()
			msg := "文件服务启动失败"
			if reply.Err != nil && reply.Err.Message != "" {
				msg = reply.Err.Message
			}
			log.Warn("其他 Agent 要访问本机的文件，但文件服务启动失败", "err", msg)
			return nil, &tunnel.TargetError{Reason: msg}
		}
		// 别的机器能读写本机的文件了：登录那一类里记一条，文件日志里也记，之后它做的
		// 每个操作由会话进程记在文件日志里。
		s.authLog.Warn("本账号的另一台 Agent 打开了本机的文件", "id", id, "keep", keep.String())
		if s.filesLog != nil {
			logx.Machine(s.filesLog, logx.MachineLocal, "本机").Warn("本账号的另一台 Agent 打开了本机的文件", "id", id, "by", "其他 Agent")
		}
		return p, nil
	}
	if req.Shell {
		if !reply.OK {
			fail()
			msg := "终端启动失败"
			if reply.Err != nil && reply.Err.Message != "" {
				msg = reply.Err.Message
			}
			log.Warn("其他 Agent 要打开本机终端，但 shell 启动失败", "err", msg)
			return nil, &tunnel.TargetError{Reason: msg}
		}
		// 这是别的机器拿到了本机的 shell，记在登录那一类里，方便事后查。
		s.authLog.Warn("本账号的另一台 Agent 打开了本机终端", "id", id, "keep", keep.String())
		return p, nil
	}
	if !reply.OK {
		fail()
		reason := "连接被拒绝或不可达"
		var err error = errHolderLost
		if reply.Err != nil {
			err = reply.Err.Decode()
		}
		if errors.Is(err, sshx.ErrDialTimeout) {
			reason = "连接超时"
		}
		log.Warn("替对方拨号失败", "target", req.Addr, "err", err, "took", time.Since(started))
		return nil, &tunnel.TargetError{Reason: reason}
	}
	log.Info("替对方拨号成功，连接由会话进程持有", "target", req.Addr, "id", id, "keep", keep.String(), "took", time.Since(started))
	return p, nil
}

// serveProxyLink 处理出口端会话进程的内部连接。主进程重启后它们自己连回来，在这里重新登记。
func (s *Server) serveProxyLink(ctx context.Context, conn *websocket.Conn, id string, hello ipc.Msg) {
	in := &s.internal
	in.mu.Lock()
	p := in.proxies[id]
	if p == nil {
		if hello.State == ipc.StateNew {
			in.mu.Unlock()
			conn.Close(websocket.StatusCode(4404), "UNKNOWN_SESSION")
			return
		}
		// 上一次运行留下的：接回来，等发起端来续传。
		p = &proxyLink{id: id, bound: make(chan struct{}), replies: make(chan ipc.Msg, 2), shell: hello.Local, files: hello.Files, client: hello.Client}
		in.proxies[id] = p
		logx.Component(s.sessLog, "tunnel").Info("已接回上次运行留下的代理连接", "id", id, "pid", hello.PID)
	}
	in.mu.Unlock()

	p.mu.Lock()
	old := p.conn
	p.conn, p.pid = conn, hello.PID
	if p.gone != nil {
		p.gone.Stop()
		p.gone = nil
	}
	select {
	case <-p.bound:
	default:
		close(p.bound)
	}
	p.mu.Unlock()
	if old != nil {
		old.CloseNow()
	}
	if p.shell && !p.client && !s.cfg.Get().RemoteShell {
		// 开关在会话进程连上之前被关掉了（含主进程不在的时候改配置文件）：不再保留。
		p.send(ipc.Msg{T: "close"})
	}

	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		var m ipc.Msg
		if typ != websocket.MessageText || json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.T {
		case "result":
			select {
			case p.replies <- m:
			default:
			}
		case "log":
			t := m.Time
			if t.IsZero() {
				t = time.Now()
			}
			if m.Component == "files" && s.FileLogs != nil {
				// 别的 Agent 在本机磁盘上做的操作：记在本机名下。
				s.FileLogs.AddFor(t, logx.ParseLevel(m.Level), m.Component, m.Text, logx.MachineLocal, "本机")
			} else if s.Logs != nil {
				s.Logs.Add(t, logx.ParseLevel(m.Level), m.Component, m.Text)
			}
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn != conn {
		return
	}
	p.conn = nil
	// 会话进程退出，或者只是暂时断开：过一会儿还不回来就忘掉它。
	p.gone = time.AfterFunc(proxyGoneAfter, func() {
		p.mu.Lock()
		back := p.conn != nil
		p.mu.Unlock()
		if back {
			return
		}
		in.mu.Lock()
		if in.proxies[id] == p {
			delete(in.proxies, id)
		}
		in.mu.Unlock()
	})
}
