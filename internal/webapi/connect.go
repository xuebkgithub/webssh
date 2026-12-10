package webapi

import (
	"context"
	"errors"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xuebkgithub/webssh/internal/asset"
	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/sshx"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

const (
	// 有出口节点可退时，直连只探测这么久。
	directProbe = 1500 * time.Millisecond
	directWait  = 10 * time.Second
	pathTTL     = 3 * time.Minute
)

// pathCache 记住每条资产上次成功的路径，几分钟内有效；本机网络变化时全部作废。
type pathCache struct {
	mu  sync.Mutex
	sig string
	m   map[string]cachedPath
}

type cachedPath struct {
	node string // 空表示直连
	at   time.Time
}

func newPathCache() *pathCache { return &pathCache{m: map[string]cachedPath{}} }

// netSignature 概括本机当前的网络：所有非回环网卡地址。
func netSignature() string {
	addrs, _ := net.InterfaceAddrs()
	var out []string
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			out = append(out, n.String())
		}
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func (c *pathCache) get(assetID string) (nodeID string, ok bool) {
	sig := netSignature()
	c.mu.Lock()
	defer c.mu.Unlock()
	if sig != c.sig {
		c.sig, c.m = sig, map[string]cachedPath{}
		return "", false
	}
	p, ok := c.m[assetID]
	if !ok || time.Since(p.at) > pathTTL {
		delete(c.m, assetID)
		return "", false
	}
	return p.node, true
}

func (c *pathCache) put(assetID, nodeID string) {
	sig := netSignature()
	c.mu.Lock()
	defer c.mu.Unlock()
	if sig != c.sig {
		c.sig, c.m = sig, map[string]cachedPath{}
	}
	c.m[assetID] = cachedPath{node: nodeID, at: time.Now()}
}

func (c *pathCache) forget(assetID string) {
	c.mu.Lock()
	delete(c.m, assetID)
	c.mu.Unlock()
}

// diagStep 是连接过程中的一步，失败时连同错误一起返回给界面。
type diagStep struct {
	Path    string `json:"path"` // "direct" 或出口节点 ID
	Name    string `json:"name"` // "直连" 或节点名称
	OK      bool   `json:"ok"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

type connectResult struct {
	// link 是持有这条连接的会话进程：已经登录到目标主机，还没有开终端。
	link      *holderLink
	presented string
	node      string // 空表示直连
	nodeName  string
	transport string // 经出口节点时 Agent 之间的传输方式
	steps     []diagStep
}

// connectAsset 按 docs/架构方案.md 第 5 节的顺序选择路径并完成 SSH 登录。
// wantPath 非空时只走指定的路径（"direct" 或节点 ID）。
// 主机公钥校验总在发送凭据之前；认证失败立即停止，不换路径重试。
// 连接由一个会话进程建立并持有，各条路径在同一个会话进程里依次尝试。
func (s *Server) connectAsset(ctx context.Context, a asset.Asset, known, accept, wantPath string) (*connectResult, error) {
	return s.connectAssetOn(ctx, nil, a, known, accept, wantPath)
}

// connectAssetOn 和 connectAsset 一样，但 on 不为 nil 时不另起会话进程，让这个已经在跑的
// 文件会话的进程去连（它要从这台主机读文件）。失败时不动 on。
func (s *Server) connectAssetOn(ctx context.Context, on *holderLink, a asset.Asset, known, accept, wantPath string) (_ *connectResult, retErr error) {
	link := on
	defer func() {
		if retErr != nil && link != nil && on == nil {
			link.Close()
		}
	}()
	acc, accErr := s.account()
	if acc == nil {
		acc = &node.Account{}
	}
	self := s.node.NodeID()
	nodeName := func(id string) string {
		if n, ok := acc.Node(id); ok {
			return n.Name
		}
		return id
	}

	route := a.Route
	if route == "" {
		route = asset.RouteAuto
	}
	forced := ""
	switch {
	case wantPath == "direct":
		route = asset.RouteDirect
	case wantPath != "":
		route, forced = asset.RouteRelay, wantPath
	case a.ExitNode != "" && a.ExitNode == self:
		// 本机就是这条资产的出口节点。
		route = asset.RouteDirect
	}

	// 可用的出口节点，按尝试顺序。
	var candidates []string
	var candErr error
	if route != asset.RouteDirect {
		switch {
		case accErr != nil:
			candErr = accErr
		case forced != "":
			candidates = []string{forced}
		case a.ExitNode != "" && a.ExitNode != self:
			candidates = []string{a.ExitNode}
		default:
			// 没有指定出口节点：向所有在线的节点探测。
			qctx, cancel := context.WithTimeout(ctx, 8*time.Second)
			candidates, candErr = s.onlineNodes(qctx, acc, self)
			cancel()
			if candErr == nil && len(candidates) == 0 {
				candErr = tunnel.ErrNodeOffline
			}
		}
	}

	res := &connectResult{}
	began := time.Now()
	clog := logx.Machine(s.connLog, a.ID, a.Name)
	clog.Info("开始连接", "addr", a.Addr(), "route", route, "wantPath", wantPath,
		"candidates", strings.Join(candidates, ","), "firstTime", known == "")
	try := func(nodeID string, timeout time.Duration) error {
		started := time.Now()
		var err error
		var ender *tunnel.Ender
		var label tunnel.Label
		step := diagStep{Path: "direct", Name: "直连"}
		req := ipc.Msg{T: "connect", Addr: a.Addr(), TimeoutMs: int(timeout / time.Millisecond), User: a.Username, Password: a.Password,
			PrivateKey: a.PrivateKey, Passphrase: a.Passphrase, KnownHostKey: known, AcceptFingerprint: accept}
		if nodeID != "" {
			step.Path, step.Name = nodeID, "经 "+nodeName(nodeID)
			// 到出口节点的流由主进程拨（Tailscale 节点和隧道都在主进程里），会话进程凭票来取。
			// 出口节点支持时，目标连接由它那边的会话进程持有，隧道断了可以续传。
			var conn net.Conn
			keep := time.Duration(max(s.cfg.Get().SessionKeepMinutes, 1)) * time.Minute
			// 这条通道会报给 Relay（种类、地址、资产名称）。持有它的会话进程此刻可能还没起来，
			// "结束这个会话"的做法等连通之后再填。
			ender = &tunnel.Ender{}
			label = tunnel.Label{Kind: "ssh", Target: a.Addr(), Name: a.Name, End: ender.Fire}
			if conn, req.Resumable, err = s.dialer.DialProxy(tunnel.WithLabel(ctx, label), nodeID, a.Addr(), keep); err == nil {
				req.Ticket, req.Node = s.putTicket(conn), nodeID
			}
		}
		if err == nil && link == nil {
			link, err = s.spawnHolder(ctx)
		}
		var presented string
		if err == nil {
			var reply ipc.Msg
			if reply, err = link.request(ctx, req, "result"); err == nil {
				presented = reply.Presented
				if !reply.OK && reply.Err != nil {
					err = reply.Err.Decode()
				} else if !reply.OK {
					err = errHolderLost
				}
			}
		}
		if err != nil {
			e := s.toAPIError(err)
			step.Code, step.Message = e.Code, e.Message
			res.steps = append(res.steps, step)
			clog.Info("这条路径没有连通", "path", step.Path, "code", e.Code, "err", err, "took", time.Since(started))
			return err
		}
		step.OK, step.Message = true, "已连接"
		res.steps = append(res.steps, step)
		clog.Info("连接成功", "path", step.Path, "took", time.Since(started), "total", time.Since(began))
		res.link, res.presented, res.node = link, presented, nodeID
		if ender != nil {
			held := link
			if on == nil {
				// 文件会话的进程替别的主机连过来时（on 不为 nil），不拿这条连接的标签盖掉它自己的。
				s.rememberLabel(held.id, label)
			}
			ender.Set(func() { s.endByRelay(held.id, held) })
		}
		if nodeID != "" {
			res.nodeName, res.transport = nodeName(nodeID), acc.Mode()
		}
		return nil
	}

	// stops 判断这个错误是否应该立即停止，不再换路径。
	var mismatch, last error
	stops := func(err error, nodeID string) bool {
		var hk *sshx.HostKeyError
		switch {
		case errors.As(err, &hk):
			if hk.Mismatch {
				// 多半是“别的网络里有相同的私网地址”，换一条路径再比对。此时没有发送过凭据。
				mismatch = err
				return false
			}
			return true // 首次连接：交给用户确认指纹
		case errors.Is(err, sshx.ErrAuthFailed), errors.Is(err, sshx.ErrNoCredential), errors.Is(err, sshx.ErrBadPrivateKey),
			errors.Is(err, tunnel.ErrTunnelAuth), errors.Is(err, tunnel.ErrProtoMismatch), ctx.Err() != nil:
			return true
		}
		return false
	}
	finish := func(err error, nodeID string) (*connectResult, error) {
		s.paths.forget(a.ID)
		e := *s.toAPIError(err)
		if e.Code == "HOST_KEY_UNKNOWN" {
			clog.Info("首次连接，等待用户确认主机指纹")
		} else {
			clog.Warn("连接失败", "code", e.Code, "err", err, "tried", len(res.steps), "total", time.Since(began))
		}
		extra := map[string]any{}
		for k, v := range e.Extra {
			extra[k] = v
		}
		// 只试了直连时，错误本身已经说清楚了；涉及出口节点时把每一步都带上。
		if len(res.steps) > 1 || (len(res.steps) == 1 && res.steps[0].Path != "direct") {
			extra["steps"] = res.steps
		}
		if e.Code == "HOST_KEY_UNKNOWN" {
			extra["path"], extra["pathName"] = "direct", "直连"
			if nodeID != "" {
				extra["path"], extra["pathName"] = nodeID, "经 "+nodeName(nodeID)
			}
			if wantPath == "" {
				paths := s.pathChoices(ctx, acc, a, self)
				if known == "" && accept == "" && len(paths) > 1 {
					// 别的路径上同一个地址可能是另一台主机（不同网络里相同的私网地址）。
					// 每条路径都看一眼指纹，让用户知道它们是不是同一台。不发送凭据。
					var hk *sshx.HostKeyError
					cur, _ := extra["path"].(string)
					curFP := ""
					if errors.As(err, &hk) {
						curFP = hk.Fingerprint
					}
					deadline := time.Now().Add(10 * time.Second)
					for _, p := range paths {
						path, _ := p["path"].(string)
						switch {
						case path == cur:
							p["fingerprint"] = curFP
						case time.Now().After(deadline) || ctx.Err() != nil:
							// 没来得及看：界面上当作不知道。
						default:
							steps := res.steps
							n := path
							if path == "direct" {
								n = ""
							}
							perr := try(n, 3*time.Second)
							res.steps = steps
							if errors.As(perr, &hk) {
								p["fingerprint"] = hk.Fingerprint
							} else {
								p["unreachable"] = true
							}
						}
					}
				}
				extra["paths"] = paths
			}
		}
		e.Extra = extra
		return nil, &e
	}

	order := []string{"direct", "relay"}
	switch route {
	case asset.RouteDirect:
		order = []string{"direct"}
	case asset.RouteRelay:
		order = []string{"relay"}
	default:
		if cached, ok := s.paths.get(a.ID); ok && cached != "" && len(candidates) > 0 {
			// 上次是经出口节点连通的，这次先走它。
			order = []string{"relay", "direct"}
			for i, c := range candidates {
				if c == cached {
					candidates[0], candidates[i] = candidates[i], candidates[0]
				}
			}
		}
	}
	for _, kind := range order {
		if kind == "direct" {
			timeout := directWait
			if route == asset.RouteAuto && len(candidates) > 0 {
				timeout = directProbe
			}
			err := try("", timeout)
			if err == nil {
				s.paths.put(a.ID, "")
				return res, nil
			}
			if stops(err, "") {
				return finish(err, "")
			}
			last = err
			continue
		}
		if len(candidates) == 0 {
			// 只有在必须走中继，或直连已经失败时，才把“没有出口节点”当作错误报出来。
			if route == asset.RouteRelay {
				return finish(candErr, "")
			}
			continue
		}
		for _, id := range candidates {
			err := try(id, 0)
			if err == nil {
				s.paths.put(a.ID, id)
				return res, nil
			}
			if stops(err, id) {
				return finish(err, id)
			}
			last = err
		}
	}
	if mismatch != nil {
		// 所有路径都试过了，指纹仍然对不上：停止并告警。
		return finish(mismatch, "")
	}
	if last == nil {
		last = candErr
	}
	return finish(last, "")
}

// pathChoices 列出首次连接时可以选的路径，供用户在确认指纹时改选。
func (s *Server) pathChoices(ctx context.Context, acc *node.Account, a asset.Asset, self string) []map[string]any {
	out := []map[string]any{}
	if a.Route != asset.RouteRelay {
		out = append(out, map[string]any{"path": "direct", "name": "直连"})
	}
	if a.Route == asset.RouteDirect {
		return out
	}
	if acc.Mode() == node.TransportTailscale {
		ids, _ := s.onlineNodes(ctx, acc, self)
		for _, id := range ids {
			if e, ok := acc.Node(id); ok {
				out = append(out, map[string]any{"path": id, "name": "经 " + e.Name})
			}
		}
		return out
	}
	if !acc.Relay.Configured() {
		return out
	}
	s.relay.mu.Lock()
	rs := s.relay.status
	s.relay.mu.Unlock()
	if rs == nil {
		return out
	}
	for _, n := range rs.Nodes {
		if e, ok := acc.Node(n.ID); ok && n.ID != self {
			out = append(out, map[string]any{"path": n.ID, "name": "经 " + e.Name})
		}
	}
	return out
}
