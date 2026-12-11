package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

// 子令牌的签发、删除，以及请求通过子令牌认证时的检查。令牌的存取见 subtokens.go。

const maxSubtokenLabel = 64

// subtokenSharedScope 是子令牌表里"共享令牌这一组"的范围名。表里的范围不能为空，
// 这个名字没有 @，不会和用户的邮箱重名。
const subtokenSharedScope = "(共享令牌)"

func subScope(scope string) string {
	if scope == "" {
		return subtokenSharedScope
	}
	return scope
}

func subForbidden(w http.ResponseWriter, msg string) {
	writeErr(w, http.StatusForbidden, "SUBTOKEN_FORBIDDEN", msg)
}

// authenticateSub 处理"既不是用户令牌也不是共享令牌"的情况：按子令牌查。handled 为假表示
// 它不是子令牌，调用者按令牌错误处理；为真时 ok 和已经回的应答就是结果。
func (s *Server) authenticateSub(w http.ResponseWriter, r *http.Request, token, where string) (p principal, ok, handled bool) {
	st, viaPrev, found, err := s.subs.Peek(token)
	if !found {
		return principal{}, false, false
	}
	switch {
	case errors.Is(err, ErrSubtokenExpired):
		s.log.Warn("子令牌已过期", "sub", st.ID, "ip", s.clientIP(r), "path", where)
		writeErr(w, http.StatusUnauthorized, "SUBTOKEN_EXPIRED", "Relay 子令牌已过期，请重新向 Agent 取令牌")
		return principal{}, false, true
	case err != nil:
		s.log.Error("子令牌查询失败", "ip", s.clientIP(r), "path", where, "err", err)
		writeErr(w, http.StatusInternalServerError, "INTERNAL", "Relay 暂时处理不了这个请求")
		return principal{}, false, true
	}
	scope := st.Scope
	if scope == subtokenSharedScope {
		scope = ""
	}
	pr := principal{scope: scope, epoch: s.epochOf(scope), sub: st.ID, subNode: st.Node, subConnect: st.Connect, subViaPrev: viaPrev}
	// 新令牌的"第一次使用"要等用户状态、共享令牌的检查都过了才算数。
	commit := func() bool {
		if viaPrev || !st.Pending {
			return true
		}
		if err := s.subs.CommitUse(st.ID, token); err != nil {
			s.log.Error("子令牌查询失败", "ip", s.clientIP(r), "path", where, "err", err)
			writeErr(w, http.StatusInternalServerError, "INTERNAL", "Relay 暂时处理不了这个请求")
			return false
		}
		return true
	}
	if scope == "" {
		if s.cfg.SharedTokenOff {
			s.log.Warn("共享令牌已停用，子令牌的请求被拒绝", "sub", st.ID, "ip", s.clientIP(r), "path", where)
			writeErr(w, http.StatusUnauthorized, "SHARED_TOKEN_DISABLED", "这个 Relay 不再接受共享令牌，请向 Relay 的管理员要一个发给本账号的令牌")
			return principal{}, false, true
		}
		return pr, commit(), true
	}
	u, exists := s.users.Get(scope)
	if !exists {
		// 用户删除时子令牌一并删除，走到这里说明两者短暂不一致，按令牌错误处理。
		s.log.Warn("子令牌所属的用户不存在", "sub", st.ID, "user", scope, "ip", s.clientIP(r), "path", where)
		writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "令牌不正确")
		return principal{}, false, true
	}
	if u.Disabled {
		s.log.Warn("停用的用户被拒绝", "user", scope, "sub", st.ID, "ip", s.clientIP(r), "path", where)
		writeErr(w, http.StatusForbidden, "USER_DISABLED", "这个 Relay 用户已被停用，请联系 Relay 的管理员")
		return principal{}, false, true
	}
	if raw := r.Header.Get(HeaderUser); raw != "" && !userHeaderMatches(raw, scope) {
		s.log.Warn("请求自报的邮箱和令牌的不一致", "user", scope, "sub", st.ID, "ip", s.clientIP(r), "path", where)
		writeErr(w, http.StatusForbidden, "USER_MISMATCH", "这个 Relay 令牌属于另一个邮箱，请换成发给本账号的令牌")
		return principal{}, false, true
	}
	return pr, commit(), true
}

// kickSub 断开用某个子令牌建立的全部连接，返回断开的条数。
func (s *Server) kickSub(id string) int {
	s.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.subConns[id]))
	for _, c := range s.subConns[id] {
		cancels = append(cancels, c)
	}
	s.mu.Unlock()
	for _, c := range cancels {
		c()
	}
	return len(cancels)
}

type issueSubtokenReq struct {
	Node       string   `json:"node"`
	Connect    []string `json:"connect"`
	TTLSeconds int64    `json:"ttlSeconds"`
	Label      string   `json:"label"`
}

// handleSubtokenIssue 是 POST /v1/subtokens。
func (s *Server) handleSubtokenIssue(w http.ResponseWriter, r *http.Request) {
	who := principalOf(r)
	if who.sub != "" {
		subForbidden(w, "子令牌不能签发子令牌")
		return
	}
	var req issueSubtokenReq
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	if err := dec.Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "BAD_REQUEST", "请求内容不是合法的 JSON")
		return
	}
	bad := func(msg string) { writeErr(w, http.StatusBadRequest, "BAD_REQUEST", msg) }
	switch {
	case !validID(req.Node):
		bad("node 不是合法的节点 ID")
		return
	case req.TTLSeconds <= 0 || req.TTLSeconds > int64(SubtokenTTL/time.Second):
		bad("ttlSeconds 要大于 0 且不超过 30 天")
		return
	case len(req.Connect) > subtokenMaxConnect:
		bad("connect 最多 8 个节点")
		return
	case utf8.RuneCountInString(req.Label) > maxSubtokenLabel || strings.ContainsAny(req.Label, "\r\n"):
		bad("label 太长或含换行")
		return
	}
	for _, c := range req.Connect {
		if !validID(c) {
			bad("connect 里有不合法的节点 ID")
			return
		}
	}
	st, token, err := s.subs.Issue(subScope(who.scope), req.Node, req.Connect, time.Duration(req.TTLSeconds)*time.Second, req.Label)
	if err != nil {
		s.log.Error("子令牌签发失败", "scope", subScope(who.scope), "err", err)
		writeErr(w, http.StatusInternalServerError, "INTERNAL", "Relay 没能保存子令牌")
		return
	}
	s.log.Info("子令牌签发", "sub", st.ID, "scope", subScope(who.scope), "node", st.Node, "connect", len(st.Connect), "expires", st.Expires)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"id": st.ID, "token": token, "expires": st.Expires})
}

// handleSubtokenDelete 是 DELETE /v1/subtokens/{id}。
func (s *Server) handleSubtokenDelete(w http.ResponseWriter, r *http.Request) {
	who := principalOf(r)
	if who.sub != "" {
		subForbidden(w, "子令牌不能删除子令牌")
		return
	}
	id := r.PathValue("id")
	if err := s.subs.Delete(subScope(who.scope), id); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeErr(w, http.StatusNotFound, "NOT_FOUND", "没有这个子令牌")
			return
		}
		s.log.Error("子令牌删除失败", "sub", id, "scope", subScope(who.scope), "err", err)
		writeErr(w, http.StatusInternalServerError, "INTERNAL", "Relay 没能保存子令牌表")
		return
	}
	closed := s.kickSub(id)
	s.log.Info("子令牌删除", "sub", id, "scope", subScope(who.scope), "closed", closed)
	w.WriteHeader(http.StatusNoContent)
}

// rotateSub 在子令牌该轮换时换一个新令牌，通过控制连接发给客户端。first 为真时是连接刚建立：
// 若这次是凭旧令牌进来的（新令牌上次没有送到或没存下），重发一个新的。返回假表示连接该关了
// （子令牌已过期或已被删除）。
func (s *Server) rotateSub(ctx context.Context, c *websocket.Conn, who principal, first bool) bool {
	var (
		token string
		st    Subtoken
		err   error
	)
	rotated := false
	if first && who.subViaPrev {
		token, st, err = s.subs.Reissue(who.sub)
		rotated = err == nil
	} else {
		token, st, rotated, err = s.subs.RotateIfDue(who.sub)
	}
	switch {
	case errors.Is(err, ErrSubtokenExpired), errors.Is(err, ErrNotFound):
		return false
	case err != nil:
		s.log.Error("子令牌轮换失败", "sub", who.sub, "err", err)
		return true // 落盘失败，下次再试；连接保持
	case !rotated:
		return true
	}
	msg, _ := json.Marshal(map[string]any{"t": "token", "id": st.ID, "token": token, "expires": st.Expires.UTC().Format(time.RFC3339)})
	if c.Write(ctx, websocket.MessageText, msg) != nil {
		return false
	}
	s.log.Info("子令牌轮换", "sub", st.ID, "scope", st.Scope, "expires", st.Expires)
	return true
}

// rotateLoop 在连接期间定期检查子令牌要不要轮换。
func (s *Server) rotateLoop(ctx context.Context, cancel context.CancelFunc, c *websocket.Conn, who principal) {
	every := s.rotateEvery
	if every <= 0 {
		every = time.Hour
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !s.rotateSub(ctx, c, who, false) {
				cancel()
				return
			}
		}
	}
}
