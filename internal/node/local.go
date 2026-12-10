package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// Local 是本机作为出口节点时保存在数据目录里的内容。有了它，机器重启后不需要主密码
// 就能上线。里面没有账号隧道私钥，也没有任何主机的凭据。
type Local struct {
	NodeID      string             `json:"nodeId"`
	Name        string             `json:"name"`
	IdentityKey string             `json:"identityKey"` // 节点身份私钥，只在本机
	TunnelPub   string             `json:"tunnelPub"`   // 账号隧道公钥
	Transport   string             `json:"transport,omitempty"`
	Relay       tunnel.RelayConfig `json:"relay"`
	// Deny 是这个节点不替别人访问的网段（CIDR），手工编辑，可空。
	Deny []string `json:"deny,omitempty"`
}

// Mode 返回本机出口节点使用的传输方式。
func (l *Local) Mode() string { return normalizeTransport(l.Transport) }

// Tailnet 是出口节点用到的 Tailscale 能力，由 internal/tsnode 提供。
type Tailnet interface {
	// Listen 在 tailnet 上监听隧道端口；本机没入网时返回错误。
	Listen(ctx context.Context) (net.Listener, error)
	// Addr 返回本机在 tailnet 里的地址；本机没入网时返回错误。
	Addr(ctx context.Context) (string, error)
}

// Manager 负责本机出口节点的登记、启动和停止。
type Manager struct {
	path    string
	version string
	log     *slog.Logger
	// Busy 返回 true 时出口节点拒绝新的隧道。
	Busy func() bool
	// Tailnet 在使用 Tailscale 传输时必须设置。
	Tailnet Tailnet
	// Proxy 把目标连接交给出口端的会话进程持有，见 tunnel.Exit.Proxy。可为 nil。
	Proxy func(ctx context.Context, req tunnel.ProxyRequest) (attach func(net.Conn), err error)
	// Shell 报告本机是否允许其他 Agent 打开它的终端，见 tunnel.Exit.Shell。可为 nil。
	Shell func() bool
	// Peer 提供其他 Agent 列出、接入、结束本机的终端会话。启动出口之前设置，可为 nil。
	Peer *tunnel.PeerSessions
	// PeerForwards 提供其他 Agent 列出、启动、停止本机的端口转发。启动出口之前设置，可为 nil。
	PeerForwards *tunnel.PeerForwards
	// AgentPort 返回本机 Agent 界面的端口，见 tunnel.Exit.AgentPort。可为 nil。
	AgentPort func() int
	// User 返回本机配置的登录邮箱，随请求报给 Relay，见 tunnel.RelayConfig.User。可为 nil。
	User func() string
	// MaxProto 不为 0 时，本机作为出口应答的隧道协议版本不超过它，见 tunnel.Exit.MaxProto。
	// 启动出口之前设置。测试用它模拟旧版本的节点。
	MaxProto int

	mu      sync.Mutex
	started bool
	local   *Local
	exit    *tunnel.Exit
	cancel  context.CancelFunc
	err     string
	waiting string // Tailscale 传输下暂时无法监听的原因
}

// Open 读取本机的节点文件。上线要另外调用 Start。
func Open(path string, log *slog.Logger) *Manager {
	m := &Manager{path: path, log: log}
	b, err := os.ReadFile(path)
	if err != nil {
		return m
	}
	var l Local
	if err := json.Unmarshal(b, &l); err != nil || l.NodeID == "" {
		m.err = "本机的节点文件无法读取，请重新登记"
		log.Error("节点文件无法解析", "path", path, "err", err)
		return m
	}
	m.local = &l
	return m
}

// Start 让已登记的本机上线充当出口节点。未登记时什么也不做。
func (m *Manager) Start(version string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.version, m.started = version, true
	if m.local != nil && m.err == "" {
		m.start()
	}
}

// Local 返回本机的登记信息（副本），未登记时为 nil。
func (m *Manager) Local() *Local {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.local == nil {
		return nil
	}
	l := *m.local
	l.Relay = m.relayWithUser(l.Relay)
	return &l
}

// relayWithUser 给本机保存的 Relay 设置填上邮箱：邮箱不写进节点文件。
func (m *Manager) relayWithUser(c tunnel.RelayConfig) tunnel.RelayConfig {
	if m.User != nil {
		c.User = m.User()
	}
	return c
}

// NodeID 返回本机的节点 ID，未登记时为空。
func (m *Manager) NodeID() string {
	if l := m.Local(); l != nil {
		return l.NodeID
	}
	return ""
}

// Status 返回本机出口节点的在线状态。
func (m *Manager) Status() tunnel.ExitStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.exit == nil {
		return tunnel.ExitStatus{Error: m.err}
	}
	st := m.exit.Status()
	if !st.Connected && m.waiting != "" {
		st.Error = m.waiting
	}
	return st
}

// Tunnels 返回本机正在替别人服务的隧道数量。
// Forwards 返回本机主进程直接转发的目标连接数量，见 tunnel.Exit.Forwards。
func (m *Manager) Forwards() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.exit == nil {
		return 0
	}
	return m.exit.Forwards()
}

func (m *Manager) Tunnels() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.exit == nil {
		return 0
	}
	return m.exit.Tunnels()
}

// start 按 m.local 启动出口节点。调用方持有锁或处于初始化阶段。
func (m *Manager) start() {
	if m.cancel != nil {
		m.cancel()
		m.cancel, m.exit = nil, nil
	}
	m.err, m.waiting = "", ""
	l := m.local
	if l == nil || !m.started {
		return
	}
	fail := func(msg string) {
		m.err = msg
		m.log.Error("出口节点无法启动: " + msg)
	}
	if l.Mode() == TransportRelay && !l.Relay.Configured() {
		fail("还没有配置 Relay")
		return
	}
	if l.Mode() == TransportTailscale && m.Tailnet == nil {
		fail("这个程序没有启用 Tailscale")
		return
	}
	host, err := ssh.ParsePrivateKey([]byte(strings.TrimSpace(l.IdentityKey) + "\n"))
	if err != nil {
		fail("节点身份密钥无法解析，请重新登记")
		return
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(l.TunnelPub))
	if err != nil {
		fail("账号隧道公钥无法解析，请重新登记")
		return
	}
	var deny []*net.IPNet
	for _, c := range l.Deny {
		_, n, err := net.ParseCIDR(strings.TrimSpace(c))
		if err != nil {
			// 写错的禁止网段不能被悄悄忽略。
			fail(fmt.Sprintf("禁止访问的网段 %q 写法不对", c))
			return
		}
		deny = append(deny, n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.exit = &tunnel.Exit{NodeID: l.NodeID, Relay: m.relayWithUser(l.Relay), HostKey: host, TunnelPub: pub, Deny: deny,
		Version: m.version, Log: m.log.With("component", "tunnel"), Busy: m.Busy, Proxy: m.Proxy, Shell: m.Shell, Peer: m.Peer, PeerForwards: m.PeerForwards, Retire: m.retire, AgentPort: m.AgentPort}
	m.exit.MaxProto.Store(int32(m.MaxProto))
	m.cancel = cancel
	if l.Mode() == TransportRelay {
		go m.exit.Run(ctx)
	} else {
		go m.listenTailnet(ctx, m.exit)
	}
}

// listenTailnet 在 tailnet 上提供隧道服务。本机还没入网或监听中断时每隔几秒重试。
func (m *Manager) listenTailnet(ctx context.Context, exit *tunnel.Exit) {
	for ctx.Err() == nil {
		ln, err := m.Tailnet.Listen(ctx)
		if err == nil {
			m.setWaiting(exit, "")
			err = exit.Listen(ctx, ln)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			m.setWaiting(exit, strings.TrimPrefix(err.Error(), "tsnode: "))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

func (m *Manager) setWaiting(exit *tunnel.Exit, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.exit == exit {
		m.waiting = reason
	}
}

func (m *Manager) save() error {
	b, err := json.MarshalIndent(m.local, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(m.path, b)
}

// Enroll 把本机登记为出口节点：生成身份密钥存本机，把节点公钥写入保险库的配置条目。
// 已登记时沿用原来的节点 ID 和身份密钥，只更新名称、传输设置和账号隧道公钥。
// 使用 Tailscale 传输时本机必须已经入网，它的 tailnet 地址一并写入条目。
func (m *Manager) Enroll(ctx context.Context, v *vault.Vault, name string) (Entry, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 64 {
		return Entry{}, errors.New("节点名称不能为空，也不能超过 64 个字符")
	}
	acc, err := LoadAccount(v)
	if err != nil {
		return Entry{}, err
	}
	tailnetAddr := ""
	if acc.Mode() == TransportRelay {
		if !acc.Relay.Configured() {
			return Entry{}, tunnel.ErrNotConfigured
		}
	} else {
		if m.Tailnet == nil {
			return Entry{}, errors.New("这个程序没有启用 Tailscale")
		}
		if tailnetAddr, err = m.Tailnet.Addr(ctx); err != nil {
			return Entry{}, err
		}
	}
	if _, err := acc.EnsureTunnelKey(); err != nil {
		return Entry{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	l := Local{}
	if m.local != nil {
		l = *m.local
	}
	if l.NodeID == "" || l.IdentityKey == "" {
		priv, _, err := newKey("webssh node")
		if err != nil {
			return Entry{}, err
		}
		l.NodeID, l.IdentityKey = newNodeID(), priv
	}
	signer, err := ssh.ParsePrivateKey([]byte(l.IdentityKey))
	if err != nil {
		return Entry{}, err
	}
	l.Name, l.Relay, l.TunnelPub, l.Transport = name, acc.Relay, acc.TunnelPub(), acc.Mode()
	entry := Entry{ID: l.NodeID, Name: name, EnrolledAt: now(), TailnetAddr: tailnetAddr,
		HostKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))}
	replaced := false
	for i := range acc.Nodes {
		if acc.Nodes[i].ID == entry.ID {
			if entry.TailnetAddr == "" {
				// 用 Relay 传输时重新登记，不丢掉以前记下的 tailnet 地址。
				entry.TailnetAddr = acc.Nodes[i].TailnetAddr
			}
			acc.Nodes[i], replaced = entry, true
		}
	}
	if !replaced {
		acc.Nodes = append(acc.Nodes, entry)
	}
	// 先写保险库再写本机：保险库写失败时本机不留下半个登记。
	if err := acc.Save(ctx, v); err != nil {
		return Entry{}, err
	}
	m.local = &l
	if err := m.save(); err != nil {
		return Entry{}, err
	}
	m.start()
	m.log.Info("本机已登记为出口节点", "node", l.NodeID, "name", name)
	return entry, nil
}

// Unenroll 停止本机的出口节点并删除本机的节点文件。
func (m *Manager) Unenroll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel != nil {
		m.cancel()
	}
	m.cancel, m.exit, m.local, m.err, m.waiting = nil, nil, nil, "", ""
	os.Remove(m.path)
}

// retire 在别的 Agent 把本机从节点名单里移除并通知过来时调用：停止充当出口，
// 删掉本机的节点文件。要再当出口就重新登记。
func (m *Manager) retire() {
	m.log.Warn("本机已被从出口节点名单里移除，停止充当出口")
	m.Unenroll()
}

// Reconcile 在保险库解锁或同步后调用：传输方式或 Relay 设置变了就更新本机副本并重启出口。
// 返回本机是否需要重新登记（已被从名单移除，或账号隧道密钥已轮换）。
func (m *Manager) Reconcile(acc *Account) (needsReenroll bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.local == nil {
		return false
	}
	if _, ok := acc.Node(m.local.NodeID); !ok || acc.TunnelPub() != m.local.TunnelPub {
		return true
	}
	changed := false
	if acc.Mode() != m.local.Mode() {
		m.local.Transport, changed = acc.Mode(), true
	}
	if acc.Relay.Configured() && !sameRelay(acc.Relay, m.local.Relay) {
		m.local.Relay = acc.Relay
		// Relay 设置只在用 Relay 传输时才需要重启出口。
		changed = changed || m.local.Mode() == TransportRelay
	}
	if changed {
		if err := m.save(); err != nil {
			m.log.Error("更新本机的传输设置失败", "err", err)
			return false
		}
		m.start()
		m.log.Info("传输设置已变化，出口节点已按新设置重启", "transport", m.local.Mode())
	}
	return false
}

// SyncTailnetAddr 在保险库解锁或同步后调用：本机是登记过的出口节点、用 Tailscale 传输、
// 且本机的 tailnet 地址和条目里登记的不同（例如重新入网后）时，把新地址写回保险库。
// 返回是否写入了。本机没入网时什么也不做。
func (m *Manager) SyncTailnetAddr(ctx context.Context, v *vault.Vault, acc *Account) (bool, error) {
	l := m.Local()
	if l == nil || acc.Mode() != TransportTailscale || m.Tailnet == nil {
		return false, nil
	}
	addr, err := m.Tailnet.Addr(ctx)
	if err != nil {
		return false, nil
	}
	for i := range acc.Nodes {
		if acc.Nodes[i].ID != l.NodeID {
			continue
		}
		if acc.Nodes[i].TailnetAddr == addr {
			return false, nil
		}
		acc.Nodes[i].TailnetAddr = addr
		if err := acc.Save(ctx, v); err != nil {
			return false, err
		}
		m.log.Info("本机的 Tailscale 地址已写入保险库", "node", l.NodeID, "addr", addr)
		return true, nil
	}
	return false, nil
}

// sameRelay 报告两份 Relay 设置是否相同。证书指纹也算：指纹变了要按新的指纹重新连接。
func sameRelay(a, b tunnel.RelayConfig) bool {
	if a.URL != b.URL || a.Token != b.Token || a.Pin != b.Pin || len(a.Headers) != len(b.Headers) {
		return false
	}
	for k, v := range a.Headers {
		if b.Headers[k] != v {
			return false
		}
	}
	return true
}

// Close 停止出口节点（程序退出时）。
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel != nil {
		m.cancel()
	}
	m.cancel, m.exit = nil, nil
}
