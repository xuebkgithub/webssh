package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/xuebkgithub/webssh/internal/asset"
	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/session"
	"github.com/xuebkgithub/webssh/internal/vault"
)

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) error {
	writeJSON(w, http.StatusOK, map[string]any{"sessions": s.sessionViews(r)})
	return nil
}

func (s *Server) handleCloseSession(w http.ResponseWriter, r *http.Request) error {
	sess, err := s.sessionFor(r)
	if err != nil {
		return err
	}
	info := sess.Info()
	if info.Kind == "remote" && info.Peer != "" && !info.Exited {
		// 本机打开的远程终端（新方式）：先告诉对方本机不用了，再放下本机的接入。先后不能反：
		// 对方要数"除了本机还有没有别的连接附着"，那时本机的接入还在才数得准。
		s.releaseRemote(info.Path, info.PathName, info.Peer)
	}
	if err := s.sessions.Close(r.PathValue("id")); err != nil {
		return err
	}
	s.relayLabels.Delete(info.ID)
	if info.Kind == kindFiles {
		mid, mname := info.Meta.Machine()
		logx.Machine(s.filesLog, mid, mname).Info("已关闭文件会话", "session", info.ID, "from", r.RemoteAddr)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	return nil
}

// opened 是一条已经登录到资产的连接，还没有决定在上面开终端还是开文件。
type opened struct {
	a     asset.Asset
	it    vault.Item
	res   *connectResult
	known string // 连接之前已经信任的主机公钥；空表示这次是首次连接
}

// openAsset 取出资产并完成 SSH 登录。终端会话和文件会话共用。
func (s *Server) openAsset(ctx context.Context, v *vault.Vault, assetID, acceptHostKey, wantPath string) (*opened, error) {
	it, err := v.Item(assetID)
	if err != nil {
		return nil, err
	}
	a, ok := asset.FromItem(it)
	if !ok || a.IsForward() {
		return nil, vault.ErrNotFound
	}
	known := a.HostKey
	if known == "" {
		known = s.hostKeys.get(a.ID)
	}
	accept := ""
	if known == "" {
		accept = acceptHostKey
	}
	res, err := s.connectAsset(ctx, a, known, accept, wantPath)
	if err != nil {
		return nil, err
	}
	return &opened{a: a, it: it, res: res, known: known}, nil
}

// rememberHost 把刚确认的主机公钥和自动找到的出口节点写回条目。写不回去时返回一句提示。
func (s *Server) rememberHost(v *vault.Vault, o *opened, wantPath string) (warning string) {
	a, it, res, known := o.a, o.it, o.res, o.known
	// 自动找到的出口节点记回条目，下次不用再逐个探测。用户手动指定路径的那次不算。
	learnedNode := res.node != "" && a.ExitNode == "" && wantPath == ""
	if known != "" && !learnedNode {
		return ""
	}
	if known == "" {
		// 刚确认的公钥：先记在本机，再写回保险库；写不回去（离线等）就留到下次同步。
		s.hostKeys.set(a.ID, res.presented)
		it.SetField(asset.FieldHostKey, res.presented, vault.FieldText)
	}
	if learnedNode {
		it.SetField(asset.FieldExitNode, res.node, vault.FieldText)
	}
	sctx, scancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer scancel()
	if _, err := v.SaveItem(sctx, it); err != nil {
		if known == "" {
			warning = "主机公钥已记在本机，联网同步后会写回保险库"
		}
		s.vaultLog.Warn("主机公钥或出口节点暂时无法写回保险库", "asset", a.ID, "err", err)
	} else if known == "" {
		s.hostKeys.set(a.ID, "")
	}
	return warning
}

// handleCreateSession 发起到某条资产的 SSH 连接。首次连接返回 HOST_KEY_UNKNOWN
// 和指纹；用户确认后带 acceptHostKey 重新提交，Agent 再次握手并核对主机出示的
// 公钥与用户确认的指纹一致，才发送凭据、写入保险库。
func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) error {
	v, err := s.unlockedVault()
	if err != nil {
		return err
	}
	var in struct {
		AssetID       string `json:"assetId"`
		Cols          int    `json:"cols"`
		Rows          int    `json:"rows"`
		AcceptHostKey string `json:"acceptHostKey"`
		// Path 指定路径："direct" 或出口节点 ID。为空时按资产的路由设置自动选择。
		Path string `json:"path"`
		// Kind 为 "local" 时打开本机终端；为 "remote" 时打开 Node 那台 Agent 的终端。都不需要 assetId。
		Kind string `json:"kind"`
		Node string `json:"node"`
		// Session 只用于 kind 为 "peer"：要接入的、Node 那台 Agent 上的会话 ID。
		Session string `json:"session"`
	}
	if err := readJSON(r, &in); err != nil {
		return err
	}
	if in.Cols < 2 || in.Rows < 1 || in.Cols > 1000 || in.Rows > 1000 {
		in.Cols, in.Rows = 80, 24
	}
	if in.Kind == "local" {
		return s.createLocalSession(w, r, in.Cols, in.Rows)
	}
	if in.Kind == "remote" {
		return s.createRemoteSession(w, r, in.Node, in.Cols, in.Rows)
	}
	if in.Kind == kindPeer {
		return s.createPeerSession(w, r, in.Node, in.Session, in.Cols, in.Rows)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	o, err := s.openAsset(ctx, v, in.AssetID, in.AcceptHostKey, in.Path)
	if err != nil {
		return err
	}
	a, res := o.a, o.res
	link := res.link
	path := "direct"
	if res.node != "" {
		path = res.node
	}
	meta := session.Meta{AssetID: a.ID, Title: a.Name, Path: path, PathName: res.nodeName, Transport: res.transport, Cols: in.Cols, Rows: in.Rows}
	// 在会话进程里开终端。描述信息也交给它保存，主进程重启后靠它恢复会话列表。
	reply, err := link.request(ctx, ipc.Msg{T: "start", Cols: in.Cols, Rows: in.Rows, Meta: &meta}, "started")
	if err != nil || !reply.OK {
		link.Close()
		if err == nil && reply.Err != nil {
			err = errors.New(reply.Err.Message)
		}
		logx.Machine(s.connLog, a.ID, a.Name).Warn("已登录，但主机拒绝打开终端", "err", err)
		return &apiError{Status: http.StatusBadGateway, Code: "SHELL_FAILED", Message: "已登录，但主机拒绝打开终端"}
	}
	link.markStarted()

	warning := s.rememberHost(v, o, in.Path)

	sess := s.sessions.AddWithID(link.id, time.Now(), link, meta)
	// 让会话进程从头开始发输出。
	link.send(ipc.Msg{T: "resume"})
	if len(a.Commands) > 0 {
		// 启动命令只在这里执行：新建的 SSH 终端会话，每个会话一遍。附着到已有的会话、
		// 文件会话、本机终端、远程终端、接入的会话都不经过这里。
		// 只带走命令和用来记日志的名字：这个协程可能活几分钟，不让它拿着资产里的密码和私钥。
		go func(cmds []asset.Command, clog *slog.Logger) {
			n, err := runStartup(sess.Write, cmds, time.Sleep)
			switch {
			case err == nil:
				clog.Info("启动命令已全部发出", "session", sess.ID(), "sent", n)
			case errors.Is(err, session.ErrGone):
				clog.Info("会话已结束，剩下的启动命令不再执行", "session", sess.ID(), "sent", n, "total", len(cmds))
			default:
				clog.Warn("启动命令没有发完", "session", sess.ID(), "sent", n, "total", len(cmds), "err", err)
			}
		}(a.Commands, logx.Machine(s.connLog, a.ID, a.Name))
	}
	out := map[string]any{"session": sess.Info(), "steps": res.steps}
	if warning != "" {
		out["warning"] = warning
	}
	writeJSON(w, http.StatusCreated, out)
	return nil
}

// stream 是一条附着中的终端 WebSocket。
type stream struct {
	token  string
	cancel context.CancelFunc
}

// statsEvery 是终端数据流里 stats 帧的间隔。
var statsEvery = 2 * time.Second

type streamMsg struct {
	T     string `json:"t"`
	Cols  int    `json:"cols,omitempty"`
	Rows  int    `json:"rows,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
}

// clientID 取数据流地址里的标签页标识：1 到 64 个字母、数字、"-"、"_"。不合格的当作没带。
// 它不是凭据，只用来让同一个浏览器标签页重新连上来时沿用原来的角色（见 session.AttachAs）。
func clientID(r *http.Request) string {
	id := r.URL.Query().Get("client")
	if len(id) == 0 || len(id) > 64 {
		return ""
	}
	for _, c := range id {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
		if !ok {
			return ""
		}
	}
	return id
}

// handleStream 是终端数据流，帧格式见 docs/接口与协议.md 第 4 节。
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) error {
	sess, err := s.sessionFor(r)
	if err != nil {
		return err
	}
	// Origin 已在 guard 里按 Host 严格校验过。
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return nil
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 << 10)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	st := &stream{cancel: cancel}
	if c, err := r.Cookie(cookieName); err == nil {
		st.token = c.Value
	}
	s.mu.Lock()
	s.streams[st] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.streams, st)
		s.mu.Unlock()
	}()

	sub, replay, truncated, err := sess.AttachAs(clientID(r))
	if err != nil {
		conn.Close(websocket.StatusCode(4404), "SESSION_GONE")
		return nil
	}
	defer sub.Detach()

	sendJSON := func(v any) error {
		b, _ := json.Marshal(v)
		wctx, c := context.WithTimeout(ctx, 20*time.Second)
		defer c()
		return conn.Write(wctx, websocket.MessageText, b)
	}
	sendData := func(p []byte) error {
		frame := make([]byte, 1, 1+session.ChunkSize)
		for len(p) > 0 {
			n := min(len(p), session.ChunkSize)
			wctx, c := context.WithTimeout(ctx, 30*time.Second)
			err := conn.Write(wctx, websocket.MessageBinary, append(frame[:1], p[:n]...))
			c()
			if err != nil {
				return err
			}
			p = p[n:]
		}
		return nil
	}

	info := sess.Info()
	// 角色和尺寸：之后再变化的话，订阅者的队列里会有 control、size 事件跟上来。
	cs := sub.State()
	if err := sendJSON(map[string]any{"t": "status", "path": info.Path, "title": info.Title,
		"truncated": truncated, "replay": len(replay),
		"control": cs.You, "controlled": cs.Held, "cols": info.Cols, "rows": info.Rows}); err != nil {
		return nil
	}

	// 写：先重放缓冲，再转发实时输出。
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		defer cancel()
		if err := sendData(replay); err != nil {
			return
		}
		ping := time.NewTicker(25 * time.Second)
		defer ping.Stop()
		// 连接情况：每 2 秒一帧，只发给附着着的浏览器。速率是这两秒里的平均值。
		// 约定见 docs/接口与协议.md 第 4 节。
		statsTick := time.NewTicker(statsEvery)
		defer statsTick.Stop()
		prev, prevAt := s.connStatsOf(sess, info), time.Now()
		sendStats := func() error {
			cur, now := s.connStatsOf(sess, info), time.Now()
			secs := now.Sub(prevAt).Seconds()
			frame := map[string]any{"t": "stats", "via": s.viaOf(ctx, info), "bytesIn": cur.BytesIn, "bytesOut": cur.BytesOut,
				"reconnects": cur.Reconnects, "since": info.CreatedAt,
				"up": float64(cur.BytesIn-prev.BytesIn) / secs, "down": float64(cur.BytesOut-prev.BytesOut) / secs}
			if cur.RTTMs != nil {
				frame["rttMs"] = *cur.RTTMs
			}
			if cur.TunnelMs != nil {
				frame["tunnelMs"] = *cur.TunnelMs
			}
			prev, prevAt = cur, now
			return sendJSON(frame)
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-statsTick.C:
				if err := sendStats(); err != nil {
					return
				}
			case <-ping.C:
				pctx, c := context.WithTimeout(ctx, 20*time.Second)
				err := conn.Ping(pctx)
				c()
				if err != nil {
					return
				}
			case ev := <-sub.C:
				switch {
				case ev.Data != nil:
					if err := sendData(ev.Data); err != nil {
						return
					}
				case ev.Control != nil:
					if err := sendJSON(map[string]any{"t": "control", "you": ev.Control.You, "held": ev.Control.Held}); err != nil {
						return
					}
				case ev.Size != nil:
					if err := sendJSON(map[string]any{"t": "size", "cols": ev.Size.Cols, "rows": ev.Size.Rows}); err != nil {
						return
					}
				case ev.Notice != nil:
					if err := sendJSON(map[string]any{"t": "notice", "text": *ev.Notice}); err != nil {
						return
					}
				case ev.Exit != nil:
					// final：会话是被有意关掉的（例如 Relay 的管理员断开了它），error 是原因；
					// 界面据此不自动重新连接。
					_ = sendJSON(map[string]any{"t": "exit", "code": ev.Exit.ExitCode, "error": ev.Exit.ExitError, "final": ev.Exit.ExitFinal})
					conn.Close(websocket.StatusNormalClosure, "exit")
					return
				case ev.Kicked:
					sendJSON(map[string]any{"t": "error", "code": "SLOW_CONSUMER", "message": "浏览器处理输出太慢，已断开，请重新附着"})
					conn.Close(websocket.StatusCode(4408), "SLOW_CONSUMER")
					return
				}
			}
		}
	}()

	// 读：键盘输入、窗口尺寸、渲染确认、接管。输入和尺寸只有控制端的生效，由 sub 判断。
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		if typ == websocket.MessageBinary {
			if len(data) > 1 && data[0] == 0x01 {
				if err := sub.Write(data[1:]); err != nil {
					break
				}
			}
			continue
		}
		var m streamMsg
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.T {
		case "resize":
			// 尺寸不合理、或者不是控制端：不调整，也不用告诉浏览器。
			_ = sub.Resize(m.Cols, m.Rows)
		case "take":
			if sub.Take() {
				mid, mname := info.Machine()
				logx.Machine(s.connLog, mid, mname).Info("已接管终端的控制", "session", info.ID, "title", info.Title, "from", r.RemoteAddr)
			}
		case "ack":
			sub.Ack(m.Bytes)
		}
	}
	cancel()
	<-writerDone
	return nil
}
