// Package clientcfg 是远程客户端（webssh-client）的本地配置和身份密钥。
//
// 它只依赖 tunnel、update、relaypin、config 这几个客户端本来就要用的包，
// 不能引入保险库、Agent 接口层或 Tailscale（见 cmd/client 的依赖检查）。
package clientcfg

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/relaypin"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/update"
)

const (
	configFile   = "client.json"
	identityFile = "identity.key"
	maskText     = "已设置"
)

// Config 是 client.json 的内容。
type Config struct {
	Agent       string   `json:"agent,omitempty"`
	ClientID    string   `json:"clientId,omitempty"`
	GateHostKey string   `json:"gateHostKey,omitempty"`
	GateNode    string   `json:"gateNode,omitempty"`
	Scopes      []string `json:"scopes,omitempty"`
	Relay       struct {
		URL     string            `json:"url,omitempty"`
		Pin     string            `json:"pin,omitempty"`
		Headers map[string]string `json:"headers,omitempty"`
		Token   string            `json:"token,omitempty"`
		TokenID string            `json:"tokenId,omitempty"`
		Expires time.Time         `json:"expires,omitzero"`
	} `json:"relay"`
	Update struct {
		URL     string   `json:"url,omitempty"`
		Mirrors []string `json:"mirrors,omitempty"`
		Proxy   string   `json:"proxy,omitempty"`
	} `json:"update"`
	Sync        bool      `json:"sync"`
	Revision    string    `json:"revision,omitempty"`
	LastSync    time.Time `json:"lastSync,omitzero"`
	LastSyncErr string    `json:"lastSyncErr,omitempty"`
	Node        struct {
		ID        string   `json:"id,omitempty"`
		TunnelPub string   `json:"tunnelPub,omitempty"`
		Enrolled  bool     `json:"enrolled,omitempty"`
		Retired   bool     `json:"retired,omitempty"`
		Deny      []string `json:"deny,omitempty"`
	} `json:"node"`
}

// New 返回默认配置（同步开着）。
func New() *Config { return &Config{Sync: true} }

// Load 读 dir/client.json；文件不存在时返回默认配置。
func Load(dir string) (*Config, error) {
	c := New()
	b, err := os.ReadFile(filepath.Join(dir, configFile))
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("读取 %s 失败：%w", configFile, err)
	}
	return c, nil
}

// Save 写 dir/client.json（0600，原子替换）。
func (c *Config) Save(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(dir, configFile), b)
}

// SyncNode 是 config@webssh 应答里的 node 部分。
type SyncNode struct {
	ID        string `json:"id"`
	TunnelPub string `json:"tunnelPub"`
	Enrolled  bool   `json:"enrolled"`
}

// SyncPayload 是 config@webssh 和 join@webssh 的应答。只声明白名单里的字段：
// 应答里多出来的东西（主机列表、隧道私钥等）解码时直接丢掉，不会落盘。
type SyncPayload struct {
	Revision string `json:"revision"`
	Relay    struct {
		URL     string            `json:"url"`
		Pin     string            `json:"pin"`
		Headers map[string]string `json:"headers"`
		Gate    string            `json:"gate"`
		Token   string            `json:"token"`
		TokenID string            `json:"tokenId"`
		Expires string            `json:"expires"`
	} `json:"relay"`
	Update struct {
		URL     string   `json:"url"`
		Mirrors []string `json:"mirrors"`
		Proxy   string   `json:"proxy"`
	} `json:"update"`
	Node   *SyncNode `json:"node"`
	Client *struct {
		ID     string   `json:"id"`
		Scopes []string `json:"scopes"`
	} `json:"client"`
}

func checkRelayURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "wss" || u.Host == "" {
		return errors.New("relay 地址必须以 wss:// 开头，形如 wss://relay.example.com")
	}
	return nil
}

func checkUpdateURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("更新源必须是 https:// 地址")
	}
	return nil
}

func checkPin(s string) error {
	if s != "" && !relaypin.Valid(s) {
		return errors.New("指纹（Relay pin）格式不对")
	}
	return nil
}

func normalizeMirrors(in []string) ([]string, error) {
	var out []string
	for _, m := range in {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		n, err := update.NormalizeMirror(m)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// Apply 把同步应答逐项校验后应用，返回被拒绝的项（含原因）；被拒绝的项保持原值，其余照常。
// 有被拒绝项时不更新 Revision，下次同步会再次尝试并再次报告。
// Sync 为假时只应用接入所需的项（Relay 令牌、网关节点、出口节点），不碰 Relay 地址和更新设置。
func (c *Config) Apply(p SyncPayload) (rejected []string) {
	reject := func(item string, err error) { rejected = append(rejected, item+"："+err.Error()) }

	// 接入所需：与同步开关无关。
	if p.Relay.Token != "" {
		c.Relay.Token, c.Relay.TokenID = p.Relay.Token, p.Relay.TokenID
		if t, err := time.Parse(time.RFC3339, p.Relay.Expires); err == nil {
			c.Relay.Expires = t
		} else {
			c.Relay.Expires = time.Time{}
		}
	}
	if p.Relay.Gate != "" {
		c.GateNode = p.Relay.Gate
	}
	if p.Node != nil {
		c.Node.ID, c.Node.TunnelPub, c.Node.Enrolled = p.Node.ID, p.Node.TunnelPub, p.Node.Enrolled
	}
	if p.Client != nil {
		c.ClientID = p.Client.ID
		c.Scopes = append([]string(nil), p.Client.Scopes...)
	}

	if c.Sync {
		if p.Relay.URL == "" {
			c.Relay.URL = ""
		} else if err := checkRelayURL(p.Relay.URL); err != nil {
			reject("relay.url", err)
		} else {
			c.Relay.URL = p.Relay.URL
		}
		if err := checkPin(p.Relay.Pin); err != nil {
			reject("relay.pin", err)
		} else {
			c.Relay.Pin = p.Relay.Pin
		}
		if len(p.Relay.Headers) == 0 {
			c.Relay.Headers = nil
		} else {
			h := make(map[string]string, len(p.Relay.Headers))
			for k, v := range p.Relay.Headers {
				h[k] = v
			}
			c.Relay.Headers = h
		}
		if p.Update.URL == "" {
			c.Update.URL = ""
		} else if err := checkUpdateURL(p.Update.URL); err != nil {
			reject("update.url", err)
		} else {
			c.Update.URL = p.Update.URL
		}
		if m, err := normalizeMirrors(p.Update.Mirrors); err != nil {
			reject("update.mirrors", err)
		} else {
			c.Update.Mirrors = m
		}
		if px, err := update.NormalizeProxy(p.Update.Proxy); err != nil {
			reject("update.proxy", err)
		} else {
			c.Update.Proxy = px
		}
		if len(rejected) == 0 {
			c.Revision = p.Revision
		}
	}
	c.LastSync = time.Now().UTC()
	c.LastSyncErr = strings.Join(rejected, "；")
	return rejected
}

var errSyncOn = errors.New("同步开着，这一项以 Agent 为准；要自己设置请先 config set sync off")

// Set 设置一项。键：agent、relay-url、relay-pin、update-url、update-mirrors、update-proxy、sync、exit-deny。
func (c *Config) Set(key, value string) error {
	value = strings.TrimSpace(value)
	switch key {
	case "agent":
		c.Agent = value
		return nil
	case "sync":
		switch strings.ToLower(value) {
		case "on", "true", "1", "yes":
			c.Sync = true
		case "off", "false", "0", "no":
			c.Sync = false
		default:
			return errors.New("sync 的值应为 on 或 off")
		}
		return nil
	case "exit-deny":
		var out []string
		for _, s := range strings.Split(value, ",") {
			if s = strings.TrimSpace(s); s == "" {
				continue
			}
			if _, _, err := net.ParseCIDR(s); err != nil {
				return fmt.Errorf("%q 不是有效的网段，应写成 10.0.0.0/8 的形式", s)
			}
			out = append(out, s)
		}
		c.Node.Deny = out
		return nil
	case "relay-url", "relay-pin", "update-url", "update-mirrors", "update-proxy":
		if c.Sync {
			return errSyncOn
		}
	default:
		return fmt.Errorf("不认识的设置项 %q", key)
	}
	switch key {
	case "relay-url":
		if err := checkRelayURL(value); err != nil {
			return err
		}
		c.Relay.URL = value
	case "relay-pin":
		if err := checkPin(value); err != nil {
			return err
		}
		c.Relay.Pin = value
	case "update-url":
		if value != "" {
			if err := checkUpdateURL(value); err != nil {
				return err
			}
		}
		c.Update.URL = value
	case "update-mirrors":
		m, err := normalizeMirrors(strings.Split(value, ","))
		if err != nil {
			return err
		}
		c.Update.Mirrors = m
	case "update-proxy":
		px, err := update.NormalizeProxy(value)
		if err != nil {
			return err
		}
		c.Update.Proxy = px
	}
	return nil
}

// maskProxy 把代理地址里的密码换成"已设置"。
func maskProxy(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.User == nil {
		return s
	}
	if _, has := u.User.Password(); !has {
		return s
	}
	return strings.Replace(s, u.User.String()+"@", u.User.Username()+":"+maskText+"@", 1)
}

// Get 返回可显示的配置。令牌、代理密码、请求头的值只显示"已设置"。
func (c *Config) Get() map[string]string {
	onOff := func(b bool) string {
		if b {
			return "on"
		}
		return "off"
	}
	m := map[string]string{
		"agent":          c.Agent,
		"client.id":      c.ClientID,
		"client.scopes":  strings.Join(c.Scopes, ","),
		"gate.node":      c.GateNode,
		"relay.url":      c.Relay.URL,
		"relay.pin":      c.Relay.Pin,
		"update.url":     c.Update.URL,
		"update.mirrors": strings.Join(c.Update.Mirrors, ","),
		"update.proxy":   maskProxy(c.Update.Proxy),
		"sync":           onOff(c.Sync),
		"node.id":        c.Node.ID,
		"node.enrolled":  onOff(c.Node.Enrolled),
		"exit-deny":      strings.Join(c.Node.Deny, ","),
		"relay.token":    "",
		"relay.headers":  "",
	}
	if c.Relay.Token != "" {
		m["relay.token"] = maskText
	}
	var names []string
	for k := range c.Relay.Headers {
		names = append(names, k)
	}
	sort.Strings(names)
	if len(names) > 0 {
		m["relay.headers"] = strings.Join(names, ",") + "（值" + maskText + "）"
	}
	return m
}

// RelayConfig 转成隧道包用的 Relay 设置。
func (c *Config) RelayConfig() tunnel.RelayConfig {
	var h map[string]string
	if len(c.Relay.Headers) > 0 {
		h = make(map[string]string, len(c.Relay.Headers))
		for k, v := range c.Relay.Headers {
			h[k] = v
		}
	}
	return tunnel.RelayConfig{URL: c.Relay.URL, Token: c.Relay.Token, Headers: h, Pin: c.Relay.Pin}
}

// UpdateNet 转成更新包用的网络设置。客户端不读环境变量代理，所以 NoEnvProxy 为 true：
// 没配代理就直连。
func (c *Config) UpdateNet() update.Net {
	return update.Net{Mirrors: append([]string(nil), c.Update.Mirrors...), Proxy: c.Update.Proxy, NoEnvProxy: true}
}

// LoadIdentity 读 dir/identity.key。
func LoadIdentity(dir string) (ssh.Signer, error) {
	b, err := os.ReadFile(filepath.Join(dir, identityFile))
	if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(b)
}

// GenerateIdentity 生成新的 Ed25519 身份密钥，只在内存里，返回签名器和 OpenSSH 格式的私钥。
// 确认要用时再用 SaveIdentity 写盘。
func GenerateIdentity() (ssh.Signer, []byte, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, "webssh-client")
	if err != nil {
		return nil, nil, err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, nil, err
	}
	return signer, pem.EncodeToMemory(block), nil
}

// SaveIdentity 把 GenerateIdentity 返回的私钥写入 dir/identity.key（0600）。
func SaveIdentity(dir string, key []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(dir, identityFile), key)
}

// NewIdentity 生成新的 Ed25519 身份密钥并写入 dir/identity.key（0600）。
func NewIdentity(dir string) (ssh.Signer, error) {
	signer, key, err := GenerateIdentity()
	if err != nil {
		return nil, err
	}
	if err := SaveIdentity(dir, key); err != nil {
		return nil, err
	}
	return signer, nil
}
