package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xuebkgithub/webssh/internal/netprobe"
	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/relaypin"
	"github.com/xuebkgithub/webssh/internal/tsnode"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// 网络诊断。内容随传输方式不同：Tailscale 时是内嵌节点自己的探测结果，Relay 时是到
// Relay 的分段探测；到 Vaultwarden 的探测两种方式都有。
// 约定见 docs/网络诊断与连接状态方案.md 第 3 节。

// relayProbe 是到 Relay 的一次探测。
type relayProbe struct {
	netprobe.Result
	// 下面几项只在 Relay 正常应答时有值。
	Version     string `json:"version,omitempty"`
	Latest      string `json:"latest,omitempty"`
	Proto       int    `json:"proto,omitempty"`
	NodesOnline int    `json:"nodesOnline"`
	// Verdict 是给人看的一句结论，Kind 是它的轻重：ok、warn、error。
	Verdict string `json:"verdict"`
	Kind    string `json:"kind"`
}

// vaultProbe 是到 Vaultwarden 的一次探测。
type vaultProbe struct {
	netprobe.Result
	Verdict string `json:"verdict"`
	Kind    string `json:"kind"`
	// Via 是保险库此刻实际走的线路；Relay 是经 Relay 那条备用线路单独探的结果，
	// 本机不知道 Relay 的地址时没有这一项。
	Via   string           `json:"via,omitempty"`
	Relay *vaultRelayProbe `json:"relay,omitempty"`
}

// vaultRelayProbe 是经 Relay 到 Vaultwarden 的一次探测。
type vaultRelayProbe struct {
	OK      bool    `json:"ok"`
	Mode    string  `json:"mode,omitempty"` // pipe 或 http
	TotalMs float64 `json:"totalMs"`
	Error   string  `json:"error,omitempty"`
	Verdict string  `json:"verdict"`
	Kind    string  `json:"kind"`
}

// probeVaultRelay 只走 Relay 那条线路访问一次 Vaultwarden。
func (s *Server) probeVaultRelay(ctx context.Context) *vaultRelayProbe {
	v := s.v()
	if _, has := s.vaultRelay(); !has || v == nil {
		return nil
	}
	p := &vaultRelayProbe{}
	fail := func(err error) *vaultRelayProbe {
		var re *vault.RelayError
		p.Error = strings.TrimPrefix(err.Error(), "vault: ")
		if errors.As(err, &re) {
			p.Error = re.Message
		}
		p.Verdict, p.Kind = "经 Relay 不通："+p.Error, "error"
		return p
	}
	mode, err := v.Client().RelayKind(ctx)
	if err != nil {
		return fail(err)
	}
	p.Mode = mode
	took, err := v.Client().Alive(ctx, vault.ViaRelay)
	p.TotalMs = float64(took.Microseconds()) / 1000
	if err != nil {
		return fail(err)
	}
	how := map[string]string{"pipe": "盲管道", "http": "反向代理"}[mode]
	p.OK, p.Verdict, p.Kind = true, "经 Relay（"+how+"）连得上，共 "+fmtMs(p.TotalMs), "ok"
	return p
}

// diagState 缓存最近一次探测的结果。GET /diag 只读缓存，不发起网络请求。
type diagState struct {
	mu    sync.Mutex
	vault *vaultProbe
	relay *relayProbe
	// wsOK 记下最近一次经 Relay 探测节点成功的时间：WebSocket 升级能过的证据。
	wsOK time.Time
}

const probeTimeout = 20 * time.Second

// slowest 找出占用时间最多的阶段，超过 1 秒时返回它的说法。
func slowest(r netprobe.Result) string {
	type part struct {
		name string
		ms   float64
		hint string
	}
	parts := []part{
		{"域名解析", r.DNSMs, "检查这台机器的 DNS"},
		{"建立连接", r.ConnectMs, "这台机器到服务器的网络慢"},
		{"TLS 握手", r.TLSMs, "这台机器到服务器的网络慢或丢包"},
		{"等待响应", r.FirstByteMs, "服务器处理得慢"},
	}
	sort.SliceStable(parts, func(i, j int) bool { return parts[i].ms > parts[j].ms })
	if parts[0].ms < 1000 {
		return ""
	}
	return parts[0].name + "用了 " + fmtMs(parts[0].ms) + "：" + parts[0].hint
}

func fmtMs(v float64) string {
	if v >= 1000 {
		return strings.TrimSuffix(strings.TrimSuffix(strconvFloat(v/1000, 1), "0"), ".") + " 秒"
	}
	return strconvFloat(v, 0) + " 毫秒"
}

func stageName(stage string) string {
	return map[string]string{netprobe.StageDNS: "域名解析", netprobe.StageConnect: "建立连接", netprobe.StageTLS: "TLS 握手",
		netprobe.StageResponse: "等待响应", netprobe.StageBody: "读取响应"}[stage]
}

func (s *Server) probeVault(parent context.Context) *vaultProbe {
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	base := strings.TrimRight(s.cfg.Get().ServerURL, "/")
	p := &vaultProbe{}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/alive", nil)
	if err != nil {
		p.Result = netprobe.Result{URL: base, Checked: time.Now(), Error: "地址无效"}
		p.Verdict, p.Kind = "Vaultwarden 的地址无效", "error"
		return p
	}
	req.Header.Set("User-Agent", "webssh-agent")
	p.Result = netprobe.Do(req, nil, 4096)
	p.Body = nil
	switch slow := slowest(p.Result); {
	case !p.OK:
		p.Verdict, p.Kind = "连不上，停在"+stageName(p.Stage)+"："+p.Error, "error"
	case p.Status/100 != 2:
		p.Verdict, p.Kind = "连上了，但服务器返回 HTTP "+http.StatusText(p.Status)+"（"+strconvInt(p.Status)+"）", "warn"
	case slow != "":
		p.Verdict, p.Kind = "连得上，但"+slow, "warn"
	default:
		p.Verdict, p.Kind = "连得上，共 "+fmtMs(p.TotalMs), "ok"
	}
	if v := s.v(); v != nil {
		p.Via = v.Status().Via
	}
	// 直连那一次可能把时限用完了，备用线路另外计时。
	rctx, rcancel := context.WithTimeout(parent, probeTimeout)
	p.Relay = s.probeVaultRelay(rctx)
	rcancel()
	if p.Relay != nil {
		s.log.Info("探测 Vaultwarden（经 Relay）", "ok", p.Relay.OK, "mode", p.Relay.Mode, "totalMs", int(p.Relay.TotalMs), "err", p.Relay.Error)
	}
	s.diag.mu.Lock()
	s.diag.vault = p
	s.diag.mu.Unlock()
	s.log.Info("探测 Vaultwarden", "ok", p.OK, "status", p.Status, "stage", p.Stage, "err", p.Error,
		"dnsMs", int(p.DNSMs), "connectMs", int(p.ConnectMs), "tlsMs", int(p.TLSMs), "firstByteMs", int(p.FirstByteMs), "totalMs", int(p.TotalMs), "addr", p.Addr)
	return p
}

func (s *Server) probeRelay(ctx context.Context) (*relayProbe, error) {
	cfg := s.relayConfig()
	if !cfg.Configured() {
		return nil, tunnel.ErrNotConfigured
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := cfg.NodesRequest(ctx)
	if err != nil {
		return nil, err
	}
	// 和 Agent 连 Relay 的其他地方用同一份 TLS 设置（带证书指纹）。
	p := &relayProbe{Result: netprobe.Do(req, cfg.Transport(), 1<<20)}
	body := p.Body
	p.Body = nil
	// 地址里可能带着路径上的密钥，只留到主机。
	if u, err := url.Parse(p.URL); err == nil {
		p.URL = u.Scheme + "://" + u.Host
	}
	judgeRelay(p, body)
	s.diag.mu.Lock()
	s.diag.relay = p
	s.diag.mu.Unlock()
	s.log.Info("探测 Relay", "ok", p.OK, "status", p.Status, "stage", p.Stage, "err", p.Error, "certIssue", p.CertIssue,
		"dnsMs", int(p.DNSMs), "connectMs", int(p.ConnectMs), "tlsMs", int(p.TLSMs), "firstByteMs", int(p.FirstByteMs), "totalMs", int(p.TotalMs))
	return p, nil
}

// judgeRelay 按探测结果给出诊断页上的结论。body 是 Relay 的应答体。
func judgeRelay(p *relayProbe, body []byte) {
	var rs tunnel.RelayStatus
	refusal, refused := relayRefusal(p.Status, body)
	switch slow := slowest(p.Result); {
	case p.CertIssue == relaypin.Mismatch:
		p.Verdict, p.Kind = "Relay 证书的指纹与设置里固定的不一致，已停止连接，没有发送令牌：证书可能被换过，也可能有人在中间冒充。"+
			"对方证书的指纹是 "+p.CertPin+"，到 Relay 那台机器上用 webssh-relay cert show 核对，一致的话在“节点与中继”里重新保存 Relay 设置并确认它", "error"
	case p.CertIssue == relaypin.Untrusted:
		p.Verdict, p.Kind = "Relay 的证书不受系统信任（多半是自签证书），没有发送令牌。对方证书的指纹是 "+p.CertPin+
			"，到 Relay 那台机器上用 webssh-relay cert show 核对，一致的话在“节点与中继”里重新保存 Relay 设置并确认它", "error"
	case !p.OK:
		p.Verdict, p.Kind = "连不上 Relay，停在"+stageName(p.Stage)+"："+p.Error, "error"
	case p.Status != http.StatusOK && refused:
		p.Verdict, p.Kind = refusal, "error"
	case p.Status == http.StatusUnauthorized:
		p.Verdict, p.Kind = "Relay 连得上，但令牌不对", "error"
	case p.Status != http.StatusOK || json.Unmarshal(body, &rs) != nil || rs.Version == "":
		p.Verdict, p.Kind = "这个地址有应答（HTTP "+strconvInt(p.Status)+"），但不像是 Relay：检查地址，或 Relay 前面的反向代理", "error"
	default:
		p.Version, p.Latest, p.Proto, p.NodesOnline = rs.Version, rs.Latest, rs.Proto, len(rs.Nodes)
		if slow != "" {
			p.Verdict, p.Kind = "Relay 连得上，但"+slow, "warn"
		} else {
			p.Verdict, p.Kind = "Relay 连得上，共 "+fmtMs(p.TotalMs), "ok"
		}
	}
}

// relayRefusal 认出 Relay 自己答的错误（JSON 里有 code 和 message），给出诊断页上的说法。
// 令牌被停用、令牌属于别的邮箱、共享令牌已关这些情况，Relay 的说明里写了该怎么办，
// 原样带给用户；不是 Relay 的应答返回 false。
func relayRefusal(status int, body []byte) (string, bool) {
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if status == http.StatusOK || json.Unmarshal(body, &e) != nil || e.Code == "" || e.Message == "" {
		return "", false
	}
	if e.Code == "UNAUTHORIZED" {
		return "Relay 连得上，但令牌不对", true
	}
	msg := []rune(e.Message)
	if len(msg) > 200 {
		msg = append(msg[:200], '…')
	}
	return "Relay 连得上，但它拒绝了这台机器：" + string(msg), true
}

// diagPeer 是诊断页里的一台对端。
type diagPeer struct {
	ID   string `json:"id,omitempty"` // 出口节点 ID；不在名单里的 tailnet 设备为空
	Name string `json:"name"`
	// Addr 是它在 Tailscale 网络里的地址，用 Relay 时为空。
	Addr     string `json:"addr,omitempty"`
	Online   bool   `json:"online"`
	Path     string `json:"path,omitempty"` // "p2p"、"derp:<区域>"、"peer-relay" 或 "relay"
	Endpoint string `json:"endpoint,omitempty"`
	// Note 说明这台节点为什么用不了（例如没有登记 Tailscale 地址）。
	Note string `json:"note,omitempty"`
}

func (s *Server) diagPeers(ctx context.Context, mode string, running bool) []diagPeer {
	nodes := []diagPeer{}
	acc, accErr := s.account()
	self := s.node.NodeID()
	if mode == node.TransportRelay {
		if accErr != nil {
			return nodes
		}
		online := map[string]bool{}
		s.relay.mu.Lock()
		if s.relay.status != nil {
			for _, n := range s.relay.status.Nodes {
				online[n.ID] = true
			}
		}
		s.relay.mu.Unlock()
		for _, n := range acc.Nodes {
			if n.ID != self {
				nodes = append(nodes, diagPeer{ID: n.ID, Name: n.Name, Online: online[n.ID], Path: "relay"})
			}
		}
	} else {
		var peers map[string]tsnode.Peer
		if running {
			peers, _ = s.tailnet.Peers(ctx)
		}
		if accErr == nil {
			for _, n := range acc.Nodes {
				if n.ID == self {
					continue
				}
				if n.TailnetAddr == "" {
					nodes = append(nodes, diagPeer{ID: n.ID, Name: n.Name, Note: "没有登记 Tailscale 地址，要在那台机器上加入 Tailscale 网络后重新登记"})
					continue
				}
				p := peers[n.TailnetAddr]
				nodes = append(nodes, diagPeer{ID: n.ID, Name: n.Name, Addr: n.TailnetAddr, Online: p.Online, Path: p.Path, Endpoint: p.Endpoint})
			}
		} else {
			// 保险库锁定时退而列出 tailnet 里名字以 webssh 开头的设备。
			for addr, p := range peers {
				if strings.HasPrefix(p.Name, "webssh") && strings.Contains(addr, ".") {
					nodes = append(nodes, diagPeer{Name: p.Name, Addr: addr, Online: p.Online, Path: p.Path, Endpoint: p.Endpoint})
				}
			}
		}
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	return nodes
}

// handleDiag 返回诊断页的全部内容。只读缓存和本机状态，不向 Vaultwarden 和 Relay 发请求。
func (s *Server) handleDiag(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	mode := s.transport()
	c := s.cfg.Get()
	s.diag.mu.Lock()
	vp, rp, wsOK := s.diag.vault, s.diag.relay, s.diag.wsOK
	s.diag.mu.Unlock()

	vaultOut := map[string]any{"url": c.ServerURL, "unlocked": false, "online": false, "probe": vp}
	if v := s.v(); v != nil {
		st := v.Status()
		vaultOut["unlocked"], vaultOut["online"] = st.Unlocked, st.Online
		if st.OfflineReason != "" {
			vaultOut["offlineReason"] = st.OfflineReason
		}
		if !st.LastSync.IsZero() {
			vaultOut["lastSync"], vaultOut["lastSyncMs"] = st.LastSync, st.LastSyncTook.Milliseconds()
		}
	}
	out := map[string]any{"transport": mode, "vault": vaultOut}

	running := false
	if mode == node.TransportTailscale {
		st := s.tailnet.Status(ctx)
		running = st.State == tsnode.StateRunning
		tn := map[string]any{"status": st, "diag": nil}
		if running {
			if d, err := s.tailnet.Diag(ctx); err == nil && !d.Checked.IsZero() {
				tn["diag"] = d
			}
		}
		out["tailnet"] = tn
	} else {
		cfg := s.relayConfig()
		rl := map[string]any{"configured": cfg.Configured(), "headers": len(cfg.Headers), "probe": rp}
		if u, err := url.Parse(cfg.URL); err == nil && u.Host != "" {
			rl["url"] = u.Scheme + "://" + u.Host
		}
		// WebSocket 能不能过：本机作为出口节点的控制连接在线，或者最近经 Relay 探测节点成功过，
		// 都说明升级没有被拦。两样都没有时不知道，不猜。
		ws := "unknown"
		if l := s.node.Local(); l != nil {
			es := s.node.Status()
			rl["exit"] = map[string]any{"name": l.Name, "connected": es.Connected, "tunnels": es.Tunnels, "error": es.Error}
			if es.Connected {
				ws = "ok"
			} else if rp != nil && rp.Kind != "error" && es.Error != "" {
				ws = "failed"
			}
		}
		if time.Since(wsOK) < 10*time.Minute {
			ws = "ok"
		}
		rl["websocket"] = ws
		out["relay"] = rl
	}
	out["nodes"] = s.diagPeers(ctx, mode, running)
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) handleDiagVault(w http.ResponseWriter, r *http.Request) error {
	if !s.cfg.Get().Configured() {
		return badRequest("还没有配置 Vaultwarden")
	}
	writeJSON(w, http.StatusOK, s.probeVault(r.Context()))
	return nil
}

func (s *Server) handleDiagRelay(w http.ResponseWriter, r *http.Request) error {
	p, err := s.probeRelay(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, p)
	return nil
}

// handleDiagPing 探测一台对端。给出节点 ID 时经隧道发一次保活请求（两种传输方式都行）；
// 用 Tailscale 时另外做一次 Tailscale 自己的探测，它会触发打洞。只有地址没有 ID 的
// tailnet 设备只做后者。
func (s *Server) handleDiagPing(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		ID   string `json:"id"`
		Addr string `json:"addr"`
	}
	if err := readJSON(r, &in); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	mode := s.transport()
	out := map[string]any{"path": "relay"}
	addr := in.Addr
	if in.ID != "" {
		acc, err := s.account()
		if err != nil {
			return err
		}
		n, ok := acc.Node(in.ID)
		if !ok {
			return badRequest("没有这个出口节点")
		}
		addr = n.TailnetAddr
	} else if mode != node.TransportTailscale || addr == "" {
		return badRequest("要给出节点 ID")
	}

	var tsErr error
	if mode == node.TransportTailscale {
		delete(out, "path")
		peers, err := s.tailnet.Peers(ctx)
		if err != nil {
			return err
		}
		if _, ok := peers[addr]; !ok || addr == "" {
			return badRequest("Tailscale 网络里没有这个地址的设备")
		}
		res, err := s.tailnet.Ping(ctx, addr)
		if err != nil {
			tsErr = err
			s.log.Info("探测节点失败", "addr", addr, "err", err)
		} else {
			out["path"], out["endpoint"], out["latencyMs"] = res.Path, res.Endpoint, res.LatencyMs
			s.log.Info("探测节点", "addr", addr, "path", res.Path, "endpoint", res.Endpoint, "latencyMs", int(res.LatencyMs))
		}
		if in.ID == "" || tsErr != nil {
			if tsErr != nil {
				return &apiError{Status: http.StatusBadGateway, Code: "NODE_OFFLINE", Message: "探测没有得到回应：" + strings.TrimPrefix(tsErr.Error(), "tsnode: ")}
			}
			writeJSON(w, http.StatusOK, out)
			return nil
		}
	}

	res, err := s.dialer.Ping(ctx, in.ID)
	if err != nil {
		s.log.Info("经隧道探测节点失败", "node", in.ID, "transport", mode, "err", err)
		if mode == node.TransportTailscale {
			// Tailscale 通而隧道不通：问题在那台 Agent，不在网络。
			out["tunnelError"] = s.toAPIError(err).Message
			writeJSON(w, http.StatusOK, out)
			return nil
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return &apiError{Status: http.StatusGatewayTimeout, Code: "NODE_OFFLINE", Message: "探测超时"}
		}
		return err
	}
	out["tunnelMs"] = float64(res.RTT.Microseconds()) / 1000
	out["reused"] = res.Reused
	if !res.Reused {
		out["setupMs"] = float64(res.Setup.Microseconds()) / 1000
	}
	if mode == node.TransportRelay {
		out["latencyMs"] = out["tunnelMs"]
		s.diag.mu.Lock()
		s.diag.wsOK = time.Now()
		s.diag.mu.Unlock()
	}
	s.log.Info("经隧道探测节点", "node", in.ID, "transport", mode, "rttMs", int(res.RTT.Milliseconds()), "reused", res.Reused, "setupMs", int(res.Setup.Milliseconds()))
	writeJSON(w, http.StatusOK, out)
	return nil
}

func strconvInt(v int) string { return strconv.Itoa(v) }

func strconvFloat(v float64, prec int) string { return strconv.FormatFloat(v, 'f', prec, 64) }
