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
	Relay       tunnel.RelayConfig `json:"relay"`
	// Deny 是这个节点不替别人访问的网段（CIDR），手工编辑，可空。
	Deny []string `json:"deny,omitempty"`
}

// Manager 负责本机出口节点的登记、启动和停止。
type Manager struct {
	path    string
	version string
	log     *slog.Logger
	// Busy 返回 true 时出口节点拒绝新的隧道。
	Busy func() bool

	mu      sync.Mutex
	started bool
	local   *Local
	exit    *tunnel.Exit
	cancel  context.CancelFunc
	err     string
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
	return &l
}

// NodeID 返回本机的节点 ID，未登记时为空。
func (m *Manager) NodeID() string {
	if l := m.Local(); l != nil {
		return l.NodeID
	}
	return ""
}

// Status 返回本机出口节点与 Relay 的连接状态。
func (m *Manager) Status() tunnel.ExitStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.exit == nil {
		return tunnel.ExitStatus{Error: m.err}
	}
	return m.exit.Status()
}

// Tunnels 返回本机正在替别人服务的隧道数量。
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
	m.err = ""
	l := m.local
	if l == nil || !m.started {
		return
	}
	fail := func(msg string) {
		m.err = msg
		m.log.Error("出口节点无法启动: " + msg)
	}
	if !l.Relay.Configured() {
		fail("还没有配置 Relay")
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
	m.exit = &tunnel.Exit{NodeID: l.NodeID, Relay: l.Relay, HostKey: host, TunnelPub: pub, Deny: deny,
		Version: m.version, Log: m.log, Busy: m.Busy}
	m.cancel = cancel
	go m.exit.Run(ctx)
}

func (m *Manager) save() error {
	b, err := json.MarshalIndent(m.local, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(m.path, b)
}

// Enroll 把本机登记为出口节点：生成身份密钥存本机，把节点公钥写入保险库的配置条目。
// 已登记时沿用原来的节点 ID 和身份密钥，只更新名称、Relay 和账号隧道公钥。
func (m *Manager) Enroll(ctx context.Context, v *vault.Vault, name string) (Entry, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 64 {
		return Entry{}, errors.New("节点名称不能为空，也不能超过 64 个字符")
	}
	acc, err := LoadAccount(v)
	if err != nil {
		return Entry{}, err
	}
	if !acc.Relay.Configured() {
		return Entry{}, tunnel.ErrNotConfigured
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
	l.Name, l.Relay, l.TunnelPub = name, acc.Relay, acc.TunnelPub()
	entry := Entry{ID: l.NodeID, Name: name, EnrolledAt: now(),
		HostKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))}
	replaced := false
	for i := range acc.Nodes {
		if acc.Nodes[i].ID == entry.ID {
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
	m.cancel, m.exit, m.local, m.err = nil, nil, nil, ""
	os.Remove(m.path)
}

// Reconcile 在保险库解锁或同步后调用：Relay 设置变了就更新本机副本并重连。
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
	if acc.Relay.Configured() && !sameRelay(acc.Relay, m.local.Relay) {
		m.local.Relay = acc.Relay
		if err := m.save(); err != nil {
			m.log.Error("更新本机的 Relay 设置失败", "err", err)
			return false
		}
		m.start()
		m.log.Info("Relay 设置已变化，出口节点已按新设置重连")
	}
	return false
}

func sameRelay(a, b tunnel.RelayConfig) bool {
	if a.URL != b.URL || a.Token != b.Token || len(a.Headers) != len(b.Headers) {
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
