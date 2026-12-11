// Package clients 保存 Agent 侧的远程客户端记录（clients.json）：Gate 主机密钥、
// 客户端的加入状态与公钥、Relay 子令牌编号等。加入密钥只存 SHA-256，文件权限 0600。
package clients

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/node"
)

const (
	StatePending = "pending"
	StateActive  = "active"

	// JoinWindow 是加入密钥的有效期。
	JoinWindow = 24 * time.Hour
)

// 客户端范围。
var validScopes = map[string]bool{"node": true, "config": true, "sessions": true, "files": true}

// Client 是一条客户端记录。
type Client struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	Scopes       []string   `json:"scopes"`
	Created      time.Time  `json:"created"`
	Expires      *time.Time `json:"expires,omitempty"`
	State        string     `json:"state"` // pending | active
	SecretHash   string     `json:"secretHash,omitempty"`
	JoinBy       time.Time  `json:"joinBy"`
	PubKey       string     `json:"pubKey,omitempty"` // authorized_keys 格式，无换行
	NodeID       string     `json:"nodeId,omitempty"`
	NodePending  bool       `json:"nodePending,omitempty"`
	NodeEnrolled bool       `json:"nodeEnrolled,omitempty"`
	RelaySubID   string     `json:"relaySubId,omitempty"`
	LastSeen     *time.Time `json:"lastSeen,omitempty"`
	Host         string     `json:"host,omitempty"`
	Version      string     `json:"version,omitempty"`
}

// RelayCache 是账号里 Relay 设置的副本，锁定时 Gate 仍可用（见设计 D5）。
type RelayCache struct {
	URL     string            `json:"url"`
	Token   string            `json:"token,omitempty"`
	Pin     string            `json:"pin,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// State 是 clients.json 的内容。
type State struct {
	GateKey            string      `json:"gateKey"` // OpenSSH PEM 私钥
	GateNode           string      `json:"gateNode"`
	Relay              *RelayCache `json:"relay,omitempty"`
	TunnelPub          string      `json:"tunnelPub,omitempty"`
	Transport          string      `json:"transport,omitempty"`
	Clients            []Client    `json:"clients"`
	PendingRelayRevoke []string    `json:"pendingRelayRevoke,omitempty"`
	// PendingNodeRemoval 是已吊销、但保险库名单里的出口节点还没移除的节点 ID。
	PendingNodeRemoval []string `json:"pendingNodeRemoval,omitempty"`
}

// Store 是 clients.json 的内存副本，所有变更立即落盘。
type Store struct {
	mu     sync.Mutex
	path   string
	st     State
	signer ssh.Signer
	now    func() time.Time
}

// Open 读取 path；文件不存在时生成 Gate 主机密钥和 GateNode 并写入。
func Open(path string) (*Store, error) {
	s := &Store{path: path, now: time.Now}
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &s.st); err != nil {
			return nil, fmt.Errorf("clients: 解析 %s 失败: %w", path, err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	changed := false
	if s.st.GateKey == "" {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		blk, err := ssh.MarshalPrivateKey(priv, "webssh-gate")
		if err != nil {
			return nil, err
		}
		s.st.GateKey = string(pem.EncodeToMemory(blk))
		changed = true
	}
	if s.st.GateNode == "" {
		s.st.GateNode = "g-" + randHex(6)
		changed = true
	}
	if s.signer, err = ssh.ParsePrivateKey([]byte(s.st.GateKey)); err != nil {
		return nil, fmt.Errorf("clients: Gate 主机密钥无法解析: %w", err)
	}
	if s.st.Clients == nil {
		s.st.Clients = []Client{}
	}
	if changed {
		if err := s.save(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func hashSecret(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func keyLine(k ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

// save 需在持锁时调用。
func (s *Store) save() error {
	b, err := json.MarshalIndent(s.st, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(s.path, b)
}

func (s *Store) find(id string) int {
	for i := range s.st.Clients {
		if s.st.Clients[i].ID == id {
			return i
		}
	}
	return -1
}

func cloneClient(c Client) Client {
	c.Scopes = append([]string(nil), c.Scopes...)
	if c.Expires != nil {
		t := *c.Expires
		c.Expires = &t
	}
	if c.LastSeen != nil {
		t := *c.LastSeen
		c.LastSeen = &t
	}
	return c
}

// Issue 新建一条 pending 记录，返回记录和加入密钥明文（只此一次）。scopes 为空时用 node,config。
// days > 0 时客户端在签发 days 天后过期。
func (s *Store) Issue(name string, scopes []string, days int) (Client, string, error) {
	if n := utf8.RuneCountInString(name); n < 1 || n > 64 {
		return Client{}, "", errors.New("客户端名称长度须为 1 到 64 个字符")
	}
	if days < 0 {
		return Client{}, "", errors.New("有效天数不能为负")
	}
	if len(scopes) == 0 {
		scopes = []string{"node", "config"}
	}
	seen := map[string]bool{}
	for _, sc := range scopes {
		if !validScopes[sc] {
			return Client{}, "", fmt.Errorf("不支持的范围 %q（可选 node、config、sessions、files）", sc)
		}
		if seen[sc] {
			return Client{}, "", fmt.Errorf("范围 %q 重复", sc)
		}
		seen[sc] = true
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return Client{}, "", err
	}
	secret := base64.RawURLEncoding.EncodeToString(raw)

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	c := Client{
		ID: "c-" + randHex(6), Name: name, Scopes: append([]string(nil), scopes...),
		Created: now, State: StatePending, SecretHash: hashSecret(secret),
		JoinBy: now.Add(JoinWindow), NodeID: node.NewNodeID(),
	}
	if days > 0 {
		e := now.Add(time.Duration(days) * 24 * time.Hour)
		c.Expires = &e
	}
	s.st.Clients = append(s.st.Clients, c)
	if err := s.save(); err != nil {
		s.st.Clients = s.st.Clients[:len(s.st.Clients)-1]
		return Client{}, "", err
	}
	return cloneClient(c), secret, nil
}

// CheckJoin 判断加入密钥是否有效：记录为 pending、未过 JoinBy、哈希相等。
func (s *Store) CheckJoin(id, secret string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.find(id)
	// 记录不存在时也做一次比较，避免耗时差异。
	want := hashSecret("")
	ok := i >= 0 && s.st.Clients[i].State == StatePending && s.now().Before(s.st.Clients[i].JoinBy)
	if i >= 0 {
		want = s.st.Clients[i].SecretHash
	}
	eq := subtle.ConstantTimeCompare([]byte(hashSecret(secret)), []byte(want)) == 1
	return ok && eq && want != ""
}

// Bind 把客户端公钥绑到 pending 记录上：状态改 active，清掉加入密钥哈希。
func (s *Store) Bind(id string, key ssh.PublicKey, host, version string) (Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.find(id)
	if i < 0 {
		return Client{}, errors.New("客户端不存在")
	}
	c := &s.st.Clients[i]
	if c.State != StatePending || !s.now().Before(c.JoinBy) {
		return Client{}, errors.New("客户端不在可加入状态")
	}
	old := *c
	c.State, c.SecretHash, c.PubKey, c.Host, c.Version = StateActive, "", keyLine(key), host, version
	if err := s.save(); err != nil {
		*c = old
		return Client{}, err
	}
	return cloneClient(*c), nil
}

func (s *Store) expired(c Client) bool {
	return c.Expires != nil && !s.now().Before(*c.Expires)
}

// ByKey 按公钥找 active 且未过期的客户端。
func (s *Store) ByKey(key ssh.PublicKey) (Client, bool) {
	line := keyLine(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.st.Clients {
		if c.State == StateActive && c.PubKey != "" &&
			subtle.ConstantTimeCompare([]byte(c.PubKey), []byte(line)) == 1 && !s.expired(c) {
			return cloneClient(c), true
		}
	}
	return Client{}, false
}

// Remove 删除记录并返回被删的那条。
func (s *Store) Remove(id string) (Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.find(id)
	if i < 0 {
		return Client{}, errors.New("客户端不存在")
	}
	old := append([]Client(nil), s.st.Clients...)
	c := s.st.Clients[i]
	s.st.Clients = append(s.st.Clients[:i:i], s.st.Clients[i+1:]...)
	if err := s.save(); err != nil {
		s.st.Clients = old
		return Client{}, err
	}
	return cloneClient(c), nil
}

// Expired 返回已过有效期的客户端（含仍是 pending 但过了有效期的）。
func (s *Store) Expired() []Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Client
	for _, c := range s.st.Clients {
		if s.expired(c) {
			out = append(out, cloneClient(c))
		}
	}
	return out
}

// Lapsed 返回该清理的客户端：已过有效期的，以及一直没有加入、已过加入期限的 pending 记录。
func (s *Store) Lapsed() []Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Client
	for _, c := range s.st.Clients {
		if s.expired(c) || (c.State == StatePending && !s.now().Before(c.JoinBy)) {
			out = append(out, cloneClient(c))
		}
	}
	return out
}

// SetClock 替换 Store 用的时钟，供测试使用。
func (s *Store) SetClock(now func() time.Time) {
	s.mu.Lock()
	s.now = now
	s.mu.Unlock()
}

// Touch 记录客户端最近一次连接时间。尽力而为，落盘失败不报错。
func (s *Store) Touch(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := s.find(id); i >= 0 {
		t := s.now()
		s.st.Clients[i].LastSeen = &t
		_ = s.save()
	}
}

func (s *Store) update(id string, f func(*Client)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.find(id)
	if i < 0 {
		return errors.New("客户端不存在")
	}
	old := s.st.Clients[i]
	f(&s.st.Clients[i])
	if err := s.save(); err != nil {
		s.st.Clients[i] = old
		return err
	}
	return nil
}

// SetRelaySub 记下给这个客户端签发的 Relay 子令牌编号。
func (s *Store) SetRelaySub(id, subID string) error {
	return s.update(id, func(c *Client) { c.RelaySubID = subID })
}

// MarkNode 更新出口节点登记状态。
func (s *Store) MarkNode(id string, pending, enrolled bool) error {
	return s.update(id, func(c *Client) { c.NodePending, c.NodeEnrolled = pending, enrolled })
}

// AddPendingRevoke 把子令牌编号加入待吊销列表（去重）。
func (s *Store) AddPendingRevoke(subID string) {
	if subID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.st.PendingRelayRevoke {
		if x == subID {
			return
		}
	}
	s.st.PendingRelayRevoke = append(s.st.PendingRelayRevoke, subID)
	_ = s.save()
}

// DonePendingRevoke 把子令牌编号移出待吊销列表。
func (s *Store) DonePendingRevoke(subID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, x := range s.st.PendingRelayRevoke {
		if x != subID {
			out = append(out, x)
		}
	}
	if len(out) != len(s.st.PendingRelayRevoke) {
		s.st.PendingRelayRevoke = out
		_ = s.save()
	}
}

// AddPendingNodeRemoval 记下一个要从保险库名单移除的出口节点（去重）。返回是否落盘成功。
func (s *Store) AddPendingNodeRemoval(nodeID string) error {
	if nodeID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.st.PendingNodeRemoval {
		if x == nodeID {
			return nil
		}
	}
	s.st.PendingNodeRemoval = append(s.st.PendingNodeRemoval, nodeID)
	if err := s.save(); err != nil {
		s.st.PendingNodeRemoval = s.st.PendingNodeRemoval[:len(s.st.PendingNodeRemoval)-1]
		return err
	}
	return nil
}

// DonePendingNodeRemoval 把节点 ID 移出待移除列表。
func (s *Store) DonePendingNodeRemoval(nodeID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, x := range s.st.PendingNodeRemoval {
		if x != nodeID {
			out = append(out, x)
		}
	}
	if len(out) != len(s.st.PendingNodeRemoval) {
		s.st.PendingNodeRemoval = out
		_ = s.save()
	}
}

// SetAccount 更新账号设置的副本（Relay、账号隧道公钥、传输方式）。
func (s *Store) SetAccount(r *RelayCache, tunnelPub, transport string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	oldR, oldP, oldT := s.st.Relay, s.st.TunnelPub, s.st.Transport
	if r != nil {
		c := *r
		c.Headers = maps.Clone(r.Headers)
		s.st.Relay = &c
	} else {
		s.st.Relay = nil
	}
	s.st.TunnelPub, s.st.Transport = tunnelPub, transport
	if err := s.save(); err != nil {
		s.st.Relay, s.st.TunnelPub, s.st.Transport = oldR, oldP, oldT
		return err
	}
	return nil
}

// List 返回所有客户端记录的副本。
func (s *Store) List() []Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Client, 0, len(s.st.Clients))
	for _, c := range s.st.Clients {
		out = append(out, cloneClient(c))
	}
	return out
}

// GateSigner 返回 Gate 的主机密钥。
func (s *Store) GateSigner() ssh.Signer { return s.signer }

// Snapshot 返回当前状态的副本。
func (s *Store) Snapshot() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.st
	st.Clients = make([]Client, 0, len(s.st.Clients))
	for _, c := range s.st.Clients {
		st.Clients = append(st.Clients, cloneClient(c))
	}
	st.PendingRelayRevoke = append([]string(nil), s.st.PendingRelayRevoke...)
	st.PendingNodeRemoval = append([]string(nil), s.st.PendingNodeRemoval...)
	if s.st.Relay != nil {
		r := *s.st.Relay
		r.Headers = maps.Clone(r.Headers)
		st.Relay = &r
	}
	return st
}
