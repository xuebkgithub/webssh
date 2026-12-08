package webapi

import (
	"encoding/json"
	"net"
	"sync"
	"time"

	"github.com/xuebkgithub/webssh/internal/peerwire"
	"github.com/xuebkgithub/webssh/internal/session"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

// 其他 Agent 查看和接入本机的终端会话（提供的一方）。
//
// 本账号的另一台 Agent 经隧道列出本机正在运行的终端会话、接入其中一个、或者结束它。
// 接入的一方在这里是会话的又一个订阅者，和本机的浏览器数据流（handleStream）是同一种：
// 谁是控制端只在 session.Session 一处判断。本机有一个开关，默认允许，只能在本机改。
// 约定见 docs/日志与会话持久化方案.md 第 4 节和 docs/接口与协议.md 第 6 节。
//
// 隧道只能确认对方持有本账号的隧道密钥，认不出是哪一台 Agent：日志里的 from 是对方自报的。

// kindPeer 是"接入着另一台 Agent 上的会话"的会话种类（接入的一方用）。
const kindPeer = "peer"

// peerSessionView 是给其他 Agent 看的一个会话。
type peerSessionView struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Kind       string    `json:"kind,omitempty"`
	Path       string    `json:"path"`
	PathName   string    `json:"pathName,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	Attached   int       `json:"attached"`
	Controlled bool      `json:"controlled"`
	Exited     bool      `json:"exited"`
}

// peerBridge 是一次接入。stop 关闭时桥结束，reason 是告诉对方的原因。
type peerBridge struct {
	session string
	// local 表示被接入的是本机终端的会话：它只在"允许其他 Agent 打开本机终端"打开时可见，
	// 那个开关关掉时这条桥也要断。
	local  bool
	once   sync.Once
	stop   chan struct{}
	reason string
}

func (b *peerBridge) end(reason string) {
	b.once.Do(func() {
		b.reason = reason
		close(b.stop)
	})
}

func (s *Server) peerHooks() *tunnel.PeerSessions {
	return &tunnel.PeerSessions{
		Allowed: func() bool { return !s.cfg.Get().NoPeerSessions },
		List:    s.peerList,
		End:     s.peerEnd,
		Attach:  s.peerAttach,
		Denied: func(what, id, from string) {
			s.authLog.Warn("拒绝了其他 Agent 对本机会话的请求：本机没有允许", "what", what, "session", peerIDLabel(id), "from", peerLabel(from))
		},
	}
}

// peerLabel 把对方自报的节点 ID 收拾成可以写进日志的样子：它不可信，可能很长或带换行。
func peerLabel(from string) string {
	if from == "" {
		return "（没有自报）"
	}
	if !validPeerToken(from) {
		return "（自报的节点 ID 不合规）"
	}
	return from
}

// peerIDLabel 把对方给的会话 ID 收拾成可以写进日志的样子：对方给的不一定真是一个会话 ID。
func peerIDLabel(id string) string {
	if id == "" || validPeerToken(id) {
		return id
	}
	return "（不合规的会话 ID）"
}

// validPeerToken 检查对方给的标识：1 到 64 个字母、数字、"-"、"_"。
func validPeerToken(v string) bool {
	if len(v) == 0 || len(v) > 64 {
		return false
	}
	for _, c := range v {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// peerVisible 报告一个会话对其他 Agent 可不可见：只有终端会话；命令行开的、本机自己从别处
// 接入的不算；本机终端的会话只在"允许其他 Agent 打开本机终端"也打开时可见。
func (s *Server) peerVisible(info session.Info) bool {
	if info.Kind == kindFiles || info.Kind == kindPeer || info.By == adminRemote {
		return false
	}
	if info.Path == pathLocal && !s.cfg.Get().RemoteShell {
		return false
	}
	return true
}

// peerSession 取一个对其他 Agent 可见的会话。
func (s *Server) peerSession(id string) (*session.Session, session.Info, bool) {
	sess, err := s.sessions.Get(id)
	if err != nil {
		return nil, session.Info{}, false
	}
	info := sess.Info()
	return sess, info, s.peerVisible(info)
}

func (s *Server) peerList(from string) ([]byte, error) {
	out := []peerSessionView{}
	for _, info := range s.sessions.List() {
		if s.peerVisible(info) {
			out = append(out, peerSessionView{ID: info.ID, Title: info.Title, Kind: info.Kind, Path: info.Path, PathName: info.PathName,
				CreatedAt: info.CreatedAt, Attached: info.Attached, Controlled: info.Controlled, Exited: info.Exited})
		}
	}
	return json.Marshal(out)
}

func (s *Server) peerEnd(id, from string) error {
	_, info, ok := s.peerSession(id)
	if !ok {
		s.authLog.Warn("其他 Agent 要结束的会话不存在或不可见", "session", peerIDLabel(id), "from", peerLabel(from))
		return tunnel.ErrSessionGone
	}
	if err := s.sessions.Close(id); err != nil {
		return tunnel.ErrSessionGone
	}
	s.authLog.Warn("其他 Agent 结束了本机的会话", "session", id, "title", info.Title, "from", peerLabel(from))
	return nil
}

// peerAdoptWait 是主进程启动之后，上一次运行留下的会话进程最多要多久才都连回来。
// 这段时间里找不到一个会话，不能断定它没了：让对方过一会儿再试。
const peerAdoptWait = 20 * time.Second

// stopping 报告主进程是不是正在退出。
func (s *Server) stopping() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

// peerReady 报告一个会话现在能不能按绝对偏移附着：主进程重启后接回的会话，要等会话进程
// 的第一次重放应答到了、起点定下来之后才行，不然偏移是错位的。
func (s *Server) peerReady(id string) bool {
	s.internal.mu.Lock()
	link := s.internal.links[id]
	s.internal.mu.Unlock()
	return link == nil || link.ready()
}

func (s *Server) peerAttach(req tunnel.AttachRequest) (func(net.Conn), error) {
	// 主进程正在退出：会话表马上清空，但会话本身还在会话进程里，下一次启动会接回来。
	// 这时不能告诉对方"会话已不存在"，让它过一会儿再试。
	if s.stopping() {
		return nil, tunnel.ErrSessionNotReady
	}
	sess, info, ok := s.peerSession(req.ID)
	if sess == nil && time.Since(s.born) < peerAdoptWait {
		return nil, tunnel.ErrSessionNotReady
	}
	if sess != nil && !s.peerReady(req.ID) {
		return nil, tunnel.ErrSessionNotReady
	}
	if !ok {
		s.authLog.Warn("其他 Agent 要接入的会话不存在或不可见", "session", peerIDLabel(req.ID), "from", peerLabel(req.From))
		return nil, tunnel.ErrSessionGone
	}
	return func(conn net.Conn) { s.servePeer(conn, sess, info, req) }, nil
}

// closePeerBridges 断开其他 Agent 的接入，会话本身不受影响。localOnly 为假是全部（放行的开关
// 被关掉）；为真是只断接入着本机终端会话的那些（"允许其他 Agent 打开本机终端"被关掉，
// 那些会话对其他 Agent 不再可见）。
func (s *Server) closePeerBridges(localOnly bool) {
	s.mu.Lock()
	n := 0
	for b := range s.peerBridges {
		if localOnly && !b.local {
			continue
		}
		// 对接入的一方来说都是"这个会话不再提供给你"，不必再试。
		reason := peerwire.ReasonDisabled
		if localOnly {
			reason = peerwire.ReasonSessionGone
		}
		b.end(reason)
		n++
	}
	s.mu.Unlock()
	if n > 0 {
		s.authLog.Warn("已断开其他 Agent 对本机会话的接入", "count", n)
	}
}

// peerWriteTimeout 是往对方写一帧最多等多久。对方卡住时这条桥要能自己结束。
const peerWriteTimeout = 30 * time.Second

// servePeer 在一条已经接受的通道上提供一个会话，直到通道关闭、会话结束或开关被关掉。
func (s *Server) servePeer(conn net.Conn, sess *session.Session, info session.Info, req tunnel.AttachRequest) {
	defer func() { _ = conn.Close() }()
	// 对方给的标识加上前缀：它和浏览器标签页的标识不在一个命名空间里，不能互相顶替。
	client := ""
	if validPeerToken(req.Client) {
		client = "peer:" + req.Client
	}
	sub, replay, base, err := sess.AttachAsFrom(client, req.Offset)
	if err != nil {
		// 主进程正在退出时会话只是被放下了，不是没了：直接断开，对方会重新接。
		if !s.stopping() {
			_ = peerwire.WriteJSON(conn, peerwire.TypeGone, peerwire.Gone{Reason: peerwire.ReasonSessionGone})
		}
		return
	}
	defer sub.Detach()

	b := &peerBridge{session: info.ID, local: info.Path == pathLocal, stop: make(chan struct{})}
	s.mu.Lock()
	s.peerBridges[b] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.peerBridges, b)
		s.mu.Unlock()
	}()
	// 通过检查之后、登记之前，开关可能刚好被关掉（那时遍历不到这条桥）：登记完再看一眼。
	if c := s.cfg.Get(); c.NoPeerSessions {
		b.end(peerwire.ReasonDisabled)
	} else if b.local && !c.RemoteShell {
		b.end(peerwire.ReasonSessionGone)
	}
	from := peerLabel(req.From)
	s.authLog.Info("其他 Agent 接入了本机的会话", "session", info.ID, "title", info.Title, "from", from, "offset", req.Offset)
	defer s.authLog.Info("其他 Agent 对本机会话的接入已结束", "session", info.ID, "title", info.Title, "from", from)

	// 写：每一帧都有时限，超时就关掉通道（读的一边随之出错退出）。
	var wmu sync.Mutex
	write := func(send func() error) error {
		wmu.Lock()
		defer wmu.Unlock()
		t := time.AfterFunc(peerWriteTimeout, func() { _ = conn.Close() })
		defer t.Stop()
		return send()
	}
	frame := func(typ peerwire.Type, v any) error {
		return write(func() error { return peerwire.WriteJSON(conn, typ, v) })
	}
	data := func(p []byte) error {
		for len(p) > 0 {
			n := min(len(p), session.ChunkSize)
			if err := write(func() error { return peerwire.Write(conn, peerwire.Data, p[:n]) }); err != nil {
				return err
			}
			p = p[n:]
		}
		return nil
	}

	// 附着之后的状态：之后再变化的话，订阅者的队列里会有事件跟上来。
	now := sess.Info()
	st := sub.State()
	if frame(peerwire.TypeHello, peerwire.Hello{Base: base, Control: st.You, Controlled: st.Held, Cols: now.Cols, Rows: now.Rows,
		Title: now.Title, Kind: now.Kind, Notice: now.Notice}) != nil {
		return
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		// 这一边结束时关掉通道，让下面的读循环也退出。
		defer func() { _ = conn.Close() }()
		if data(replay) != nil {
			return
		}
		for {
			select {
			case <-b.stop:
				_ = frame(peerwire.TypeGone, peerwire.Gone{Reason: b.reason})
				return
			case <-s.stop:
				return
			case ev := <-sub.C:
				var err error
				switch {
				case ev.Data != nil:
					err = data(ev.Data)
				case ev.Control != nil:
					err = frame(peerwire.TypeControl, peerwire.Control{You: ev.Control.You, Held: ev.Control.Held})
				case ev.Size != nil:
					err = frame(peerwire.TypeSize, peerwire.Size{Cols: ev.Size.Cols, Rows: ev.Size.Rows})
				case ev.Notice != nil:
					err = frame(peerwire.TypeNotice, peerwire.Notice{Text: *ev.Notice})
				case ev.Exit != nil:
					// 主进程退出时放下会话，订阅者收到的也是"结束"：那不是会话真的结束了，
					// 不能告诉对方。直接断开，它会重新接上。
					if !s.stopping() {
						_ = frame(peerwire.TypeExit, peerwire.Exit{Code: ev.Exit.ExitCode, Error: ev.Exit.ExitError})
					}
					return
				case ev.Kicked:
					_ = frame(peerwire.TypeGone, peerwire.Gone{Reason: peerwire.ReasonSlow})
					return
				}
				if err != nil {
					return
				}
			}
		}
	}()

	// 读：键盘输入、确认、尺寸、接管。输入和尺寸只有控制端的生效，由 sub 判断。
	for {
		typ, payload, err := peerwire.Read(conn)
		if err != nil {
			break
		}
		switch typ {
		case peerwire.Data:
			if sub.Write(payload) != nil {
				// 会话已经结束：写的一边会收到结束事件并告诉对方。
				continue
			}
		case peerwire.TypeAck:
			var a peerwire.Ack
			if peerwire.Decode(payload, &a) == nil {
				sub.Ack(a.Offset - base)
			}
		case peerwire.TypeResize:
			var sz peerwire.Size
			if peerwire.Decode(payload, &sz) == nil {
				_ = sub.Resize(sz.Cols, sz.Rows)
			}
		case peerwire.Take:
			if sub.Take() {
				s.authLog.Info("其他 Agent 接管了本机会话的控制", "session", info.ID, "title", info.Title, "from", from)
			}
		}
	}
	_ = conn.Close()
	b.end("")
	<-writerDone
}
