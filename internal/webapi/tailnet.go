package webapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/session"
	"github.com/xuebkgithub/webssh/internal/tsnode"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

// tailnet 是接口层用到的 Tailscale 能力。正式实现是 *tsnode.Node，测试里换成假的。
type tailnet interface {
	node.Tailnet
	Start() error
	Join() error
	Leave(ctx context.Context) error
	Close()
	Status(ctx context.Context) tsnode.Status
	Dial(ctx context.Context, addr string) (net.Conn, error)
	Peers(ctx context.Context) (map[string]tsnode.Peer, error)
	Diag(ctx context.Context) (*tsnode.Diag, error)
	Ping(ctx context.Context, addr string) (*tsnode.PingResult, error)
}

func (s *Server) setTailnet(t tailnet) {
	s.tailnet = t
	s.node.Tailnet = t
}

// transport 返回当前的传输方式：优先用保险库里的，锁定时退回本机出口节点保存的那份。
func (s *Server) transport() string {
	if acc, err := s.account(); err == nil {
		return acc.Mode()
	}
	if l := s.node.Local(); l != nil {
		return l.Mode()
	}
	return node.TransportTailscale
}

// dialNode 是隧道的传输：取得一条到出口节点的字节流。走 Tailscale 还是 Relay 由账号
// 设置决定，两者之间不自动回退。对端的身份由隧道的 SSH 层校验，不依赖这里。
func (s *Server) dialNode(ctx context.Context, nodeID string) (net.Conn, error) {
	acc, err := s.account()
	if err != nil {
		return nil, err
	}
	if acc.Mode() == node.TransportRelay {
		return tunnel.RelayTransport(func() tunnel.RelayConfig { return acc.Relay })(ctx, nodeID)
	}
	n, ok := acc.Node(nodeID)
	if !ok {
		return nil, fmt.Errorf("%w: 配置里没有这个出口节点", tunnel.ErrNodeOffline)
	}
	if n.TailnetAddr == "" {
		return nil, fmt.Errorf("%w: 它还没有登记 Tailscale 地址，请在那台机器上加入 Tailscale 网络后重新登记", tunnel.ErrNodeOffline)
	}
	conn, err := s.tailnet.Dial(ctx, n.TailnetAddr)
	if errors.Is(err, tsnode.ErrUnreachable) {
		return nil, fmt.Errorf("%w: %s", tunnel.ErrNodeOffline, strings.TrimPrefix(err.Error(), "tsnode: "))
	}
	if err != nil {
		return nil, err
	}
	s.tailAddrs.Store(nodeID, n.TailnetAddr)
	return conn, nil
}

// onlineNodes 返回当前在线的出口节点 ID，不含本机。
func (s *Server) onlineNodes(ctx context.Context, acc *node.Account, self string) ([]string, error) {
	var ids []string
	if acc.Mode() == node.TransportRelay {
		if !acc.Relay.Configured() {
			return nil, tunnel.ErrNotConfigured
		}
		rs, err := s.refreshRelay(ctx)
		if err != nil {
			return nil, err
		}
		for _, n := range rs.Nodes {
			if _, ok := acc.Node(n.ID); ok && n.ID != self {
				ids = append(ids, n.ID)
			}
		}
		return ids, nil
	}
	peers, err := s.tailnet.Peers(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range acc.Nodes {
		if n.ID != self && n.TailnetAddr != "" && peers[n.TailnetAddr].Online {
			ids = append(ids, n.ID)
		}
	}
	return ids, nil
}

// sessionView 是会话列表里的一项：会话本身，加上此刻 Agent 之间实际走的路径。
type sessionView struct {
	session.Info
	// Via 只在经 Tailscale 时有值："p2p"、"derp:<区域>" 或 "peer-relay"。
	// 路径会变（刚连上时常是 DERP，随后升级为直连），所以每次列出时现查。
	Via string `json:"via,omitempty"`
	// OpenerName 只在会话是另一台 Agent 打开的本机终端时有值：那台 Agent 的名称。
	OpenerName string `json:"openerName,omitempty"`
	connStats
}

// connStats 是一个会话的连接情况，会话列表和终端数据流里的 stats 帧都用它。
type connStats struct {
	// RTTMs 是本机到目标主机的往返时间（毫秒），含途经的出口节点；量不了或还没量过时没有。
	RTTMs *float64 `json:"rttMs,omitempty"`
	// TunnelMs 是本机到出口节点这一段的往返时间；直连和本机终端没有。
	TunnelMs *float64 `json:"tunnelMs,omitempty"`
	BytesIn  int64    `json:"bytesIn"`  // 累计发往主机
	BytesOut int64    `json:"bytesOut"` // 累计从主机收到
	// Reconnects 是连接中断后自己接上的次数。
	Reconnects int `json:"reconnects"`
}

func durMs(d time.Duration) *float64 {
	if d <= 0 {
		return nil
	}
	v := float64(d.Microseconds()) / 1000
	return &v
}

// connStatsOf 汇总一个会话的连接情况。
func (s *Server) connStatsOf(sess *session.Session, info session.Info) connStats {
	st := sess.Stats()
	out := connStats{RTTMs: durMs(st.RTT), BytesIn: st.BytesIn, BytesOut: st.BytesOut, Reconnects: st.Interruptions}
	if info.Path != "" && info.Path != "direct" && info.Path != pathLocal {
		out.TunnelMs = durMs(s.dialer.RTT(info.Path))
		if info.Kind == "remote" && out.RTTMs == nil {
			// 另一台 Agent 的终端：目标就是那台 Agent，隧道这一段就是全程。
			out.RTTMs = out.TunnelMs
		}
	}
	return out
}

// peersCached 返回 tailnet 里的设备。几个终端同时在看时，3 秒内只查一次。
func (s *Server) peersCached(ctx context.Context) map[string]tsnode.Peer {
	s.peersMu.Lock()
	defer s.peersMu.Unlock()
	if time.Since(s.peersAt) > 3*time.Second {
		peers, _ := s.tailnet.Peers(ctx)
		if peers == nil {
			peers = map[string]tsnode.Peer{}
		}
		s.peers, s.peersAt = peers, time.Now()
	}
	return s.peers
}

// viaOf 返回一个经 Tailscale 的会话此刻走的路径，其余的返回空。
func (s *Server) viaOf(ctx context.Context, info session.Info) string {
	if info.Transport != node.TransportTailscale || info.Exited {
		return ""
	}
	addr, ok := s.tailAddrs.Load(info.Path)
	if !ok {
		return ""
	}
	return s.peersCached(ctx)[addr.(string)].Path
}

func (s *Server) sessionViews(r *http.Request) []sessionView {
	ctx := r.Context()
	list := s.sessions.List()
	if !fromAdmin(r) {
		// 命令行（ls、cp）开的文件会话是它自己的，不在浏览器里冒出一个标签。
		kept := list[:0]
		for _, info := range list {
			if info.By != adminRemote {
				kept = append(kept, info)
			}
		}
		list = kept
	}
	if !s.localShellAllowed(r) {
		// 这个浏览器不能用本机终端：已经开着的也不给它看。
		kept := list[:0]
		for _, info := range list {
			if info.Path != pathLocal {
				kept = append(kept, info)
			}
		}
		list = kept
	}
	out := make([]sessionView, len(list))
	for i, info := range list {
		out[i].Info = info
		out[i].Via = s.viaOf(ctx, info)
		if info.Opener != "" {
			out[i].OpenerName = s.openerName(info.Opener)
		}
		if sess, err := s.sessions.Get(info.ID); err == nil {
			out[i].connStats = s.connStatsOf(sess, info)
		}
	}
	return out
}

func (s *Server) handleGetTailnet(w http.ResponseWriter, r *http.Request) error {
	st := s.tailnet.Status(r.Context())
	if st.State == tsnode.StateRunning {
		// 刚入网或重新入网后，让出口节点的登记跟上新的地址。
		if v := s.v(); v != nil && v.Status().Unlocked {
			s.reconcileNode(v)
		}
	}
	writeJSON(w, http.StatusOK, st)
	return nil
}

// handleJoinTailnet 启动内嵌节点。响应里的状态通常还没有登录链接，前端接着轮询 GET /tailnet。
func (s *Server) handleJoinTailnet(w http.ResponseWriter, r *http.Request) error {
	if err := s.tailnet.Join(); err != nil {
		return &apiError{Status: http.StatusBadGateway, Code: "TAILNET_FAILED", Message: err.Error()}
	}
	writeJSON(w, http.StatusOK, s.tailnet.Status(r.Context()))
	return nil
}

// handleLeaveTailnet 登出并删除本机的 Tailscale 状态。本机若是出口节点，它随之离线。
func (s *Server) handleLeaveTailnet(w http.ResponseWriter, r *http.Request) error {
	s.dialer.Close()
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.tailnet.Leave(ctx); err != nil {
		return &apiError{Status: http.StatusInternalServerError, Code: "TAILNET_FAILED", Message: "本机的 Tailscale 状态没有删干净：" + err.Error()}
	}
	writeJSON(w, http.StatusOK, s.tailnet.Status(r.Context()))
	return nil
}

// handlePutTransport 切换账号的传输方式，写入保险库，同账号的其他 Agent 同步后跟着切换。
func (s *Server) handlePutTransport(w http.ResponseWriter, r *http.Request) error {
	v, err := s.unlockedVault()
	if err != nil {
		return err
	}
	var in struct {
		Transport string `json:"transport"`
	}
	if err := readJSON(r, &in); err != nil {
		return err
	}
	if in.Transport != node.TransportTailscale && in.Transport != node.TransportRelay {
		return badRequest("传输方式只能是 tailscale 或 relay")
	}
	acc, err := node.LoadAccount(v)
	if err != nil {
		return err
	}
	if acc.Mode() != in.Transport {
		acc.Transport = in.Transport
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if err := acc.Save(ctx, v); err != nil {
			return err
		}
		s.dialer.Close() // 旧传输上的隧道不再复用
		s.reconcileNode(v)
		s.refreshRelay(ctx)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "relay": s.relaySummary()})
	return nil
}
