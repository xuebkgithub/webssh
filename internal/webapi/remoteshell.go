package webapi

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/logx"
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
// 终端的（shell），或者允许查看和接入它的会话的（sessions）。两样都不允许的不列。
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
		if n, ok := acc.Node(id); ok && (allowed[i].Shell || allowed[i].Sessions) {
			remotes = append(remotes, remote{Node: id, Name: n.Name, Shell: allowed[i].Shell, Files: allowed[i].Files, Sessions: allowed[i].Sessions})
		}
	}
	out["remotes"] = remotes
	writeJSON(w, http.StatusOK, out)
	return nil
}

// createRemoteSession 打开另一台 Agent 的终端。终端由那边的会话进程持有，这边的会话进程
// 经续传流和它通信，所以隧道断开、两边主进程重启都不影响它。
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
	keep := time.Duration(max(s.cfg.Get().SessionKeepMinutes, 1)) * time.Minute
	conn, err := s.dialer.DialShell(ctx, nodeID, cols, rows, keep)
	if err != nil {
		s.forgetCaps(nodeID)
		logx.Machine(s.connLog, nodeID, n.Name).Warn("打不开远程终端", "err", err)
		var te *tunnel.TargetError
		switch {
		case errors.Is(err, tunnel.ErrShellDisabled):
			return &apiError{Status: http.StatusForbidden, Code: "REMOTE_SHELL_DISABLED",
				Message: "“" + n.Name + "”没有允许其他 Agent 打开它的终端。要在那台机器自己的界面上打开这个开关"}
		case errors.Is(err, tunnel.ErrShellUnsupported):
			return &apiError{Status: http.StatusBadGateway, Code: "REMOTE_SHELL_DISABLED", Message: "“" + n.Name + "”的 Agent 版本还不支持远程终端，请先更新它"}
		case errors.As(err, &te):
			return &apiError{Status: http.StatusBadGateway, Code: "SHELL_FAILED", Message: "“" + n.Name + "”打不开终端：" + te.Reason}
		}
		return err
	}
	link, err := s.spawnHolder(ctx)
	if err != nil {
		conn.Close()
		return err
	}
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
		if p.shell {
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
	if len(shells) > 0 {
		s.authLog.Warn("已结束其他 Agent 在本机打开的终端和文件", "terminals", len(shells)-nfiles, "files", nfiles)
	}
	if nfiles > 0 && s.filesLog != nil {
		logx.Machine(s.filesLog, logx.MachineLocal, "本机").Warn("开关已关掉，已断开其他 Agent 对本机文件的访问", "count", nfiles)
	}
}
