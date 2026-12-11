package webapi

import (
	"context"
	"maps"
	"net/http"
	neturl "net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/relaypin"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/update"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// relayState 是最近一次向 Relay 查询的结果。
type relayState struct {
	mu      sync.Mutex
	status  *tunnel.RelayStatus
	err     string
	checked time.Time
	stale   bool // 本机的出口节点登记已失效，需要重新登记
}

// account 读取保险库里的配置条目。保险库锁定时返回 ErrLocked。
func (s *Server) account() (*node.Account, error) {
	v := s.v()
	if v == nil || !v.Status().Unlocked {
		return nil, vault.ErrLocked
	}
	return node.LoadAccount(v)
}

// relayConfig 返回 Relay 设置：优先用保险库里的，锁定时退回本机出口节点保存的那份。
func (s *Server) relayConfig() tunnel.RelayConfig {
	if acc, err := s.account(); err == nil {
		return acc.Relay
	}
	if l := s.node.Local(); l != nil {
		return l.Relay
	}
	return tunnel.RelayConfig{}
}

func (s *Server) tunnelSigner() (ssh.Signer, error) {
	acc, err := s.account()
	if err != nil {
		return nil, err
	}
	return acc.Signer()
}

func (s *Server) nodeHostKey(id string) (ssh.PublicKey, bool) {
	acc, err := s.account()
	if err != nil {
		return nil, false
	}
	n, ok := acc.Node(id)
	if !ok {
		return nil, false
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(n.HostKey))
	return key, err == nil
}

// reconcileNode 在解锁或同步后，让本机的出口节点跟上保险库里的传输设置，
// 并把本机变化了的 tailnet 地址写回保险库。
func (s *Server) reconcileNode(v *vault.Vault) {
	acc, err := node.LoadAccount(v)
	if err != nil {
		return
	}
	s.refreshVaultRelay(acc)
	st := &s.relay
	stale := s.node.Reconcile(acc)
	if !stale {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		if _, err := s.node.SyncTailnetAddr(ctx, v, acc); err != nil {
			s.log.Warn("把本机的 Tailscale 地址写入保险库失败，下次同步时再试", "err", err)
		}
		cancel()
	}
	st.mu.Lock()
	st.stale = stale
	st.mu.Unlock()
	s.reconcileClients(acc)
}

// refreshRelay 向 Relay 查询版本和在线节点。不用 Relay 传输时不发请求。
func (s *Server) refreshRelay(ctx context.Context) (*tunnel.RelayStatus, error) {
	cfg := s.relayConfig()
	st := &s.relay
	if !cfg.Configured() || s.transport() != node.TransportRelay {
		st.mu.Lock()
		st.status, st.err, st.checked = nil, "", time.Now()
		st.mu.Unlock()
		return nil, tunnel.ErrNotConfigured
	}
	rs, err := tunnel.QueryRelay(ctx, cfg)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.checked = time.Now()
	if err != nil {
		st.status, st.err = nil, strings.TrimPrefix(err.Error(), "tunnel: ")
		return nil, err
	}
	st.status, st.err = rs, ""
	return rs, nil
}

// relayLoop 每分钟刷新一次 Relay 状态，供状态栏显示。
func (s *Server) relayLoop() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		s.refreshRelay(ctx)
		cancel()
		select {
		case <-s.stop:
			return
		case <-t.C:
		}
	}
}

// relaySummary 是状态接口里的 Relay 部分，不发起网络请求。
func (s *Server) relaySummary() map[string]any {
	st := &s.relay
	st.mu.Lock()
	defer st.mu.Unlock()
	out := map[string]any{"configured": s.relayConfig().Configured(), "connected": st.status != nil,
		"transport": s.transport(), "tailnet": s.tailnet.Status(context.Background())}
	if st.status != nil {
		out["version"], out["latest"] = st.status.Version, st.status.Latest
		out["updateAvailable"] = st.status.Latest != "" && update.Newer(st.status.Latest, st.status.Version)
		out["nodesOnline"] = len(st.status.Nodes)
	}
	if st.err != "" {
		out["error"] = st.err
	}
	if l := s.node.Local(); l != nil {
		es := s.node.Status()
		out["exit"] = map[string]any{"nodeId": l.NodeID, "name": l.Name, "connected": es.Connected,
			"tunnels": es.Tunnels, "error": es.Error, "needsReenroll": st.stale}
	}
	return out
}

func (s *Server) handleGetRelay(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.unlockedVault(); err != nil {
		return err
	}
	acc, err := s.account()
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, relayView(acc))
	return nil
}

// relayView 是 GET /relay 的内容。令牌和附加请求头的值不回给浏览器，只说明是否已设置；
// 证书指纹不是秘密，原样给出，界面上显示它。
func relayView(acc *node.Account) map[string]any {
	names := make([]string, 0, len(acc.Relay.Headers))
	for k := range acc.Relay.Headers {
		names = append(names, k)
	}
	sort.Strings(names)
	pin := acc.Relay.Pin
	if !strings.HasPrefix(acc.Relay.URL, "wss://") {
		pin = "" // 明文地址没有证书，残留的指纹不显示
	}
	return map[string]any{"url": acc.Relay.URL, "tokenSet": acc.Relay.Token != "", "headerNames": names, "pin": pin}
}

// relayInput 是 PUT /relay 的请求体。token、headers、pin 为 null（或不写）表示不改；
// 但地址变了时 pin 为 null 不沿用旧的指纹：指纹是对一个具体地址的信任。
type relayInput struct {
	URL     string             `json:"url"`
	Token   *string            `json:"token"`
	Headers *map[string]string `json:"headers"`
	Pin     *string            `json:"pin"`
}

// nextRelay 按请求算出新的 Relay 设置，检查写法。不联网，不改 cur。
func nextRelay(cur tunnel.RelayConfig, in relayInput) (tunnel.RelayConfig, error) {
	next := cur
	next.Headers = maps.Clone(cur.Headers)
	url := strings.TrimRight(strings.TrimSpace(in.URL), "/")
	// 允许填 https://，统一存成 wss://。
	url = strings.Replace(strings.Replace(url, "https://", "wss://", 1), "http://", "ws://", 1)
	var scheme string
	if url != "" {
		u, err := neturl.Parse(url)
		if err != nil || u.Host == "" || (u.Scheme != "wss" && u.Scheme != "ws") {
			return cur, badRequest("Relay 地址应形如 wss://relay.example.com")
		}
		scheme = u.Scheme
	}
	next.URL = url
	if in.Token != nil {
		next.Token = strings.TrimSpace(*in.Token)
	}
	if in.Headers != nil {
		next.Headers = map[string]string{}
		for k, val := range *in.Headers {
			if k = strings.TrimSpace(k); k != "" {
				next.Headers[k] = val
			}
		}
	}
	switch {
	case in.Pin != nil:
		next.Pin = strings.TrimSpace(*in.Pin)
		if next.Pin != "" && !relaypin.Valid(next.Pin) {
			return cur, badRequest("证书指纹应形如 SHA256: 加 43 个字符，和 webssh-relay cert show 显示的一样")
		}
	case url != cur.URL, scheme != "wss":
		// 换了地址；或者地址是 ws://（例如旧版 Agent 改过地址），残留的指纹没有意义。
		next.Pin = ""
	}
	if next.Pin != "" && scheme != "wss" {
		return cur, badRequest("明文的 ws:// 地址没有证书，不能带证书指纹")
	}
	if url == "" {
		next.Pin = ""
	}
	if next.URL != "" && next.Token == "" {
		return cur, badRequest("请填写 Relay 令牌")
	}
	return next, nil
}

// checkRelay 用这组设置实际查询一次 Relay，连不上就不保存。证书不受信任或指纹不对时返回
// *tunnel.CertError，应答里带回 Relay 证书的指纹，由界面让管理员核对后再提交。
func checkRelay(ctx context.Context, cfg tunnel.RelayConfig) error {
	if !cfg.Configured() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_, err := tunnel.QueryRelay(ctx, cfg)
	return err
}

// handlePutRelay 保存 Relay 设置到保险库，见 relayInput、nextRelay、checkRelay。
func (s *Server) handlePutRelay(w http.ResponseWriter, r *http.Request) error {
	v, err := s.unlockedVault()
	if err != nil {
		return err
	}
	var in relayInput
	if err := readJSON(r, &in); err != nil {
		return err
	}
	acc, err := node.LoadAccount(v)
	if err != nil {
		return err
	}
	next, err := nextRelay(acc.Relay, in)
	if err != nil {
		return err
	}
	// 先确认这组设置真的能连上，再写入保险库。
	if err := checkRelay(r.Context(), next); err != nil {
		return err
	}
	acc.Relay = next
	if acc.Relay.Configured() {
		if _, err := acc.EnsureTunnelKey(); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := acc.Save(ctx, v); err != nil {
		return err
	}
	s.dialer.Close() // 旧设置建立的隧道不再复用
	s.reconcileNode(v)
	s.refreshRelay(ctx)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "relay": s.relaySummary()})
	return nil
}

func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.unlockedVault(); err != nil {
		return err
	}
	acc, err := s.account()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	self := s.node.NodeID()
	nodes := make([]map[string]any, 0, len(acc.Nodes))
	if acc.Mode() == node.TransportRelay {
		rs, _ := s.refreshRelay(ctx)
		online := map[string]tunnel.NodeStatus{}
		if rs != nil {
			for _, n := range rs.Nodes {
				online[n.ID] = n
			}
		}
		for _, n := range acc.Nodes {
			o, ok := online[n.ID]
			nodes = append(nodes, map[string]any{"id": n.ID, "name": n.Name, "enrolledAt": n.EnrolledAt,
				"fingerprint": fingerprintOf(n.HostKey), "online": ok, "version": o.Version, "self": n.ID == self})
		}
	} else {
		peers, _ := s.tailnet.Peers(ctx)
		selfOnline := s.node.Status().Connected
		for _, n := range acc.Nodes {
			p := peers[n.TailnetAddr]
			online := p.Online
			if n.ID == self {
				online = selfOnline
			}
			nodes = append(nodes, map[string]any{"id": n.ID, "name": n.Name, "enrolledAt": n.EnrolledAt,
				"fingerprint": fingerprintOf(n.HostKey), "online": online, "self": n.ID == self,
				"tailnetAddr": n.TailnetAddr, "via": p.Path})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"nodes": nodes, "relay": s.relaySummary()})
	return nil
}

func fingerprintOf(authorizedKey string) string {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(authorizedKey))
	if err != nil {
		return ""
	}
	return ssh.FingerprintSHA256(key)
}

func (s *Server) handleEnrollNode(w http.ResponseWriter, r *http.Request) error {
	v, err := s.unlockedVault()
	if err != nil {
		return err
	}
	var in struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &in); err != nil {
		return err
	}
	if strings.TrimSpace(in.Name) == "" || len(in.Name) > 64 {
		return badRequest("请填写节点名称（不超过 64 个字符）")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	entry, err := s.node.Enroll(ctx, v, in.Name)
	if err != nil {
		return err
	}
	s.reconcileNode(v)
	writeJSON(w, http.StatusCreated, map[string]any{"node": map[string]any{"id": entry.ID, "name": entry.Name}})
	return nil
}

// handleDeleteNode 从配置条目移除节点。移除的是本机时，本机同时停止充当出口。
func (s *Server) handleDeleteNode(w http.ResponseWriter, r *http.Request) error {
	v, err := s.unlockedVault()
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	acc, err := node.LoadAccount(v)
	if err != nil {
		return err
	}
	if _, ok := acc.Node(id); !ok {
		return &apiError{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "节点不存在"}
	}
	kept := acc.Nodes[:0]
	for _, n := range acc.Nodes {
		if n.ID != id {
			kept = append(kept, n)
		}
	}
	acc.Nodes = kept
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if id != s.node.NodeID() {
		// 先告诉那台机器一声，让它马上停止充当出口（否则它要等自己下次解锁才知道）。
		// 要在改名单之前做：改完之后就不再往这个节点拨了。通知不到不影响移除。
		rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
		if err := s.dialer.Retire(rctx, id); err != nil {
			s.connLog.Info("没能通知被移除的节点，它会在自己下次解锁时停止充当出口", "node", id, "err", err)
		}
		rcancel()
	}
	if err := acc.Save(ctx, v); err != nil {
		return err
	}
	if id == s.node.NodeID() {
		s.node.Unenroll()
	}
	s.reconcileNode(v)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	return nil
}
