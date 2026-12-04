// Package config 管理 Agent 本机的配置文件。里面没有任何凭据。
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
	// UpdateURL 是更新源；为空用默认的 GitHub Releases 地址。
	UpdateURL string `json:"updateUrl,omitempty"`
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
