package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
	"unicode"

	"github.com/xuebkgithub/webssh/internal/asset"
	"github.com/xuebkgithub/webssh/internal/forward"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// 其他 Agent 查看和启停本机的端口转发（隧道协议版本 8），以及本机去管另一台 Agent 的转发。
// 启停走的是和本机界面相同的那几段代码（forwards.go），这里只多出放行、日志和错误的转述。

// peerForwardHooks 是本机作为出口节点时，交给隧道的那几个钩子。
func (s *Server) peerForwardHooks() *tunnel.PeerForwards {
	return &tunnel.PeerForwards{
		Allowed: func() bool { return !s.cfg.Get().NoPeerForwards },
		List:    s.peerForwardList,
		Start:   s.peerForwardStart,
		Stop:    s.peerForwardStop,
		Denied:  s.peerForwardDenied,
	}
}

// peerForwardDenied 记下一次因为开关关着而拒绝的请求。和上一条一模一样的拒绝 30 秒内只记一条：
// 对方的窗口要是不停地重试，不至于刷屏。
func (s *Server) peerForwardDenied(what, id, from string) {
	key := what + "\x00" + id + "\x00" + from
	d := &s.forwards.denied
	d.mu.Lock()
	repeat := key == d.last && time.Since(d.at) < 30*time.Second
	if !repeat {
		d.last, d.at = key, time.Now()
	}
	d.mu.Unlock()
	if !repeat {
		s.authLog.Warn("拒绝了其他 Agent 对本机端口转发的请求：本机没有允许", "what", what, "forward", peerForwardIDLabel(id), "from", peerLabel(from))
	}
}

// peerForwardIDLabel 把对方给的转发 ID 收拾成可以写进日志的样子。
func peerForwardIDLabel(id string) string {
	if id == "" || validPeerToken(id) {
		return id
	}
	return "（不合规的转发 ID）"
}

// peerForwardList 把本机的转发列给另一台 Agent。不算本机的用户活动，也不逐条记日志：
// 对方的窗口开着时每几秒问一次。
func (s *Server) peerForwardList(string) ([]byte, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	views, locked, err := s.forwardViews(ctx)
	if err != nil {
		return nil, false, err
	}
	b, err := json.Marshal(views)
	return b, locked, err
}

func (s *Server) peerForwardStart(id, from string) (string, *tunnel.ForwardCtlError) {
	if !validPeerToken(id) {
		return "", &tunnel.ForwardCtlError{Code: "NOT_FOUND", Message: "没有这条转发"}
	}
	// 已经按现在的设置在运行的不重启：对方再发一遍"启动"不该打断正在用的连接。
	name, listen, err := s.startForwardByID(id, true)
	if err == nil {
		s.authLog.Warn("其他 Agent 启动了本机的端口转发", "forward", id, "name", name, "listen", listen, "from", peerLabel(from))
		return listen, nil
	}
	fe := &tunnel.ForwardCtlError{Code: "FORWARD_FAILED"}
	var ae *apiError
	switch {
	case errors.Is(err, vault.ErrLocked):
		fe.Code, fe.Message = "PEER_VAULT_LOCKED", "保险库锁着"
	case errors.Is(err, vault.ErrNotFound):
		fe.Code, fe.Message = "NOT_FOUND", "没有这条转发"
	case errors.As(err, &ae):
		fe.Code, fe.Message = ae.Code, ae.Message
	default:
		fe.Message = s.toAPIError(err).Message
	}
	s.authLog.Warn("其他 Agent 没能启动本机的端口转发", "forward", id, "name", name, "code", fe.Code, "from", peerLabel(from))
	return "", fe
}

func (s *Server) peerForwardStop(id, from string) bool {
	if !validPeerToken(id) {
		return false
	}
	// 没在运行的不动：对方随手给一个 ID，不该在"手动停止"的记号里留下东西。
	var name string
	var stopped bool
	if _, running := s.forwards.mgr.Spec(id); running {
		name, stopped = s.stopForwardByID(id)
	} else {
		name = s.forwardName(id)
	}
	s.authLog.Warn("其他 Agent 停止了本机的端口转发", "forward", id, "name", name, "wasRunning", stopped, "from", peerLabel(from))
	return stopped
}

// forwardName 返回一条转发资产的名称，给日志用。保险库锁着或没有这条转发时为空。
func (s *Server) forwardName(id string) string {
	v := s.v()
	if v == nil || !v.Status().Unlocked {
		return ""
	}
	it, err := v.Item(id)
	if err != nil {
		return ""
	}
	if a, ok := asset.FromItem(it); ok && a.IsForward() {
		return a.Name
	}
	return ""
}

// peerForwardError 把管理另一台 Agent 的转发时隧道给的错误变成给浏览器的应答。
// start 为假表示这是一次停止（或列出），说明里的动词跟着变。
func (s *Server) peerForwardError(err error, name string, start bool) error {
	switch {
	case errors.Is(err, tunnel.ErrForwardsUnsupported):
		return &apiError{Status: http.StatusBadGateway, Code: "PEER_FORWARDS_UNSUPPORTED", Message: "“" + name + "”的 Agent 版本还不支持查看和启停它的端口转发，请先更新它"}
	case errors.Is(err, tunnel.ErrForwardsDisabled):
		return &apiError{Status: http.StatusForbidden, Code: "PEER_FORWARDS_DISABLED",
			Message: "“" + name + "”没有允许其他 Agent 查看和启停它的端口转发。要在那台机器自己的界面上打开这个开关"}
	}
	// 隧道是通的，对方答了一个错误码（列出时出错、它正忙）：错误码是对方给的，不带进应答。
	var te *tunnel.TargetError
	if errors.As(err, &te) {
		return &apiError{Status: http.StatusBadGateway, Code: "FORWARD_FAILED", Message: "“" + name + "”现在给不出它的端口转发，稍后再试"}
	}
	var fe *tunnel.ForwardCtlError
	if !errors.As(err, &fe) {
		return err
	}
	verb := "停止"
	if start {
		verb = "启动"
	}
	// 原因是对方写的，说的"本机"是它自己：前面标明是哪一台。
	msg := "“" + name + "”没能" + verb + "这条转发"
	if fe.Code == "BUSY" {
		msg += "：它正忙，稍后再试"
	} else if fe.Message != "" {
		msg += "：" + clipText(fe.Message)
	}
	switch fe.Code {
	case "PEER_VAULT_LOCKED":
		return &apiError{Status: http.StatusConflict, Code: fe.Code, Message: "“" + name + "”的保险库锁着，要先在那台机器上解锁才能启动转发"}
	case "NOT_FOUND":
		return &apiError{Status: http.StatusNotFound, Code: fe.Code, Message: "“" + name + "”上没有这条转发，它可能还没有同步到那台机器"}
	case "FORWARD_PORT_IN_USE":
		return &apiError{Status: http.StatusConflict, Code: fe.Code, Message: msg}
	case "FORWARD_PORT_DENIED":
		return &apiError{Status: http.StatusForbidden, Code: fe.Code, Message: msg}
	}
	return &apiError{Status: http.StatusBadGateway, Code: "FORWARD_FAILED", Message: msg}
}

// clipText 把对方给的一段文字收拾成可以显示的样子：去掉控制字符和看不见的格式字符，最多 300 个字。
func clipText(v string) string {
	out := make([]rune, 0, 300)
	for _, r := range v {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			continue
		}
		if out = append(out, r); len(out) == 300 {
			break
		}
	}
	return string(out)
}

// cleanPeerForwards 把对方给的转发列表收拾成可以交给浏览器的样子。对方是本账号的另一台 Agent，
// 但它给的东西不能原样转交：ID 会被界面拼进请求的路径，文字会显示出来。ID 不合规或状态不认识
// 的条目丢掉，文字截短，认不得的字段不带。
func cleanPeerForwards(raw []byte) ([]forwardView, error) {
	var in []forwardView
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	out := make([]forwardView, 0, len(in))
	for _, f := range in {
		if !validPeerToken(f.ID) || (f.ExitNode != "" && !validPeerToken(f.ExitNode)) {
			continue
		}
		switch f.State {
		case "stopped", forward.StateListening, forward.StateError:
		default:
			continue
		}
		switch f.Kind {
		case forward.KindTCP, forward.KindUDP, forward.KindSOCKS5:
		default:
			continue
		}
		if f.Web != "" && f.Web != "http" && f.Web != "https" {
			f.Web = ""
		}
		f.Name, f.Target, f.ExitName = clipText(f.Name), clipText(f.Target), clipText(f.ExitName)
		f.Error, f.LastError, f.Listen, f.Via = clipText(f.Error), clipText(f.LastError), clipText(f.Listen), clipText(f.Via)
		out = append(out, f)
		if len(out) == 1000 {
			break
		}
	}
	return out, nil
}

// handleNodeForwards 列出另一台 Agent 上的端口转发。locked 表示它的保险库锁着，这时只有正在运行的。
func (s *Server) handleNodeForwards(w http.ResponseWriter, r *http.Request) error {
	nodeID := r.PathValue("id")
	name, _, err := s.peerNode(nodeID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	raw, locked, err := s.dialer.Forwards(ctx, nodeID, s.peerFrom())
	if err != nil {
		s.forgetCaps(nodeID)
		return s.peerForwardError(err, name, false)
	}
	list, err := cleanPeerForwards(raw)
	if err != nil {
		return &apiError{Status: http.StatusBadGateway, Code: "PEER_FORWARDS_UNSUPPORTED", Message: "“" + name + "”给出的转发列表看不懂"}
	}
	writeJSON(w, http.StatusOK, map[string]any{"node": nodeID, "name": name, "forwards": list, "locked": locked})
	return nil
}

// handleStartNodeForward 让另一台 Agent 启动它的一条转发。
func (s *Server) handleStartNodeForward(w http.ResponseWriter, r *http.Request) error {
	nodeID, fid := r.PathValue("id"), r.PathValue("fid")
	name, _, err := s.peerNode(nodeID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	listen, err := s.dialer.StartForward(ctx, nodeID, fid, s.peerFrom())
	if err != nil {
		err = s.peerForwardError(err, name, true)
		logx.Machine(s.connLog, nodeID, name).Warn("没能启动另一台 Agent 上的端口转发", "forward", peerForwardIDLabel(fid), "reason", s.toAPIError(err).Code, "from", r.RemoteAddr)
		return err
	}
	logx.Machine(s.connLog, nodeID, name).Warn("已启动另一台 Agent 上的端口转发", "forward", fid, "listen", listen, "from", r.RemoteAddr)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "listen": listen})
	return nil
}

// handleStopNodeForward 让另一台 Agent 停止它的一条转发。
func (s *Server) handleStopNodeForward(w http.ResponseWriter, r *http.Request) error {
	nodeID, fid := r.PathValue("id"), r.PathValue("fid")
	name, _, err := s.peerNode(nodeID)
	if err != nil {
		return err
	}
	// 对方要等这条转发上的连接都关掉才应答。
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	stopped, err := s.dialer.StopForward(ctx, nodeID, fid, s.peerFrom())
	if err != nil {
		err = s.peerForwardError(err, name, false)
		logx.Machine(s.connLog, nodeID, name).Warn("没能停止另一台 Agent 上的端口转发", "forward", peerForwardIDLabel(fid), "reason", s.toAPIError(err).Code, "from", r.RemoteAddr)
		return err
	}
	logx.Machine(s.connLog, nodeID, name).Warn("已停止另一台 Agent 上的端口转发", "forward", fid, "wasRunning", stopped, "from", r.RemoteAddr)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stopped": stopped})
	return nil
}
