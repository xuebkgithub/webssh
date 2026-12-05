package webapi

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/xuebkgithub/webssh/internal/ipc"
)

// 管理接口：命令行经内部套接字调用本地接口。约定见 docs/命令行与文件管理方案.md 第 3 节。
//
// 套接字在数据目录里（0600），令牌由数据目录里的密钥算出：能读数据目录的人就是运行
// Agent 的用户，不再要求主密码登录，也算作"本机"。需要保险库的操作仍然要先解锁。

type adminKey struct{}

// adminRemote 是管理请求在日志里的来源。
const adminRemote = "cli"

// fromAdmin 报告请求是不是命令行经管理接口发来的。
func fromAdmin(r *http.Request) bool {
	ok, _ := r.Context().Value(adminKey{}).(bool)
	return ok
}

// adminHandler 校验令牌后，把 /internal/v1/admin/<路径> 交给 /api/v1/<路径> 的处理函数。
func (s *Server) adminHandler() http.Handler {
	routes := s.routes()
	want := []byte(ipc.AdminToken(s.internal.secret))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !hmac.Equal([]byte(got), want) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		id := make([]byte, 6)
		rand.Read(id)
		reqID := hex.EncodeToString(id)
		w.Header().Set("X-Request-Id", reqID)
		ctx := context.WithValue(r.Context(), requestIDKey{}, reqID)
		ctx = context.WithValue(ctx, adminKey{}, true)
		r2 := r.Clone(ctx)
		r2.URL.Path = "/api/v1" + strings.TrimPrefix(r.URL.Path, ipc.PathAdmin)
		r2.URL.RawPath = ""
		r2.RemoteAddr = adminRemote
		r2.Body = http.MaxBytesReader(w, r.Body, bodyLimit(r2))
		routes.ServeHTTP(w, r2)
	})
}
