// Package node 管理中继相关的两份数据：保险库里的配置条目 webssh:config（Relay 地址、
// 账号隧道私钥、出口节点名单），以及本机作为出口节点时保存的本地文件。
// 约定见 docs/接口与协议.md 第 2 节和 docs/架构方案.md 第 4 节。
package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// ConfigItemName 是配置条目（安全笔记）的名称。
const ConfigItemName = "webssh:config"

// ErrBadConfig 表示配置条目的内容无法解析。为避免覆盖用户数据，此时拒绝写入。
var ErrBadConfig = errors.New("node: 保险库里的 webssh:config 内容无法解析")

// Agent 之间的传输方式。
const (
	TransportTailscale = "tailscale" // 内嵌的 Tailscale，默认
	TransportRelay     = "relay"     // 自建 Relay
)

// Entry 是一个登记过的出口节点。
type Entry struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	HostKey    string `json:"hostKey"`
	EnrolledAt string `json:"enrolledAt"`
	// TailnetAddr 是节点在 Tailscale 网络里的地址，用 Tailscale 传输时发起端拨它。
	TailnetAddr string `json:"tailnetAddr,omitempty"`
}

// Account 是配置条目的内容。
type Account struct {
	Version int `json:"version"`
	// Transport 为空时按 TransportTailscale 处理，读取用 Mode。
	Transport string             `json:"transport,omitempty"`
	Relay     tunnel.RelayConfig `json:"relay"`
	TunnelKey string             `json:"tunnelKey"`
	Nodes     []Entry            `json:"nodes"`
	// RelayAdmin 是到 Relay 管理端口的连接设置，没有设置过时为 nil。
	RelayAdmin *RelayAdmin `json:"relayAdmin,omitempty"`
	// RelayAdminDirect 不为 nil 表示管理连接"经 Relay 地址"，见 RelayAdminDirect。
	RelayAdminDirect *RelayAdminDirect `json:"relayAdminDirect,omitempty"`

	itemID string
	extra  map[string]json.RawMessage // 不认识的字段，写回时原样保留
}

// RelayAdmin 是到 Relay 管理端口的连接设置：经哪个节点去拨、拨哪个地址、带哪个管理令牌。
// 和 Relay 的令牌一样是账号的秘密，放在保险库里，账号下的每台 Agent 都用得上。
// 令牌为空表示"退出登录"了：节点和地址留着，下次只用再填令牌。
type RelayAdmin struct {
	Node  string `json:"node"`
	Addr  string `json:"addr"`
	Token string `json:"token,omitempty"`
}

// RelayAdminDirect 是"经 Relay 地址"的管理连接设置：直接请求 Relay 地址上的 /admin/v1/*。
// URL、Pin 是保存时 Relay 设置里的地址和证书指纹，令牌只发给它们；之后 Relay 设置变了，
// 令牌就不再能用，要重新填写。令牌为空表示退出登录了。
//
// 它写在顶层而不是 relayAdmin 里：v0.9.11 起的 Agent 认识 relayAdmin，写回时会丢掉里面
// 不认识的子字段；顶层不认识的字段则原样保留。
type RelayAdminDirect struct {
	URL   string `json:"url"`
	Pin   string `json:"pin"`
	Token string `json:"token,omitempty"`
}

// accountKeys 是这个版本认识的字段。别的字段留在 extra 里，写回时原样保留。
//
// Relay 证书的指纹（Relay.Pin）写在顶层的 relayPin，不写进 relay 对象：v0.9.x 的 Agent 认识
// relay 这个固定结构，写回时会丢掉里面不认识的字段；顶层不认识的字段则原样保留。
var accountKeys = []string{"version", "transport", "relay", "tunnelKey", "nodes", "relayAdmin", "relayPin", "relayAdminDirect"}

// decodeAccount 解析配置条目的内容。空内容是空配置；解析不了的返回 ErrBadConfig。
func decodeAccount(notes string) (*Account, error) {
	a := &Account{Version: 1}
	if strings.TrimSpace(notes) == "" {
		return a, nil
	}
	if err := json.Unmarshal([]byte(notes), &a.extra); err != nil {
		return nil, ErrBadConfig
	}
	if err := json.Unmarshal([]byte(notes), a); err != nil {
		return nil, ErrBadConfig
	}
	// 指纹只认顶层的 relayPin；relay 对象里混进来的 pin 不算数。
	a.Relay.Pin = ""
	if raw, ok := a.extra["relayPin"]; ok {
		if err := json.Unmarshal(raw, &a.Relay.Pin); err != nil {
			return nil, ErrBadConfig
		}
	}
	for _, k := range accountKeys {
		delete(a.extra, k)
	}
	return a, nil
}

// encode 是配置条目要写回的内容。
func (a *Account) encode() ([]byte, error) {
	if a.Version == 0 {
		a.Version = 1
	}
	if a.Nodes == nil {
		a.Nodes = []Entry{}
	}
	out := map[string]any{}
	for k, raw := range a.extra {
		out[k] = raw
	}
	relay := a.Relay
	relay.Pin = ""
	out["version"], out["relay"], out["tunnelKey"], out["nodes"] = a.Version, relay, a.TunnelKey, a.Nodes
	if a.Relay.Pin != "" {
		out["relayPin"] = a.Relay.Pin
	}
	if a.Transport != "" {
		out["transport"] = a.Transport
	}
	if a.RelayAdmin != nil {
		out["relayAdmin"] = a.RelayAdmin
	}
	if a.RelayAdminDirect != nil {
		out["relayAdminDirect"] = a.RelayAdminDirect
	}
	return json.MarshalIndent(out, "", "  ")
}

// Mode 返回账号使用的传输方式。
func (a *Account) Mode() string { return normalizeTransport(a.Transport) }

func normalizeTransport(t string) string {
	if t == TransportRelay {
		return TransportRelay
	}
	return TransportTailscale
}

// Node 按 ID 查找节点。
func (a *Account) Node(id string) (Entry, bool) {
	for _, n := range a.Nodes {
		if n.ID == id {
			return n, true
		}
	}
	return Entry{}, false
}

// Signer 返回账号隧道私钥。
func (a *Account) Signer() (ssh.Signer, error) {
	if strings.TrimSpace(a.TunnelKey) == "" {
		return nil, tunnel.ErrNotConfigured
	}
	s, err := ssh.ParsePrivateKey([]byte(strings.TrimSpace(a.TunnelKey) + "\n"))
	if err != nil {
		return nil, fmt.Errorf("%w: 账号隧道私钥无法解析", ErrBadConfig)
	}
	return s, nil
}

// TunnelPub 返回账号隧道公钥（authorized_keys 格式），没有密钥时为空。
func (a *Account) TunnelPub() string {
	s, err := a.Signer()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey())))
}

// LoadAccount 从已解锁的保险库读配置条目。条目不存在时返回空配置。
func LoadAccount(v *vault.Vault) (*Account, error) {
	a, err := loadAccount(v)
	if a != nil {
		// 邮箱不在配置条目里，每次读出来时填上，随请求报给 Relay。
		a.Relay.User = v.Email()
	}
	return a, err
}

func loadAccount(v *vault.Vault) (*Account, error) {
	items, err := v.Items()
	if err != nil {
		return nil, err
	}
	for _, it := range items {
		if it.Type != vault.CipherSecureNote || it.Name != ConfigItemName || it.Deleted {
			continue
		}
		if it.Unreadable != "" {
			return nil, fmt.Errorf("%w: %s", ErrBadConfig, it.Unreadable)
		}
		a, err := decodeAccount(it.Notes)
		if err != nil {
			return nil, err
		}
		a.itemID = it.ID
		return a, nil
	}
	return &Account{Version: 1}, nil
}

// Save 把配置写回保险库，条目不存在则新建。
func (a *Account) Save(ctx context.Context, v *vault.Vault) error {
	body, err := a.encode()
	if err != nil {
		return err
	}
	it := vault.Item{Type: vault.CipherSecureNote, Name: ConfigItemName}
	if a.itemID != "" {
		if it, err = v.Item(a.itemID); err != nil {
			return err
		}
	}
	it.Notes = string(body)
	saved, err := v.SaveItem(ctx, it)
	if err != nil {
		return err
	}
	a.itemID = saved.ID
	return nil
}

// EnsureTunnelKey 在没有账号隧道密钥时生成一把。返回是否生成了新的。
func (a *Account) EnsureTunnelKey() (bool, error) {
	if strings.TrimSpace(a.TunnelKey) != "" {
		return false, nil
	}
	key, _, err := newKey("webssh tunnel")
	if err != nil {
		return false, err
	}
	a.TunnelKey = key
	return true, nil
}

// newKey 生成 Ed25519 密钥，返回 OpenSSH 格式私钥和公钥行。
func newKey(comment string) (private, public string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return "", "", err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(block)), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))), nil
}

func newNodeID() string { return NewNodeID() }

// NewNodeID 生成新的出口节点 ID（"n-" + 12 位十六进制）。
func NewNodeID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return "n-" + hex.EncodeToString(b)
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }
