package webapi

import (
	"sync"
	"time"

	"github.com/xuebkgithub/webssh/internal/forward"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/session"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

// 向 Relay 上报会话在这一层要做的事（上报本身在 internal/tunnel 的 report.go）：
//
//   - 每一处经隧道拨号的地方说明这条通道是什么：种类、目标、名称。这些会报给 Relay，
//     它的管理员看得到。
//   - 通道是某个终端或文件会话的载体时，给出"结束这个会话"的做法：Relay 的管理员要求
//     断开时，只关通道的话会话进程会再拨一条接回来。

// relayEndedReason 是会话被 Relay 的管理员断开时，附着的一方看到的原因。
const relayEndedReason = "Relay 管理员断开了这个会话"

// relayEndNotifyLimit 是被 Relay 的管理员断开远程终端时，通知对方"本机不用了"最多等多久。
// 要明显短于 Agent 该照做的 2 秒。
const relayEndNotifyLimit = time.Second

// relayLabels 记着每个会话拨号时的标签（会话 ID → tunnel.Label，不含 End），续传时沿用：
// 会话的描述里没有目标地址。
type relayLabels = sync.Map

// forwardLabel 是端口转发里一条连接的标签。addr 是这条连接要去的地址。
func forwardLabel(kind string, spec forward.Spec, addr string) tunnel.Label {
	return tunnel.Label{Kind: kind, Target: addr, Name: spec.Name}
}

// carrierLabel 按会话的描述给它的载体取标签，没有目标地址。
func carrierLabel(meta session.Meta) tunnel.Label {
	switch {
	case meta.AssetID != "":
		// SSH 资产上的终端和文件，载体都是到那台主机的 SSH 连接。
		return tunnel.Label{Kind: "ssh", Name: meta.Title}
	case meta.Kind == "remote":
		return tunnel.Label{Kind: "shell", Name: meta.PathName}
	case meta.Kind == kindPeer:
		return tunnel.Label{Kind: "attach", Name: meta.PathName}
	case meta.Kind == kindFiles:
		return tunnel.Label{Kind: "files", Name: meta.PathName}
	}
	return tunnel.Label{Kind: "ssh", Name: meta.Title}
}

// rememberLabel 记下会话 id 拨号时的标签。
func (s *Server) rememberLabel(id string, l tunnel.Label) {
	l.End = nil
	s.relayLabels.Store(id, l)
}

// sessionLabel 返回会话 id 的载体该带的标签：拨号时记下的，没有就按会话的描述。
// End 是结束这个会话。
func (s *Server) sessionLabel(id string) tunnel.Label {
	l := tunnel.Label{Kind: "ssh"}
	if v, ok := s.relayLabels.Load(id); ok {
		l = v.(tunnel.Label)
	} else if sess, err := s.sessions.Get(id); err == nil {
		l = carrierLabel(sess.Info().Meta)
	}
	l.End = func() { s.endByRelay(id, nil) }
	return l
}

// endByRelay 结束被 Relay 的管理员断开的会话。link 是持有它的会话进程：会话还没有登记
// （连接刚建好，终端还没开）时直接让这个进程结束，随后的"开终端"会失败。
func (s *Server) endByRelay(id string, link *holderLink) {
	s.relayLabels.Delete(id)
	sess, err := s.sessions.Get(id)
	if err != nil {
		// 会话进程已经起来、会话还没登记的那一小段：找到这个进程，让它结束。
		if link == nil {
			s.internal.mu.Lock()
			link = s.internal.links[id]
			s.internal.mu.Unlock()
		}
		if link != nil {
			link.Close()
		}
		return
	}
	// 先记下原因：下面通知对方之后，对方可能先一步把终端收掉，那时附着的浏览器看到的
	// 也要是这个原因。
	sess.WillClose(relayEndedReason)
	info := sess.Info()
	if info.Kind == "remote" && info.Peer != "" && !info.Exited {
		// 和用户自己关闭时一样：先告诉对方本机不用了，再放下本机的接入。只等一小会儿：
		// Relay 在等这边照做，等久了它会把整条中转关掉；对方没应答的话它按保留时长自己回收。
		s.releaseRemoteWithin(info.Path, info.PathName, info.Peer, relayEndNotifyLimit)
	}
	_ = s.sessions.CloseWith(id, relayEndedReason)
}

// logRelayClose 把"Relay 的管理员断开了一条通道"记进连接日志。
func (s *Server) logRelayClose(nodeID string, ch tunnel.ChannelInfo) {
	name := nodeID
	if acc, err := s.account(); err == nil {
		if n, ok := acc.Node(nodeID); ok && n.Name != "" {
			name = n.Name
		}
	}
	logx.Machine(s.connLog, nodeID, name).Warn("Relay 管理员断开了会话", "kind", ch.Kind, "name", ch.Name, "target", ch.Target)
}
