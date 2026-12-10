package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/session"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// 查看和接入本账号另一台 Agent 上的终端会话（接入的一方）。提供的一方见 peersessions.go。
//
// 接入后是本机的一个会话，种类是 peer：终端由本机的会话进程持有（hold/peer.go），它经主进程
// 现拨的 attach@webssh 通道连到对方，断了自己重新接上。谁能输入要看两层：本机在对方那里
// 是不是控制端（session.Session 的上游状态），以及本机的浏览器之间谁是控制端。

// peerError 把隧道的错误变成给浏览器的应答。name 是对方 Agent 的名称。
func (s *Server) peerError(err error, name string) error {
	switch {
	case errors.Is(err, tunnel.ErrSessionsUnsupported):
		return &apiError{Status: http.StatusBadGateway, Code: "PEER_SESSIONS_UNSUPPORTED", Message: "“" + name + "”的 Agent 版本还不支持查看和接入它的会话，请先更新它"}
	case errors.Is(err, tunnel.ErrSessionsDisabled):
		return &apiError{Status: http.StatusForbidden, Code: "PEER_SESSIONS_DISABLED",
			Message: "“" + name + "”没有允许其他 Agent 查看和接入它的会话。要在那台机器自己的界面上打开这个开关"}
	case errors.Is(err, tunnel.ErrSessionGone):
		return &apiError{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "“" + name + "”上已经没有这个会话"}
	}
	return err
}

// peerNode 取出对方的节点。
func (s *Server) peerNode(nodeID string) (name, mode string, err error) {
	acc, err := s.account()
	if err != nil {
		return "", "", err
	}
	n, ok := acc.Node(nodeID)
	if !ok || nodeID == s.node.NodeID() {
		return "", "", &apiError{Status: http.StatusNotFound, Code: "NODE_OFFLINE", Message: "没有这台 Agent"}
	}
	return n.Name, acc.Mode(), nil
}

// peerSessions 向对方要它的会话列表。
func (s *Server) peerSessions(ctx context.Context, nodeID, name string) ([]peerSessionView, error) {
	raw, err := s.dialer.Sessions(ctx, nodeID, s.peerFrom())
	if err != nil {
		s.forgetCaps(nodeID)
		return nil, s.peerError(err, name)
	}
	var list []peerSessionView
	if json.Unmarshal(raw, &list) != nil {
		return nil, &apiError{Status: http.StatusBadGateway, Code: "PEER_SESSIONS_UNSUPPORTED", Message: "“" + name + "”给出的会话列表看不懂"}
	}
	if list == nil {
		list = []peerSessionView{}
	}
	return list, nil
}

// handleNodeSessions 列出另一台 Agent 上的终端会话。attachedAs 是其中已经在本机接入着的：
// 对方的会话 ID 到本机的会话 ID。
func (s *Server) handleNodeSessions(w http.ResponseWriter, r *http.Request) error {
	nodeID := r.PathValue("id")
	name, _, err := s.peerNode(nodeID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	list, err := s.peerSessions(ctx, nodeID, name)
	if err != nil {
		return err
	}
	attached := map[string]string{}
	for _, info := range s.sessions.List() {
		if info.Kind == kindPeer && info.Path == nodeID && !info.Exited {
			attached[info.Peer] = info.ID
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"node": nodeID, "name": name, "sessions": list, "attachedAs": attached})
	return nil
}

// handleEndNodeSession 结束另一台 Agent 上的一个会话。和关闭本机接入的标签不是一回事：
// 那只是不再接入，这里是让对方的会话结束。
func (s *Server) handleEndNodeSession(w http.ResponseWriter, r *http.Request) error {
	nodeID, sid := r.PathValue("id"), r.PathValue("sid")
	name, _, err := s.peerNode(nodeID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.dialer.EndSession(ctx, nodeID, sid, s.peerFrom()); err != nil {
		return s.peerError(err, name)
	}
	logx.Machine(s.connLog, nodeID, name).Warn("已结束另一台 Agent 上的会话", "peerSession", sid, "from", r.RemoteAddr)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	return nil
}

// createPeerSession 接入另一台 Agent 上的会话 peerID。同一个对方会话在本机至多接入一次：
// 已经接入着时返回已有的那个（200），浏览器切换过去就行。
func (s *Server) createPeerSession(w http.ResponseWriter, r *http.Request, nodeID, peerID string, cols, rows int) error {
	name, mode, err := s.peerNode(nodeID)
	if err != nil {
		return err
	}
	if peerID == "" {
		return badRequest("缺少要接入的会话")
	}
	for _, info := range s.sessions.List() {
		if info.Kind == kindPeer && info.Path == nodeID && info.Peer == peerID && !info.Exited {
			writeJSON(w, http.StatusOK, map[string]any{"session": info, "existing": true})
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	// 先看一眼列表：拿到标题，也把"版本不支持、没有允许、没有这个会话"在开会话进程之前分清楚。
	list, err := s.peerSessions(ctx, nodeID, name)
	if err != nil {
		return err
	}
	title := ""
	found := false
	for _, v := range list {
		if v.ID == peerID {
			title, found = v.Title, true
		}
	}
	if !found {
		return s.peerError(tunnel.ErrSessionGone, name)
	}
	meta := session.Meta{Title: title + " @ " + name, Path: nodeID, PathName: name, Transport: mode, Kind: kindPeer, Peer: peerID, Cols: cols, Rows: rows}
	sess, err := s.startAttach(ctx, meta)
	if err != nil {
		msg := "接入不了“" + name + "”上的会话"
		if err.Error() != "" {
			msg += "：" + err.Error()
		}
		logx.Machine(s.connLog, nodeID, name).Warn("接入另一台 Agent 上的会话失败", "peerSession", peerID, "reply", msg)
		return &apiError{Status: http.StatusBadGateway, Code: "SHELL_FAILED", Message: msg}
	}
	logx.Machine(s.connLog, nodeID, name).Info("已接入另一台 Agent 上的会话", "session", sess.Info().ID, "peerSession", peerID, "title", title)
	writeJSON(w, http.StatusCreated, map[string]any{"session": sess.Info()})
	return nil
}

// startAttach 起一个会话进程，接入 meta.Path 那台 Agent 上的会话 meta.Peer，并登记成本机的
// 会话。失败时返回的错误是对方或会话进程给的原因，可能是空的。
func (s *Server) startAttach(ctx context.Context, meta session.Meta) (*session.Session, error) {
	link, err := s.spawnHolder(ctx)
	if err != nil {
		return nil, err
	}
	// 会话进程在应答 start 之前就会来要载体（attachDial），那时会话还没有登记：先把这条
	// 通道该报给 Relay 的种类和名称记下。
	s.rememberLabel(link.id, carrierLabel(meta))
	reply, err := link.request(ctx, ipc.Msg{T: "start", Attach: meta.Peer, Node: meta.Path, Cols: meta.Cols, Rows: meta.Rows, Meta: &meta}, "started")
	if err != nil || !reply.OK {
		link.Close()
		s.relayLabels.Delete(link.id)
		reason := ""
		if err == nil && reply.Err != nil {
			reason = reply.Err.Message
		}
		return nil, errors.New(reason)
	}
	link.markStarted()
	sess := s.sessions.AddWithID(link.id, time.Now(), link, meta)
	// 本机在对方那里的角色由会话进程随后告知；在那之前当作旁观。
	sess.SetUpstream(session.ControlState{})
	_ = link.send(ipc.Msg{T: "resume"})
	return sess, nil
}

// attachDial 替会话进程拨到另一台 Agent，接入它上面的会话。失败时 conn 为 nil，status 和 msg
// 是给会话进程的应答：410、403、426 表示不必再试，503 表示稍后再试。
func (s *Server) attachDial(ctx context.Context, sessionID, nodeID, peerID string, from int64, client string) (conn net.Conn, status int, msg string) {
	if nodeID == "" || peerID == "" {
		return nil, http.StatusBadRequest, "缺少节点或会话"
	}
	if _, err := s.account(); err != nil {
		if errors.Is(err, vault.ErrLocked) {
			return nil, http.StatusServiceUnavailable, "保险库已锁定，解锁后会自动接上"
		}
		return nil, http.StatusServiceUnavailable, "读不到节点的配置"
	}
	dctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	conn, err := s.dialer.DialAttach(tunnel.WithLabel(dctx, s.sessionLabel(sessionID)), nodeID,
		tunnel.AttachRequest{ID: peerID, Offset: from, Client: client, From: s.peerFrom()})
	clog := s.sessionLog(s.connLog, sessionID)
	switch {
	case err == nil:
		clog.Info("已拨到另一台 Agent，接入它的会话", "session", sessionID, "node", nodeID, "from", from)
		return conn, 0, ""
	case errors.Is(err, tunnel.ErrSessionGone):
		clog.Warn("对方已经没有要接入的会话", "session", sessionID, "node", nodeID)
		return nil, http.StatusGone, "对方的会话已不存在"
	case errors.Is(err, tunnel.ErrSessionsDisabled):
		clog.Warn("对方不允许接入它的会话", "session", sessionID, "node", nodeID)
		return nil, http.StatusForbidden, "对方不再允许其他 Agent 接入它的会话"
	case errors.Is(err, tunnel.ErrSessionsUnsupported):
		return nil, http.StatusUpgradeRequired, "对方的 Agent 版本不支持接入它的会话"
	}
	e := s.toAPIError(err)
	clog.Debug("拨不到另一台 Agent", "session", sessionID, "node", nodeID, "code", e.Code, "err", err)
	return nil, http.StatusServiceUnavailable, strings.TrimSuffix(e.Message, "。")
}

// TakeControl 实现 session.Taker：终端是另一台 Agent 上的会话时，让会话进程向对方要控制权。
// 别的会话用不到（它们没有上游状态，session 不会调用）。
func (l *holderLink) TakeControl() {
	_ = l.send(ipc.Msg{T: "take"})
}
