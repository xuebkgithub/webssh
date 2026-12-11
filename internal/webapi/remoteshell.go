package webapi

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/peerwire"
	"github.com/xuebkgithub/webssh/internal/session"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

// 远程终端：经隧道打开本账号另一台 Agent 所在机器的 shell。那台机器要自己打开
// “允许其他 Agent 打开本机终端”。约定见 docs/日志与会话持久化方案.md 第 4 节。

// capsCache 记住各节点最近一次回答的功能，免得每次列出都去问。
type capsCache struct {
	mu sync.Mutex
	m  map[string]capsEntry
}

type capsEntry struct {
	caps tunnel.Caps
	ok   bool
	at   time.Time
}

const (
	capsTTL     = 2 * time.Minute
	capsFailTTL = 30 * time.Second
)

// nodeCaps 返回某个节点允许的功能，必要时去问它。问不到时当作什么都不允许。
func (s *Server) nodeCaps(ctx context.Context, nodeID string) tunnel.Caps {
	c := &s.caps
	c.mu.Lock()
	e, hit := c.m[nodeID]
	c.mu.Unlock()
	if hit && ((e.ok && time.Since(e.at) < capsTTL) || (!e.ok && time.Since(e.at) < capsFailTTL)) {
		return e.caps
	}
	caps, err := s.dialer.Caps(ctx, nodeID)
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]capsEntry{}
	}
	c.m[nodeID] = capsEntry{caps: caps, ok: err == nil, at: time.Now()}
	c.mu.Unlock()
	return caps
}

func (s *Server) forgetCaps(nodeID string) {
	s.caps.mu.Lock()
	delete(s.caps.m, nodeID)
	s.caps.mu.Unlock()
}

// handleListTerminals 列出这个浏览器能打开的终端：本机的，以及在线的其他 Agent——它允许打开
// 终端的（shell），允许查看和接入它的会话的（sessions），或者允许查看和启停它的端口转发的
// （forwards）。三样都不允许的不列。
// 带 refresh=1 时不用记住的结果，重新问一遍各节点。
func (s *Server) handleListTerminals(w http.ResponseWriter, r *http.Request) error {
	type remote struct {
		Node string `json:"node"`
		Name string `json:"name"`
		// Shell 表示能在它上面新开一个终端。
		Shell bool `json:"shell"`
		// Files 表示还能打开它的磁盘（它的版本够新）。
		Files bool `json:"files"`
		// Sessions 表示能查看和接入它正在运行的终端会话。
		Sessions bool `json:"sessions"`
		// Forwards 表示能查看和启停它的端口转发。
		Forwards bool `json:"forwards"`
	}
	out := map[string]any{"local": s.localShellAllowed(r), "remotes": []remote{}}
	acc, err := s.account()
	if err != nil {
		// 保险库锁着：不知道有哪些节点。
		writeJSON(w, http.StatusOK, out)
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	ids, _ := s.onlineNodes(ctx, acc, s.node.NodeID())
	allowed := make([]tunnel.Caps, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		if r.URL.Query().Get("refresh") != "" {
			s.forgetCaps(id)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			allowed[i] = s.nodeCaps(ctx, id)
		}()
	}
	wg.Wait()
	remotes := []remote{}
	for i, id := range ids {
		if n, ok := acc.Node(id); ok && (allowed[i].Shell || allowed[i].Sessions || allowed[i].Forwards) {
			remotes = append(remotes, remote{Node: id, Name: n.Name, Shell: allowed[i].Shell, Files: allowed[i].Files, Sessions: allowed[i].Sessions, Forwards: allowed[i].Forwards})
		}
	}
	out["remotes"] = remotes
	writeJSON(w, http.StatusOK, out)
	return nil
}

// remoteShellError 把打开远程终端时隧道给的错误变成给浏览器的应答。
func (s *Server) remoteShellError(err error, nodeID, name string) error {
	s.forgetCaps(nodeID)
	logx.Machine(s.connLog, nodeID, name).Warn("打不开远程终端", "err", err)
	var te *tunnel.TargetError
	switch {
	case errors.Is(err, tunnel.ErrShellDisabled):
		return &apiError{Status: http.StatusForbidden, Code: "REMOTE_SHELL_DISABLED",
			Message: "“" + name + "”没有允许其他 Agent 打开它的终端。要在那台机器自己的界面上打开这个开关"}
	case errors.Is(err, tunnel.ErrShellUnsupported):
		return &apiError{Status: http.StatusBadGateway, Code: "REMOTE_SHELL_DISABLED", Message: "“" + name + "”的 Agent 版本还不支持远程终端，请先更新它"}
	case errors.As(err, &te):
		return &apiError{Status: http.StatusBadGateway, Code: "SHELL_FAILED", Message: "“" + name + "”打不开终端：" + te.Reason}
	}
	return err
}

// openRemoteAsSession 用新方式打开另一台 Agent 的终端：让它在自己那边新建一个本机终端会话，
// 本机接入它。终端所在的机器因此能直接使用这个终端，不必绕经本机。handled 为假表示对方
// 不支持（版本低于 7），调用方退回旧方式。
func (s *Server) openRemoteAsSession(ctx context.Context, nodeID, name, mode string, cols, rows int) (sess *session.Session, handled bool, err error) {
	from := s.peerFrom()
	if from == "" {
		return nil, false, nil
	}
	peerID, err := s.dialer.OpenShell(ctx, nodeID, cols, rows, from)
	if errors.Is(err, tunnel.ErrOpenShellUnsupported) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, s.remoteShellError(err, nodeID, name)
	}
	meta := session.Meta{Title: "终端 · " + name, Path: nodeID, PathName: name, Transport: mode, Kind: "remote", Peer: peerID, Cols: cols, Rows: rows}
	sess, err = s.startAttach(ctx, meta)
	if err != nil {
		// 对方已经建好的会话没人用了：让它收掉。
		go s.releaseRemote(nodeID, name, peerID)
		msg := "打不开远程终端"
		if err.Error() != "" {
			msg += "：" + err.Error()
		}
		logx.Machine(s.connLog, nodeID, name).Warn("打不开远程终端", "peerSession", peerID, "reply", msg)
		return nil, true, &apiError{Status: http.StatusBadGateway, Code: "SHELL_FAILED", Message: msg}
	}
	return sess, true, nil
}

// releaseRemote 告诉对方本机不再使用它那边的会话 peerID（本机打开的远程终端）：那边除了
// 本机没有别的连接附着时结束它，否则留给那边的人用。通知不到时对方按保留时长回收。
func (s *Server) releaseRemote(nodeID, name, peerID string) {
	// 关标签的请求在等这一步：对方连不上时不让它等太久。
	s.releaseRemoteWithin(nodeID, name, peerID, 5*time.Second)
}

// releaseRemoteWithin 和 releaseRemote 一样，最多等 limit。
func (s *Server) releaseRemoteWithin(nodeID, name, peerID string, limit time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	if err := s.dialer.EndSessionIfUnused(ctx, nodeID, peerID, s.peerFrom()); err != nil && !errors.Is(err, tunnel.ErrSessionGone) {
		logx.Machine(s.connLog, nodeID, name).Warn("没能通知对方本机不再使用远程终端，它会按保留时长回收", "peerSession", peerID, "err", err)
	}
}

// createRemoteSession 打开另一台 Agent 的终端。对方版本够新时走 openRemoteAsSession；否则是
// 旧方式：终端由那边的代理进程持有，这边的会话进程经续传流和它通信。两种方式下隧道断开、
// 两边主进程重启都不影响它。
func (s *Server) createRemoteSession(w http.ResponseWriter, r *http.Request, nodeID string, cols, rows int) error {
	acc, err := s.account()
	if err != nil {
		return err
	}
	n, ok := acc.Node(nodeID)
	if !ok || nodeID == s.node.NodeID() {
		return &apiError{Status: http.StatusNotFound, Code: "NODE_OFFLINE", Message: "没有这台 Agent"}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if sess, handled, err := s.openRemoteAsSession(ctx, nodeID, n.Name, acc.Mode(), cols, rows); handled {
		if err != nil {
			return err
		}
		logx.Machine(s.connLog, nodeID, n.Name).Info("已打开远程终端", "session", sess.Info().ID, "peerSession", sess.Info().Peer)
		writeJSON(w, http.StatusCreated, map[string]any{"session": sess.Info()})
		return nil
	}
	keep := time.Duration(max(s.cfg.Get().SessionKeepMinutes, 1)) * time.Minute
	ender := &tunnel.Ender{}
	label := tunnel.Label{Kind: "shell", Name: n.Name, End: ender.Fire}
	conn, err := s.dialer.DialShell(tunnel.WithLabel(ctx, label), nodeID, cols, rows, keep)
	if err != nil {
		return s.remoteShellError(err, nodeID, n.Name)
	}
	link, err := s.spawnHolder(ctx)
	if err != nil {
		conn.Close()
		return err
	}
	s.rememberLabel(link.id, label)
	ender.Set(func() { s.endByRelay(link.id, link) })
	meta := session.Meta{Title: "终端 · " + n.Name, Path: nodeID, PathName: n.Name, Transport: acc.Mode(), Kind: "remote", Cols: cols, Rows: rows}
	reply, err := link.request(ctx, ipc.Msg{T: "start", Remote: true, Ticket: s.putTicket(conn), Node: nodeID, Cols: cols, Rows: rows, Meta: &meta}, "started")
	if err != nil || !reply.OK {
		link.Close()
		msg := "打不开远程终端"
		if err == nil && reply.Err != nil {
			msg += "：" + reply.Err.Message
		}
		logx.Machine(s.connLog, nodeID, n.Name).Warn("打不开远程终端", "err", err, "reply", msg)
		return &apiError{Status: http.StatusBadGateway, Code: "SHELL_FAILED", Message: msg}
	}
	link.markStarted()
	sess := s.sessions.AddWithID(link.id, time.Now(), link, meta)
	link.send(ipc.Msg{T: "resume"})
	logx.Machine(s.connLog, nodeID, n.Name).Info("已打开远程终端", "session", link.id)
	writeJSON(w, http.StatusCreated, map[string]any{"session": sess.Info()})
	return nil
}

// closeRemoteShells 结束别的 Agent 在本机打开的全部终端和文件（开关被关掉时）。
func (s *Server) closeRemoteShells() {
	in := &s.internal
	in.mu.Lock()
	var shells []*proxyLink
	nfiles := 0
	for _, p := range in.proxies {
		// 远程客户端的终端和文件不归这个开关管，只看令牌的范围。
		if p.shell && !p.client {
			shells = append(shells, p)
			if p.files {
				nfiles++
			}
		}
	}
	in.mu.Unlock()
	for _, p := range shells {
		p.send(ipc.Msg{T: "close"})
	}
	// 新方式打开的终端是本机的会话：本机没有浏览器附着的结束；有的留给本机用，
	// 其他 Agent 的接入由调用方随后断开（closePeerBridges）。
	for _, info := range s.sessions.List() {
		if info.Opener == "" || info.Exited {
			continue
		}
		sess, err := s.sessions.Get(info.ID)
		if err != nil {
			continue
		}
		if n := s.attachedExcept(sess, func(*peerBridge) bool { return true }); n > 0 {
			s.authLog.Warn("其他 Agent 打开的本机终端有本机的浏览器在用，保留", "session", info.ID, "title", info.Title, "attached", n)
			continue
		}
		// 先让接入的一方知道原因（这个会话不再提供给它），再结束会话：反过来的话它看到的
		// 是一次没有原因的"会话结束"。
		s.endBridgesOf(info.ID, peerwire.ReasonSessionGone)
		if s.sessions.Close(info.ID) == nil {
			s.authLog.Warn("已结束其他 Agent 打开的本机终端", "session", info.ID, "title", info.Title, "from", peerLabel(info.Opener))
		}
	}
	if len(shells) > 0 {
		s.authLog.Warn("已结束其他 Agent 在本机打开的终端和文件", "terminals", len(shells)-nfiles, "files", nfiles)
	}
	if nfiles > 0 && s.filesLog != nil {
		logx.Machine(s.filesLog, logx.MachineLocal, "本机").Warn("开关已关掉，已断开其他 Agent 对本机文件的访问", "count", nfiles)
	}
}
