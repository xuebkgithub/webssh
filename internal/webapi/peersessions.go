package webapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	// sub 是这次接入在会话里的订阅者。
	sub *session.Subscriber
	// from 是接入的一方自报的标识；opener 是会话的打开者（不是别的 Agent 打开的会话为空）。
	// 两者相等的桥是打开者自己的接入：它由"允许其他 Agent 打开本机终端"授权，
	// 接入的开关关掉时不断开。
	from, opener string
	// local 表示被接入的是本机终端的会话：它只在"允许其他 Agent 打开本机终端"打开时可见，
	// 那个开关关掉时这条桥也要断。
	local bool
	// client 表示接入的是远程客户端：它只看令牌的范围，不归 Agent 之间的开关管。
	client bool
	once   sync.Once
	stop   chan struct{}
	reason string
}

// byOpener 报告这条桥是不是会话的打开者自己的接入。
func (b *peerBridge) byOpener() bool { return b.opener != "" && b.from == b.opener }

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
		Open:   s.peerOpen,
		Opened: s.peerOpened,
	}
}

// peerFrom 返回本机向其他 Agent 自报的标识：登记过的是节点 ID；没登记的用设备标识算出的
// 一个固定的记号，这样对方认得出"还是那一台"，又看不到设备标识本身。
func (s *Server) peerFrom() string {
	if id := s.node.NodeID(); id != "" {
		return id
	}
	if d := s.cfg.Get().DeviceID; d != "" {
		sum := sha256.Sum256([]byte("webssh-peer:" + d))
		return "d-" + hex.EncodeToString(sum[:6])
	}
	return ""
}

// openerName 返回打开者的名称：节点名单里有的用它的名称，否则只说是另一台 Agent。
func (s *Server) openerName(opener string) string {
	if acc, err := s.account(); err == nil {
		if n, ok := acc.Node(opener); ok && n.Name != "" {
			return n.Name
		}
	}
	return "另一台 Agent"
}

// peerOpen 替另一台 Agent 新建一个本机终端会话（隧道已经确认"允许其他 Agent 打开本机终端"
// 是打开的）。它是本机的会话：本机的浏览器直接附着，对方随后用接入的方式使用它。
func (s *Server) peerOpen(cols, rows int, from string) (string, error) {
	if !validPeerToken(from) {
		s.authLog.Warn("拒绝了其他 Agent 打开本机终端的请求：它没有自报合规的标识", "from", peerLabel(from))
		return "", errors.New("对方没有自报合规的标识")
	}
	if s.stopping() {
		return "", errors.New("那台 Agent 正在退出")
	}
	// 尺寸是对方给的：和浏览器开会话时一样，不合理的换成默认值。
	if cols < 2 || rows < 1 || cols > 1000 || rows > 1000 {
		cols, rows = 80, 24
	}
	// 时限要明显短于隧道保活等应答的时间。
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, err := s.startLocalSession(ctx, cols, rows, from)
	if err != nil {
		// 具体原因已经记在本机的日志里，不发给对方。
		return "", errors.New("那台机器上的终端没能启动，原因见它的日志")
	}
	info := sess.Info()
	// 开关可能刚好在这期间被关掉（那时的清理遍历不到这个会话）：建好再看一眼。
	if !s.cfg.Get().RemoteShell {
		_ = s.sessions.Close(info.ID)
		return "", errors.New("那台 Agent 不再允许其他 Agent 打开它的终端")
	}
	s.authLog.Info("其他 Agent 打开了本机终端", "session", info.ID, "title", info.Title, "from", from)
	// 对方可能已经不等这个应答了（浏览器取消了请求、隧道断了），那样没人知道这个会话的 ID。
	// 过一会儿打开者还没来接入、本机也没人附着，就收掉，不等保留时长。
	s.openClaimed.Store(info.ID, false)
	time.AfterFunc(openClaimWait, func() {
		if claimed, _ := s.openClaimed.LoadAndDelete(info.ID); claimed == true || s.stopping() {
			return
		}
		if sess.AttachedExcept(func(*session.Subscriber) bool { return false }) > 0 {
			return
		}
		if s.sessions.Close(info.ID) == nil {
			s.authLog.Warn("其他 Agent 打开的本机终端一直没有人接入，已结束", "session", info.ID, "from", from)
		}
	})
	return info.ID, nil
}

// openClaimWait 是替别的 Agent 建好本机终端之后，等它来接入的时间。正常情况下它在一两秒内
// 就来；这里留得宽，只为收掉对方已经放弃的那些。测试会改短。
var openClaimWait = 45 * time.Second

// peerOpened 报告会话 id 是不是自报为 from 的那台 Agent 打开的。ready 为假表示现在说不准：
// 主进程正在退出，或者刚启动、上一次运行留下的会话还在接回来（和 peerAttach 是同一个判断）。
func (s *Server) peerOpened(id, from string) (opened, ready bool) {
	if !validPeerToken(from) {
		return false, true
	}
	if s.stopping() {
		return false, false
	}
	sess, err := s.sessions.Get(id)
	if err != nil {
		return false, time.Since(s.born) >= peerAdoptWait
	}
	return sess.Info().Opener == from, true
}

// attachedExcept 返回一个会话此刻的附着数，不算 skip 为真的那些桥。数的是会话自己的订阅者
// （在会话的锁里一次数完）：一条桥被会话踢掉或者刚分离、但还没从登记表里拿掉时，它已经
// 不在订阅者里，不会被多减一次。刚附着还没登记的桥会被算作"别的附着"，偏向保留会话。
func (s *Server) attachedExcept(sess *session.Session, skip func(*peerBridge) bool) int {
	id := sess.ID()
	skipped := map[*session.Subscriber]bool{}
	s.mu.Lock()
	for b := range s.peerBridges {
		if b.session == id && skip(b) {
			skipped[b.sub] = true
		}
	}
	s.mu.Unlock()
	return sess.AttachedExcept(func(sub *session.Subscriber) bool { return skipped[sub] })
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
	if info.Kind == kindFiles || info.Peer != "" || info.By == adminRemote {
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
		// 请求方自己打开的终端不列给它：它已经有那个标签了，再接入一次只会重复。
		if info.Opener != "" && info.Opener == from {
			continue
		}
		if s.peerVisible(info) {
			out = append(out, peerSessionView{ID: info.ID, Title: info.Title, Kind: info.Kind, Path: info.Path, PathName: info.PathName,
				CreatedAt: info.CreatedAt, Attached: info.Attached, Controlled: info.Controlled, Exited: info.Exited})
		}
	}
	return json.Marshal(out)
}

func (s *Server) peerEnd(id, from string, ifUnused bool) error {
	sess, info, ok := s.peerSession(id)
	if !ok {
		s.authLog.Warn("其他 Agent 要结束的会话不存在或不可见", "session", peerIDLabel(id), "from", peerLabel(from))
		return tunnel.ErrSessionGone
	}
	// 打开者关掉它的标签：除它之外还有连接附着（本机的浏览器，或别的 Agent）时，终端留给它们。
	if ifUnused {
		if n := s.attachedExcept(sess, func(b *peerBridge) bool { return b.from == from }); n > 0 {
			s.authLog.Info("其他 Agent 不再使用它打开的本机终端，还有别的连接附着，会话保留", "session", id, "title", info.Title, "from", peerLabel(from), "attached", n)
			return nil
		}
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
		if b.client || (localOnly && !b.local) {
			continue
		}
		// 对接入的一方来说都是"这个会话不再提供给你"，不必再试。
		reason := peerwire.ReasonDisabled
		if localOnly {
			reason = peerwire.ReasonSessionGone
		} else if b.byOpener() {
			// 打开者自己的接入不归这个开关管。
			continue
		}
		b.end(reason)
		n++
	}
	s.mu.Unlock()
	if n > 0 {
		s.authLog.Warn("已断开其他 Agent 对本机会话的接入", "count", n)
	}
}

// endBridgesOf 断开其他 Agent 对会话 id 的全部接入，reason 是告诉它们的原因。
func (s *Server) endBridgesOf(id, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for b := range s.peerBridges {
		if b.session == id {
			b.end(reason)
		}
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

	b := &peerBridge{session: info.ID, local: info.Path == pathLocal, sub: sub, from: req.From, opener: info.Opener, client: req.ViaGate, stop: make(chan struct{})}
	if b.byOpener() {
		// 打开者来接入了：这个会话有人认领（见 peerOpen）。
		s.openClaimed.CompareAndSwap(info.ID, false, true)
	}
	s.mu.Lock()
	s.peerBridges[b] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.peerBridges, b)
		s.mu.Unlock()
	}()
	// 通过检查之后、登记之前，开关可能刚好被关掉（那时遍历不到这条桥）：登记完再看一眼。
	if c := s.cfg.Get(); b.local && !c.RemoteShell {
		b.end(peerwire.ReasonSessionGone)
	} else if c.NoPeerSessions && !b.byOpener() {
		b.end(peerwire.ReasonDisabled)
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
					// 这条桥已经被要求带着原因断开（随后会话才结束）：告诉对方的是那个原因。
					select {
					case <-b.stop:
						_ = frame(peerwire.TypeGone, peerwire.Gone{Reason: b.reason})
						return
					default:
					}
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
