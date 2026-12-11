package webapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/xuebkgithub/webssh/internal/node"
)

// MemoryAccount 是内存里的账号配置条目：给跨包的端到端测试用，让 Agent 不依赖 Vaultwarden
// 就能签发、吊销远程客户端。正式运行时不会用到。
type MemoryAccount struct {
	Unlocked func() bool
	Load     func() (*node.Account, error)
	Save     func(ctx context.Context, acc *node.Account) error
}

// UseMemoryAccount 把账号配置条目的读写换成内存实现。要在 Start 之前、第一次签发之前调用。
func (s *Server) UseMemoryAccount(m MemoryAccount) {
	if s.hub == nil {
		// 悄悄不生效会让测试以为用的是内存账号，其实走了真的保险库。
		panic("webapi: UseMemoryAccount 需要客户端入口（clientHub）已创建")
	}
	s.hub.acct = acctAccess{unlocked: m.Unlocked, load: m.Load, save: m.Save}
}

// OpenTestSession 放一个已登录的浏览器会话，返回要带上的 Cookie。仅供测试。
func (s *Server) OpenTestSession() *http.Cookie {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	token := "test-" + hex.EncodeToString(b)
	s.mu.Lock()
	s.webSessions[token] = time.Now().Add(time.Hour)
	s.mu.Unlock()
	return &http.Cookie{Name: cookieName, Value: token, Path: "/"}
}
