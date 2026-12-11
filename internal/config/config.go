// Package config 管理 Agent 本机的配置文件。里面没有保险库和主机的任何凭据；唯一可能出现
// 密码的是更新代理的地址（UpdateProxy）。
package config

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// DefaultPort 是 Agent 本地界面的默认端口。
const DefaultPort = 8722

// Config 是配置文件的内容。
type Config struct {
	ServerURL string `json:"serverUrl"`
	Email     string `json:"email"`
	DeviceID  string `json:"deviceId"`

	Port               int  `json:"port"`
	LAN                bool `json:"lan"`                // 是否监听所有网卡
	AutoLockMinutes    int  `json:"autoLockMinutes"`    // 0 表示不自动锁定
	SessionKeepMinutes int  `json:"sessionKeepMinutes"` // 无人附着的会话保留多久
	AutoUpdate         bool `json:"autoUpdate"`
	// LocalShell 允许在界面里打开本机的 shell。默认关闭。
	LocalShell bool `json:"localShell,omitempty"`
	// LocalShellLAN 允许经局域网访问的浏览器也使用本机终端。默认关闭。
	LocalShellLAN bool `json:"localShellLan,omitempty"`
	// RemoteShell 允许本账号的其他 Agent 经隧道打开这台机器的 shell。默认关闭。
	RemoteShell bool `json:"remoteShell,omitempty"`
	// NoPeerSessions 为真时不允许本账号的其他 Agent 查看和接入这台机器上的终端会话。
	// 这项功能默认允许，所以记的是"不允许"：配置文件里没有这一项就是允许。
	NoPeerSessions bool `json:"noPeerSessions,omitempty"`
	// NoPeerForwards 为真时不允许本账号的其他 Agent 查看和启停这台机器上的端口转发。
	// 零值是允许，老的配置文件不用迁移。
	NoPeerForwards bool `json:"noPeerForwards,omitempty"`
	// UpdateURL 是更新源；为空用默认的 GitHub Releases 地址。
	UpdateURL string `json:"updateUrl,omitempty"`
	// UpdateMirrors 是连不上 GitHub 时用的加速前缀，例如 "https://gh-proxy.com/"，按顺序尝试，
	// 都不行再直连。UpdateProxy 是下载更新用的 HTTP 或 SOCKS5 代理，可以带用户名和密码：
	// 这是配置文件里唯一可能有密码的地方，文件权限是 0600。两项都只用于更新。
	UpdateMirrors []string `json:"updateMirrors,omitempty"`
	UpdateProxy   string   `json:"updateProxy,omitempty"`

	// ClientListen 是给远程客户端（webssh-client）直连的监听地址，例如 "0.0.0.0:7422"。
	// 空表示不开直连入口。
	ClientListen string `json:"clientListen,omitempty"`

	// 访问 Vaultwarden 的几个参数。没写的用 VaultDefaults 里的值；读的时候用 Vault()。
	VaultConnectSeconds int `json:"vaultConnectSeconds,omitempty"` // 建立连接加 TLS 握手的超时，每个地址单独计
	VaultTimeoutSeconds int `json:"vaultTimeoutSeconds,omitempty"` // 单次请求的超时
	// VaultRetries 是同步连不上时再试几次。0 是有意义的值（不重试），所以用指针区分"没写"。
	VaultRetries      *int `json:"vaultRetries,omitempty"`
	VaultSyncMinutes  int  `json:"vaultSyncMinutes,omitempty"`  // 定时同步的间隔
	VaultRetrySeconds int  `json:"vaultRetrySeconds,omitempty"` // 离线后多久再试一次
	// VaultRoute 是到 Vaultwarden 走哪条线路：auto（先直连，不通换 Relay）、direct、relay。没写按 auto。
	VaultRoute string `json:"vaultRoute,omitempty"`
}

// VaultSettings 是补上默认值之后的保险库参数。
type VaultSettings struct {
	ConnectSeconds, TimeoutSeconds, Retries, SyncMinutes, RetrySeconds int
}

// VaultDefaults 是保险库参数的默认值。
var VaultDefaults = VaultSettings{ConnectSeconds: 8, TimeoutSeconds: 30, Retries: 2, SyncMinutes: 5, RetrySeconds: 30}

// VaultLimits 是各个保险库参数允许的范围，下标 0 是下限，1 是上限。
var VaultLimits = struct{ Connect, Timeout, Retries, Sync, Retry [2]int }{
	Connect: [2]int{3, 60}, Timeout: [2]int{5, 300}, Retries: [2]int{0, 5}, Sync: [2]int{1, 1440}, Retry: [2]int{10, 600},
}

// Vault 返回保险库的参数，没写的或超出范围的用默认值。
func (c Config) Vault() VaultSettings {
	pick := func(v int, lim [2]int, def int) int {
		if v < lim[0] || v > lim[1] {
			return def
		}
		return v
	}
	d, l := VaultDefaults, VaultLimits
	out := VaultSettings{
		ConnectSeconds: pick(c.VaultConnectSeconds, l.Connect, d.ConnectSeconds),
		TimeoutSeconds: pick(c.VaultTimeoutSeconds, l.Timeout, d.TimeoutSeconds),
		Retries:        d.Retries,
		SyncMinutes:    pick(c.VaultSyncMinutes, l.Sync, d.SyncMinutes),
		RetrySeconds:   pick(c.VaultRetrySeconds, l.Retry, d.RetrySeconds),
	}
	if c.VaultRetries != nil {
		out.Retries = pick(*c.VaultRetries, l.Retries, d.Retries)
	}
	return out
}

// Configured 报告是否已完成首次配置。
func (c Config) Configured() bool { return c.ServerURL != "" && c.Email != "" }

// Store 负责读写配置文件。
type Store struct {
	dir string
	mu  sync.RWMutex
	cfg Config
}

// DefaultDir 返回默认的数据目录。
func DefaultDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "webssh"), nil
}

// Open 读取数据目录里的配置；不存在则用默认值创建。目录只有当前用户可读写。
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// 目录已存在时也收紧权限。
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, cfg: Config{Port: DefaultPort, AutoLockMinutes: 30, SessionKeepMinutes: 30, AutoUpdate: true}}
	b, err := os.ReadFile(s.path())
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(b, &s.cfg); err != nil {
			return nil, fmt.Errorf("配置文件损坏: %w", err)
		}
	}
	if s.cfg.Port < 1 || s.cfg.Port > 65535 {
		s.cfg.Port = DefaultPort
	}
	if s.cfg.DeviceID == "" {
		s.cfg.DeviceID = newUUID()
		if err := s.save(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Dir 返回数据目录。
func (s *Store) Dir() string { return s.dir }

// Path 返回数据目录里某个文件的路径。
func (s *Store) Path(name string) string { return filepath.Join(s.dir, name) }

func (s *Store) path() string { return filepath.Join(s.dir, "config.json") }

// Get 返回当前配置的副本。
func (s *Store) Get() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// Update 修改配置并写盘。fn 返回错误时不保存。
func (s *Store) Update(fn func(*Config) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.cfg
	if err := fn(&next); err != nil {
		return err
	}
	prev := s.cfg
	s.cfg = next
	if err := s.save(); err != nil {
		s.cfg = prev
		return err
	}
	return nil
}

func (s *Store) save() error {
	b, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(s.path(), b)
}

// WriteFileAtomic 先写临时文件再改名，权限 0600。
func WriteFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func newUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
