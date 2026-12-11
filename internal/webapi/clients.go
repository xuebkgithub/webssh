package webapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/clients"
	"github.com/xuebkgithub/webssh/internal/clienttoken"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// 远程客户端（webssh-client）的签发、吊销和接入入口。设计见 openspec 的 add-remote-client（D1 到 D7）：
// Agent 开一个 tunnel.Gate，客户端凭加入时绑定的公钥连进来；令牌由已解锁的 Agent 签发。

const (
	// 客户端加入前给它的 Relay 子令牌只需撑到它第一次连上来，之后由 Relay 自己轮换。
	issueSubtokenTTL = 24 * time.Hour
	// 客户端离线太久、子令牌过期后，直连同步时换发的子令牌有效期。
	renewSubtokenTTL = 30 * 24 * time.Hour
	// 签发时有效天数的上限（十年）。
	maxClientDays = 3650
	// 加入时 Agent 为客户端预分配的出口节点登记的限时。
	clientVaultTimeout = 30 * time.Second
)

var defaultClientScopes = []string{"node", "config"}

// acctAccess 是账号配置条目（保险库里的 webssh:config）的读写入口。默认实现走真正的保险库；
// 单元测试换成内存的，免得依赖 Vaultwarden。
type acctAccess struct {
	unlocked func() bool
	load     func() (*node.Account, error)
	save     func(ctx context.Context, acc *node.Account) error
}

func (s *Server) vaultAcct() acctAccess {
	return acctAccess{
		unlocked: func() bool {
			v := s.v()
			return v != nil && v.Status().Unlocked
		},
		load: s.account,
		save: func(ctx context.Context, acc *node.Account) error {
			v := s.v()
			if v == nil || !v.Status().Unlocked {
				return vault.ErrLocked
			}
			return acc.Save(ctx, v)
		},
	}
}

// clientHub 是客户端入口的运行状态。store 为 nil 表示 clients.json 打不开，相关功能不可用。
type clientHub struct {
	s     *Server
	store *clients.Store
	acct  acctAccess

	gateOnce sync.Once
	gate     *tunnel.Gate

	acctMu  sync.Mutex // 一次只有一个"读账号、改、写回"
	cleanMu sync.Mutex // 定时清理一次只跑一个
	subMu   sync.Mutex // 换发子令牌一次只做一个

	mu        sync.Mutex
	stopped   bool
	runCancel context.CancelFunc
	runKey    string
	ln        net.Listener
	lnCfg     string // 对应的设置值
	lnCancel  context.CancelFunc
}

func (s *Server) newClientHub() *clientHub {
	h := &clientHub{s: s, acct: s.vaultAcct()}
	st, err := clients.Open(s.cfg.Path("clients.json"))
	if err != nil {
		s.log.Error("远程客户端的记录文件无法读取，客户端功能不可用", "err", err)
		return h
	}
	h.store = st
	return h
}

var errClientsUnavailable = &apiError{Status: http.StatusServiceUnavailable, Code: "CLIENTS_UNAVAILABLE",
	Message: "远程客户端功能不可用：数据目录里的 clients.json 无法读取，请查看日志"}

// clientStore 返回客户端记录；不可用时返回错误。
func (s *Server) clientStore() (*clientHub, error) {
	if s.hub == nil || s.hub.store == nil {
		return nil, errClientsUnavailable
	}
	return s.hub, nil
}

// ---- Gate ----

// ensureGate 构造 Gate（只做一次）。要在 Version 设好之后调用。
func (h *clientHub) ensureGate() *tunnel.Gate {
	h.gateOnce.Do(func() {
		s := h.s
		peer := s.clientPeerHooks()
		h.gate = &tunnel.Gate{
			NodeID:  h.store.Snapshot().GateNode,
			HostKey: h.store.GateSigner(),
			Version: s.Version,
			Log:     logx.Component(s.rootLog, "gate"),
			Relay:   s.gateRelay,
			Auth: func(key ssh.PublicKey) (tunnel.ClientGrant, bool) {
				c, ok := h.store.ByKey(key)
				return tunnel.ClientGrant{ID: c.ID, Scopes: c.Scopes}, ok
			},
			CheckJoin: h.store.CheckJoin,
			Join:      s.clientJoin,
			Config:    s.clientConfig,
			Peer:      peer,
			Proxy:     s.exitProxy,
			Seen:      h.store.Touch,
			OnFiles:   func(id string) { s.clientAudit("客户端打开了文件会话", id) },
		}
	})
	return h.gate
}

// gateRelay 是 Gate 经 Relay 上线用的设置，取自 clients.json 里账号设置的副本，锁定时也有。
func (s *Server) gateRelay() tunnel.RelayConfig {
	if s.hub == nil || s.hub.store == nil {
		return tunnel.RelayConfig{}
	}
	return relayFromCache(s.hub.store.Snapshot().Relay, s.cfg.Get().Email)
}

func relayFromCache(r *clients.RelayCache, user string) tunnel.RelayConfig {
	if r == nil {
		return tunnel.RelayConfig{}
	}
	return tunnel.RelayConfig{URL: r.URL, Token: r.Token, Pin: r.Pin, Headers: maps.Clone(r.Headers), User: user}
}

// syncGate 让 Gate 的 Relay 连接跟上现状：有客户端记录、有 Relay 设置时才上线；设置变了就重连。
func (s *Server) syncGate() {
	h := s.hub
	if h == nil || h.store == nil {
		return
	}
	g := h.ensureGate()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped {
		return
	}
	st := h.store.Snapshot()
	want := len(st.Clients) > 0 && st.Relay != nil && st.Relay.URL != "" && st.Relay.Token != ""
	key := ""
	if want {
		sum := sha256.New()
		sum.Write([]byte(st.Relay.URL + "\x00" + st.Relay.Token + "\x00" + st.Relay.Pin))
		names := make([]string, 0, len(st.Relay.Headers))
		for k := range st.Relay.Headers {
			names = append(names, k)
		}
		slices.Sort(names)
		for _, k := range names {
			sum.Write([]byte("\x00" + k + "\x00" + st.Relay.Headers[k]))
		}
		key = hex.EncodeToString(sum.Sum(nil))
	}
	if h.runCancel != nil && (!want || h.runKey != key) {
		h.runCancel()
		h.runCancel = nil
	}
	if want && h.runCancel == nil {
		ctx, cancel := context.WithCancel(context.Background())
		h.runCancel, h.runKey = cancel, key
		go g.Run(ctx)
	}
}

// validListenAddr 检查直连入口的地址：主机:端口，端口 1 到 65535，主机可以省略。
func validListenAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return errors.New("直连入口的地址应写成 主机:端口，例如 0.0.0.0:7422")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return errors.New("直连入口的端口应在 1 到 65535 之间")
	}
	if strings.ContainsAny(host, " \t/\\") {
		return errors.New("直连入口的主机地址不合法")
	}
	return nil
}

// syncClientListen 让直连入口的监听跟上设置：空就不监听，改了就重建。
func (s *Server) syncClientListen() error {
	h := s.hub
	if h == nil || h.store == nil {
		return nil
	}
	addr := s.cfg.Get().ClientListen
	g := h.ensureGate()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped {
		return nil
	}
	if h.ln != nil && h.lnCfg == addr {
		return nil
	}
	h.closeListenLocked()
	if addr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("直连入口无法监听 %s: %w", addr, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.ln, h.lnCfg, h.lnCancel = ln, addr, cancel
	go func() {
		_ = g.Listen(ctx, ln)
		// 监听因出错退出：清掉状态，下一次 syncClientListen 会重建。
		h.mu.Lock()
		if h.ln == ln {
			h.ln, h.lnCfg, h.lnCancel = nil, "", nil
			cancel()
		}
		h.mu.Unlock()
	}()
	return nil
}

func (h *clientHub) closeListenLocked() {
	if h.ln != nil {
		h.lnCancel()
		_ = h.ln.Close()
	}
	h.ln, h.lnCfg, h.lnCancel = nil, "", nil
}

// listenAddr 返回直连入口实际监听的地址，没有监听时为空。
func (h *clientHub) listenAddr() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ln == nil {
		return ""
	}
	return h.ln.Addr().String()
}

func (s *Server) startClients() {
	if s.hub == nil || s.hub.store == nil {
		return
	}
	s.syncGate()
	if err := s.syncClientListen(); err != nil {
		s.authLog.Warn("远程客户端的直连入口没有打开", "err", err)
	}
	go s.clientLoop()
}

func (s *Server) stopClients() {
	h := s.hub
	if h == nil {
		return
	}
	h.mu.Lock()
	h.stopped = true
	if h.runCancel != nil {
		h.runCancel()
		h.runCancel = nil
	}
	h.closeListenLocked()
	h.mu.Unlock()
}

// clientLoop 每分钟清理一次：重试没删成的 Relay 子令牌，吊销到期的客户端。
func (s *Server) clientLoop() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			if err := s.syncClientListen(); err != nil {
				s.log.Warn("远程客户端的直连入口没有打开，下一分钟再试", "err", err)
			}
			s.clientCleanup()
		}
	}
}

// ---- 审计日志 ----

func (s *Server) clientName(id string) string {
	if s.hub == nil || s.hub.store == nil {
		return ""
	}
	for _, c := range s.hub.store.List() {
		if c.ID == id {
			return c.Name
		}
	}
	return ""
}

// clientAudit 把客户端的一次动作记进认证日志：客户端 ID 和名称都写上。
func (s *Server) clientAudit(msg, id string, kv ...any) {
	s.authLog.Info(msg, append([]any{"client", id, "name", s.clientName(id)}, kv...)...)
}

// clientPeerHooks 是给 Gate 用的会话钩子：沿用本机的实现，加上认证日志。
// Gate 会把请求里的 from 换成客户端 ID，所以这里的 from 就是客户端 ID。
func (s *Server) clientPeerHooks() *tunnel.PeerSessions {
	p := *s.peerHooks()
	list, end, attach := p.List, p.End, p.Attach
	p.List = func(from string) ([]byte, error) {
		s.clientAudit("客户端列出了本机的会话", from)
		return list(from)
	}
	p.End = func(id, from string, ifUnused bool) error {
		s.clientAudit("客户端结束了本机的会话", from, "session", peerIDLabel(id))
		return end(id, from, ifUnused)
	}
	p.Attach = func(req tunnel.AttachRequest) (func(net.Conn), error) {
		serve, err := attach(req)
		if err == nil {
			s.clientAudit("客户端接入了本机的会话", req.From, "session", peerIDLabel(req.ID))
		}
		return serve, err
	}
	return &p
}

// ---- 与保险库账号的同步 ----

// syncClientAccount 把账号里的 Relay 设置、账号隧道公钥和传输方式抄进 clients.json。没有变化时不写盘。
func (h *clientHub) syncAccount(acc *node.Account) {
	var rc *clients.RelayCache
	if acc.Relay.Configured() {
		rc = &clients.RelayCache{URL: acc.Relay.URL, Token: acc.Relay.Token, Pin: acc.Relay.Pin, Headers: maps.Clone(acc.Relay.Headers)}
	}
	pub, mode := acc.TunnelPub(), acc.Mode()
	cur := h.store.Snapshot()
	same := cur.TunnelPub == pub && cur.Transport == mode && (cur.Relay == nil) == (rc == nil)
	if same && rc != nil {
		same = cur.Relay.URL == rc.URL && cur.Relay.Token == rc.Token && cur.Relay.Pin == rc.Pin && maps.Equal(cur.Relay.Headers, rc.Headers)
	}
	if same {
		return
	}
	if err := h.store.SetAccount(rc, pub, mode); err != nil {
		h.s.log.Warn("没能把账号的 Relay 设置抄进 clients.json", "err", err)
	}
}

// reconcileClients 在解锁或同步之后调用（reconcileNode 的末尾）：更新账号设置的副本，
// 补写加入时因为锁定而没登记的出口节点，移除已吊销客户端残留的节点，让 Gate 的 Relay 连接跟上。
// 写保险库用的账号在持有 acctMu 时重新读取，不用调用方传来的那份（可能已被别处的登记改过）。
func (s *Server) reconcileClients(acc *node.Account) {
	h := s.hub
	if h == nil || h.store == nil {
		return
	}
	h.acctMu.Lock()
	if fresh, err := h.acct.load(); err == nil {
		acc = fresh
	}
	h.syncAccount(acc)
	s.reconcileClientNodesLocked(acc)
	h.acctMu.Unlock()
	s.syncGate()
	if len(h.store.Lapsed()) > 0 {
		go s.clientCleanup()
	}
}

// reconcileClientNodesLocked 持有 acctMu 时调用，acc 是刚读出的账号：补写待登记的节点，
// 移除待移除的节点，一次保存。
func (s *Server) reconcileClientNodesLocked(acc *node.Account) {
	h := s.hub
	if !h.acct.unlocked() {
		return
	}
	var enroll []clients.Client
	for _, c := range h.store.List() {
		if c.NodePending && c.State == clients.StateActive && c.PubKey != "" {
			enroll = append(enroll, c)
		}
	}
	remove := h.store.Snapshot().PendingNodeRemoval
	if len(enroll) == 0 && len(remove) == 0 {
		return
	}
	changed := false
	for _, c := range enroll {
		if _, ok := acc.Node(c.NodeID); !ok {
			acc.Nodes = append(acc.Nodes, node.Entry{ID: c.NodeID, Name: c.Name, HostKey: c.PubKey, EnrolledAt: time.Now().UTC().Format(time.RFC3339)})
			changed = true
		}
	}
	if len(remove) > 0 {
		kept := make([]node.Entry, 0, len(acc.Nodes))
		for _, n := range acc.Nodes {
			if slices.Contains(remove, n.ID) {
				changed = true
				continue
			}
			kept = append(kept, n)
		}
		acc.Nodes = kept
	}
	if changed {
		ctx, cancel := context.WithTimeout(s.holdCtx, clientVaultTimeout)
		err := h.acct.save(ctx, acc)
		cancel()
		if err != nil {
			s.log.Warn("补写或移除客户端的出口节点登记失败，下次同步时再试", "err", err)
			return
		}
	}
	for _, c := range enroll {
		if err := h.store.MarkNode(c.ID, false, true); err != nil {
			s.log.Warn("记录客户端的出口节点登记状态失败", "client", c.ID, "err", err)
		}
	}
	for _, id := range remove {
		h.store.DonePendingNodeRemoval(id)
	}
}

// ---- 加入 ----

func hasScope(scopes []string, s string) bool { return slices.Contains(scopes, s) }

func (s *Server) findClient(id string) (clients.Client, bool) {
	for _, c := range s.hub.store.List() {
		if c.ID == id {
			return c, true
		}
	}
	return clients.Client{}, false
}

// clientJoin 是 Gate.Join：口令认证通过后，登记客户端公钥，消耗加入密钥，应答当前配置。
func (s *Server) clientJoin(id, secret string, key ssh.PublicKey, host, version string) ([]byte, error) {
	h := s.hub
	if !h.store.CheckJoin(id, secret) {
		return nil, errors.New("加入密钥无效或已用过")
	}
	c, err := h.store.Bind(id, key, host, version)
	if err != nil {
		return nil, err
	}
	if hasScope(c.Scopes, "node") {
		enrolled := false
		if h.acct.unlocked() {
			if err := s.enrollClientNode(c); err != nil {
				s.log.Warn("加入时登记客户端的出口节点失败，解锁后补写", "client", c.ID, "err", err)
			} else {
				enrolled = true
			}
		}
		if err := h.store.MarkNode(c.ID, !enrolled, enrolled); err != nil {
			// 记录可能刚被吊销：已经写进保险库的节点要撤回，免得留下没人管的受信节点。
			if enrolled {
				if rerr := s.removeClientNode(c, false); rerr != nil {
					_ = h.store.AddPendingNodeRemoval(c.NodeID)
				}
			}
			return nil, err
		}
		c, _ = s.findClient(c.ID)
	}
	s.authLog.Info("客户端已加入", "client", c.ID, "name", c.Name, "host", c.Host, "version", c.Version, "scopes", strings.Join(c.Scopes, ","))
	return json.Marshal(s.clientReply(c, nil, true))
}

// enrollClientNode 把客户端写进保险库的出口节点名单。
func (s *Server) enrollClientNode(c clients.Client) error {
	h := s.hub
	h.acctMu.Lock()
	defer h.acctMu.Unlock()
	acc, err := h.acct.load()
	if err != nil {
		return err
	}
	if _, ok := acc.Node(c.NodeID); ok {
		return nil
	}
	acc.Nodes = append(acc.Nodes, node.Entry{ID: c.NodeID, Name: c.Name, HostKey: c.PubKey, EnrolledAt: time.Now().UTC().Format(time.RFC3339)})
	ctx, cancel := context.WithTimeout(s.holdCtx, clientVaultTimeout)
	defer cancel()
	return h.acct.save(ctx, acc)
}

// removeClientNode 通知客户端停止充当出口，再把它从保险库的名单里移除。
func (s *Server) removeClientNode(c clients.Client, retire bool) error {
	h := s.hub
	h.acctMu.Lock()
	defer h.acctMu.Unlock()
	acc, err := h.acct.load()
	if err != nil {
		return err
	}
	if _, ok := acc.Node(c.NodeID); !ok {
		return nil
	}
	// 先通知再改名单：改完之后就不再往这个节点拨了。通知不到不影响移除。
	if retire {
		rctx, rcancel := context.WithTimeout(s.holdCtx, 5*time.Second)
		if err := s.dialer.Retire(rctx, c.NodeID); err != nil {
			s.connLog.Info("没能通知被吊销的客户端，它不再能被本账号的 Agent 拨到", "node", c.NodeID, "err", err)
		}
		rcancel()
	}
	kept := make([]node.Entry, 0, len(acc.Nodes))
	for _, n := range acc.Nodes {
		if n.ID != c.NodeID {
			kept = append(kept, n)
		}
	}
	acc.Nodes = kept
	ctx, cancel := context.WithTimeout(s.holdCtx, clientVaultTimeout)
	defer cancel()
	return h.acct.save(ctx, acc)
}

// ---- config@webssh ----

// clientReply 是 config@webssh 和 join@webssh 的应答内容（设计 D7 的白名单）。
// grant 不为 nil 时带上新签的 Relay 子令牌，它不参与 revision 的计算。
func (s *Server) clientReply(c clients.Client, grant *tunnel.SubtokenGrant, withClient bool) map[string]any {
	st := s.hub.store.Snapshot()
	rl := map[string]any{"url": "", "pin": "", "headers": map[string]string{}, "gate": st.GateNode}
	if st.Relay != nil {
		rl["url"], rl["pin"] = st.Relay.URL, st.Relay.Pin
		if len(st.Relay.Headers) > 0 {
			rl["headers"] = st.Relay.Headers
		}
	}
	cfg := s.cfg.Get()
	mirrors := cfg.UpdateMirrors
	if mirrors == nil {
		mirrors = []string{}
	}
	out := map[string]any{
		"relay":  rl,
		"update": map[string]any{"url": cfg.UpdateURL, "mirrors": mirrors, "proxy": cfg.UpdateProxy},
	}
	// 节点编号（Relay 子令牌绑定的那个，不是秘密）每个客户端都给：没有 node 范围的客户端也要凭它
	// 保持到 Relay 的控制连接，令牌轮换靠这条连接下发。隧道公钥和登记状态只给有 node 范围的。
	nd := map[string]any{"id": c.NodeID}
	if hasScope(c.Scopes, "node") {
		nd["tunnelPub"], nd["enrolled"] = st.TunnelPub, c.NodeEnrolled
	}
	out["node"] = nd
	raw, _ := json.Marshal(out)
	sum := sha256.Sum256(raw)
	out["revision"] = hex.EncodeToString(sum[:])
	if grant != nil {
		rl["token"], rl["tokenId"], rl["expires"] = grant.Token, grant.ID, grant.Expires.UTC().Format(time.RFC3339)
	}
	if withClient {
		out["client"] = map[string]any{"id": c.ID, "scopes": c.Scopes}
	}
	return out
}

func errorReply(code string) []byte {
	b, _ := json.Marshal(map[string]string{"error": code})
	return b
}

// clientConfig 是 Gate.Config。调用前已核对 config 范围。
func (s *Server) clientConfig(g tunnel.ClientGrant, req []byte) []byte {
	var q struct {
		NeedRelayToken bool `json:"needRelayToken"`
	}
	_ = json.Unmarshal(req, &q)
	c, ok := s.findClient(g.ID)
	if !ok {
		return errorReply("NOT_FOUND")
	}
	var grant *tunnel.SubtokenGrant
	if q.NeedRelayToken {
		gr, err := s.reissueSubtoken(c)
		if err != nil {
			s.authLog.Warn("给客户端换发 Relay 子令牌失败", "client", c.ID, "name", c.Name, "err", err)
			return errorReply("RELAY_UNAVAILABLE")
		}
		if gr != nil {
			grant = gr
			s.clientAudit("客户端换领了新的 Relay 子令牌", c.ID)
		}
	}
	b, _ := json.Marshal(s.clientReply(c, grant, false))
	return b
}

// reissueSubtoken 删掉记录里的旧子令牌，签一枚 30 天的新子令牌。没有 Relay 或 Relay 太旧时返回 nil。
func (s *Server) reissueSubtoken(c clients.Client) (*tunnel.SubtokenGrant, error) {
	h := s.hub
	rc := s.gateRelay()
	if !rc.Configured() {
		return nil, nil
	}
	h.subMu.Lock()
	defer h.subMu.Unlock()
	cur, ok := s.findClient(c.ID)
	if !ok {
		return nil, errors.New("客户端已被吊销")
	}
	c = cur
	if c.RelaySubID != "" {
		s.dropSubtoken(c.RelaySubID)
		if err := h.store.SetRelaySub(c.ID, ""); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(s.holdCtx, 20*time.Second)
	defer cancel()
	g, err := tunnel.CreateSubtoken(ctx, rc, c.NodeID, []string{h.store.Snapshot().GateNode}, renewSubtokenTTL, c.Name)
	if errors.Is(err, tunnel.ErrSubtokenUnsupported) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := h.store.SetRelaySub(c.ID, g.ID); err != nil {
		s.dropSubtoken(g.ID)
		return nil, err
	}
	return &g, nil
}

// dropSubtoken 让 Relay 删掉一枚子令牌；做不到时记入待吊销列表，定时任务继续试。
func (s *Server) dropSubtoken(subID string) {
	if subID == "" {
		return
	}
	h := s.hub
	rc := s.gateRelay()
	if !rc.Configured() {
		h.store.AddPendingRevoke(subID)
		return
	}
	ctx, cancel := context.WithTimeout(s.holdCtx, 20*time.Second)
	defer cancel()
	if err := tunnel.DeleteSubtoken(ctx, rc, subID); err != nil {
		s.log.Warn("Relay 上的客户端子令牌没能删除，稍后重试", "err", err)
		h.store.AddPendingRevoke(subID)
	}
}

// ---- 吊销与清理 ----

// revokeClient 吊销一个客户端：先断开 Gate 上的连接（clients.json 写不进去时也要断开），再删记录、
// 删 Relay 子令牌、移除出口节点。unlocked 为假且客户端已登记为出口节点时，保险库动不了：
// 只断开连接、删子令牌，记录留到解锁后再删。保险库里的节点移除失败时记入待移除列表，之后重试。
func (s *Server) revokeClient(c clients.Client, unlocked bool, why string) error {
	h := s.hub
	g := h.ensureGate()
	h.subMu.Lock() // 与换发子令牌互斥，免得新签的子令牌被漏掉
	defer h.subMu.Unlock()
	g.Kick(c.ID)
	if c.NodeEnrolled && !unlocked {
		if cur, ok := s.findClient(c.ID); ok && cur.RelaySubID != "" {
			s.dropSubtoken(cur.RelaySubID)
			_ = h.store.SetRelaySub(c.ID, "")
		}
		return nil
	}
	rec, err := h.store.Remove(c.ID)
	if err != nil {
		return err
	}
	g.Kick(c.ID)
	s.dropSubtoken(rec.RelaySubID)
	s.authLog.Warn("客户端已被吊销", "client", rec.ID, "name", rec.Name, "why", why)
	var nodeErr error
	if hasScope(rec.Scopes, "node") && unlocked {
		if nodeErr = s.removeClientNode(rec, true); nodeErr != nil {
			if perr := h.store.AddPendingNodeRemoval(rec.NodeID); perr != nil {
				return errors.Join(nodeErr, perr)
			}
			s.log.Warn("客户端已吊销，但保险库里的出口节点没能移除，已记下，之后重试", "client", rec.ID, "err", nodeErr)
			nodeErr = nil
		}
	} else if hasScope(rec.Scopes, "node") && rec.State == clients.StateActive {
		_ = h.store.AddPendingNodeRemoval(rec.NodeID)
	}
	s.syncGate()
	return nodeErr
}

// clientCleanup 是每分钟的定时任务：重试没删成的子令牌；把到期的客户端（含过了加入期限仍没加入的）按吊销处理。
func (s *Server) clientCleanup() {
	h := s.hub
	if h == nil || h.store == nil {
		return
	}
	if !h.cleanMu.TryLock() { // 上一次还没做完（例如 Relay 连不上）：不堆积
		return
	}
	defer h.cleanMu.Unlock()
	s.retryNodeRemovals()
	if rc := s.gateRelay(); rc.Configured() {
		for _, id := range h.store.Snapshot().PendingRelayRevoke {
			ctx, cancel := context.WithTimeout(s.holdCtx, 20*time.Second)
			err := tunnel.DeleteSubtoken(ctx, rc, id)
			cancel()
			if err == nil {
				h.store.DonePendingRevoke(id)
			}
		}
	}
	lapsed := h.store.Lapsed()
	if len(lapsed) == 0 {
		return
	}
	unlocked := h.acct.unlocked()
	for _, c := range lapsed {
		if err := s.revokeClient(c, unlocked, "已过期"); err != nil {
			s.log.Warn("清理过期的客户端失败，稍后重试", "client", c.ID, "err", err)
		}
	}
}

// retryNodeRemovals 在保险库已解锁时重试待移除的出口节点。
func (s *Server) retryNodeRemovals() {
	h := s.hub
	if len(h.store.Snapshot().PendingNodeRemoval) == 0 || !h.acct.unlocked() {
		return
	}
	h.acctMu.Lock()
	defer h.acctMu.Unlock()
	acc, err := h.acct.load()
	if err != nil {
		return
	}
	s.reconcileClientNodesLocked(acc)
}

// ---- HTTP ----

func clientView(c clients.Client) map[string]any {
	var exp any
	if c.Expires != nil {
		exp = c.Expires.UTC().Format(time.RFC3339)
	}
	return map[string]any{"id": c.ID, "name": c.Name, "scopes": c.Scopes, "state": c.State, "expires": exp}
}

func (s *Server) handleIssueClient(w http.ResponseWriter, r *http.Request) error {
	h, err := s.clientStore()
	if err != nil {
		return err
	}
	// 令牌能开本机的终端、读写本机的文件，局域网里拿到主密码的人不能自己签发。
	if !s.fromThisMachine(r) {
		return &apiError{Status: http.StatusForbidden, Code: "LOCAL_ONLY", Message: "签发客户端令牌只能在这台机器自己的浏览器或命令行里进行"}
	}
	if !h.acct.unlocked() {
		return vault.ErrLocked
	}
	var in struct {
		Name   string   `json:"name"`
		Scopes []string `json:"scopes"`
		Days   int      `json:"days"`
	}
	if err := readJSON(r, &in); err != nil {
		return err
	}
	if in.Days > maxClientDays {
		return badRequest("有效天数不能超过 3650")
	}
	scopes := in.Scopes
	if len(scopes) == 0 {
		scopes = defaultClientScopes
	}
	acc, err := h.acct.load()
	if err != nil {
		return err
	}
	if hasScope(scopes, "node") && (acc.Mode() != node.TransportRelay || !acc.Relay.Configured()) {
		return badRequest("签发带 node 范围的令牌要求账号的传输方式是 Relay 且已配置 Relay（本账号的 Agent 只会经 Relay 拨客户端）；只要配置同步、会话或文件时，用 -scopes 去掉 node")
	}
	h.acctMu.Lock()
	h.syncAccount(acc)
	h.acctMu.Unlock()
	c, secret, err := h.store.Issue(in.Name, scopes, in.Days)
	if err != nil {
		return badRequest(err.Error())
	}
	snap := h.store.Snapshot()
	rc := relayFromCache(snap.Relay, s.cfg.Get().Email)
	relayState := "none"
	var grant tunnel.SubtokenGrant
	if rc.Configured() {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		g, err := tunnel.CreateSubtoken(ctx, rc, c.NodeID, []string{snap.GateNode}, issueSubtokenTTL, c.Name)
		cancel()
		switch {
		case err == nil:
			grant, relayState = g, "ok"
			if err := h.store.SetRelaySub(c.ID, g.ID); err != nil {
				s.dropSubtoken(g.ID)
				_, _ = h.store.Remove(c.ID)
				return err
			}
		case errors.Is(err, tunnel.ErrSubtokenUnsupported):
			relayState = "unsupported"
		default:
			_, _ = h.store.Remove(c.ID)
			if errors.Is(err, tunnel.ErrSubtokenForbidden) || errors.Is(err, tunnel.ErrSubtokenExpired) {
				return &apiError{Status: http.StatusBadGateway, Code: "RELAY_UNAVAILABLE", Message: "Relay 拒绝签发子令牌，请检查 Relay 设置里的令牌是否是账号自己的令牌"}
			}
			return err
		}
	}
	tok := clienttoken.Token{Client: c.ID, Secret: secret, HostFP: ssh.FingerprintSHA256(h.store.GateSigner().PublicKey())}
	if relayState == "ok" {
		tok.Gate, tok.RelayURL, tok.RelayPin, tok.RelayHeaders = snap.GateNode, rc.URL, rc.Pin, maps.Clone(rc.Headers)
		tok.RelayToken, tok.RelayTokenID = grant.Token, grant.ID
	}
	s.syncGate()
	s.authLog.Info("已签发客户端令牌", "client", c.ID, "name", c.Name, "scopes", strings.Join(c.Scopes, ","), "relay", relayState)
	writeJSON(w, http.StatusCreated, map[string]any{"client": clientView(c), "token": clienttoken.Encode(tok), "relay": relayState})
	return nil
}

func (s *Server) handleListClients(w http.ResponseWriter, _ *http.Request) error {
	h, err := s.clientStore()
	if err != nil {
		return err
	}
	list := h.store.List()
	out := make([]map[string]any, 0, len(list))
	for _, c := range list {
		v := clientView(c)
		v["created"] = c.Created.UTC().Format(time.RFC3339)
		var seen any
		if c.LastSeen != nil {
			seen = c.LastSeen.UTC().Format(time.RFC3339)
		}
		v["lastSeen"], v["host"] = seen, c.Host
		var nd any
		if hasScope(c.Scopes, "node") {
			nd = map[string]any{"id": c.NodeID, "pending": c.NodePending, "enrolled": c.NodeEnrolled}
		}
		v["node"] = nd
		v["relay"] = "none"
		if c.RelaySubID != "" {
			v["relay"] = "ok"
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"clients": out})
	return nil
}

func (s *Server) handleDeleteClient(w http.ResponseWriter, r *http.Request) error {
	h, err := s.clientStore()
	if err != nil {
		return err
	}
	if !h.acct.unlocked() {
		return vault.ErrLocked
	}
	c, ok := s.findClient(r.PathValue("id"))
	if !ok {
		return &apiError{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "客户端不存在"}
	}
	if err := s.revokeClient(c, true, "管理员吊销"); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	return nil
}
