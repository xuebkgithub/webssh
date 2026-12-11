package relay

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// 中转 Agent 到 Vaultwarden 的流量，作为直连之外的备用线路。上游地址固定写在 Relay 自己的
// 配置里，Agent 不能指定，所以 Relay 不是通用代理。两种方式由上游地址的写法决定：
//
//	tcp://host:port          盲管道：把 WebSocket 和到上游的 TCP 连接对拷，Agent 在里面和
//	                         Vaultwarden 做端到端的 TLS，Relay 只见密文
//	http(s)://host[:port]    反向代理：Relay 把请求转给上游，能看到 HTTP 的内容
//
// 约定见 docs/端口转发与保险库中转方案.md 第 5 节和 docs/接口与协议.md 第 5 节。

// 中转的方式，也是 /v1/nodes 里 vault 一项的取值。
const (
	VaultOff  = ""
	VaultPipe = "pipe"
	VaultHTTP = "http"

	// HeaderToken 是反向代理那组路径上放 Relay 令牌的请求头：Authorization 要留给
	// Vaultwarden 自己的访问令牌。
	HeaderToken = "X-WebSSH-Token"

	pathVaultPipe = "/v1/vault/pipe"
	pathVaultHTTP = "/v1/vault/http"

	vaultDialTimeout = 10 * time.Second
	// 反向代理时请求体的上限。Agent 发的都是一条条目的 JSON。
	vaultBodyLimit = 4 << 20
)

type vaultUpstream struct {
	mode string
	addr string   // 盲管道：host:port
	url  *url.URL // 反向代理
}

// ParseVaultUpstream 检查上游地址的写法，返回中转的方式。空串表示不提供中转。
func ParseVaultUpstream(raw string) (mode string, err error) {
	up, err := parseVaultUpstream(raw)
	if err != nil || up == nil {
		return VaultOff, err
	}
	return up.mode, nil
}

func parseVaultUpstream(raw string) (*vaultUpstream, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	bad := fmt.Errorf("上游地址 %q 写法不对：盲管道写 tcp://host:port，反向代理写 http://host:port 或 https://host", raw)
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, bad
	}
	switch u.Scheme {
	case "tcp":
		port, err := strconv.Atoi(u.Port())
		if err != nil || port < 1 || port > 65535 || strings.Trim(u.Path, "/") != "" {
			return nil, bad
		}
		return &vaultUpstream{mode: VaultPipe, addr: u.Host}, nil
	case "http", "https":
		u.Path = strings.TrimRight(u.Path, "/")
		return &vaultUpstream{mode: VaultHTTP, url: u}, nil
	}
	return nil, bad
}

// VaultMode 返回这个 Relay 提供哪种中转。
func (s *Server) VaultMode() string {
	if s.vault == nil {
		return VaultOff
	}
	return s.vault.mode
}

// vaultAllowed 报告反向代理放不放行这个请求。只放 Agent 用到的那几个接口，
// Vaultwarden 的管理后台和其余路径一律不通。
func vaultAllowed(method, p string) bool {
	if p == "" || path.Clean(p) != p {
		return false // 带 .. 或重复斜杠的一律不要
	}
	switch p {
	case "/alive":
		return method == http.MethodGet
	case "/identity/accounts/prelogin", "/identity/connect/token":
		return method == http.MethodPost
	case "/api/sync":
		return method == http.MethodGet
	case "/api/ciphers", "/api/folders":
		return true
	}
	return strings.HasPrefix(p, "/api/ciphers/") || strings.HasPrefix(p, "/api/folders/")
}

// sourceOf 返回请求的来源地址，不带端口。
func (s *Server) sourceOf(r *http.Request) string {
	src := s.clientIP(r)
	if host, _, err := net.SplitHostPort(src); err == nil {
		return host
	}
	return src
}

// vaultSlot 占一个中转的名额，满了返回 false。
func (s *Server) vaultSlot() (release func(), ok bool) {
	if int(s.vaultActive.Add(1)) > s.cfg.VaultMaxConnections {
		s.vaultActive.Add(-1)
		return nil, false
	}
	return func() { s.vaultActive.Add(-1) }, true
}

// handleVaultPipe 是盲管道：拨固定的上游，然后把 WebSocket 的二进制帧和这条 TCP 连接对拷。
func (s *Server) handleVaultPipe(w http.ResponseWriter, r *http.Request) {
	if principalOf(r).sub != "" {
		subForbidden(w, "子令牌不能使用保险库中转")
		return
	}
	release, ok := s.vaultSlot()
	if !ok {
		writeErr(w, http.StatusTooManyRequests, "RELAY_BUSY", "保险库中转的连接数已达上限")
		return
	}
	defer release()
	done, ok := s.acquireSource(w, r)
	if !ok {
		return
	}
	defer done()

	// 先登记再拨上游：这期间用户被停用的，拨号也一并取消。
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	untrack, ok := s.track(principalOf(r), cancel)
	if !ok {
		stale(w)
		return
	}
	defer untrack()
	rec := s.addRelay(relayVault, principalOf(r), "", s.sourceOf(r), cancel)
	defer s.endRelay(rec)
	d := net.Dialer{Timeout: vaultDialTimeout, KeepAlive: 30 * time.Second}
	up, err := d.DialContext(ctx, "tcp", s.vault.addr)
	if err != nil {
		s.log.Warn("保险库中转：连不上上游", "upstream", s.vault.addr, "err", err)
		writeErr(w, http.StatusBadGateway, "VAULT_UPSTREAM_DOWN", "Relay 连不上它配置的保险库上游")
		return
	}
	defer up.Close()
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)

	// 字节数和最近有数据的时间记在这条中转的记录里。
	toUp, fromUp, last := &rec.up, &rec.down, &rec.lastActive
	last.Store(time.Now().UnixNano())
	rec.state.Store(relayActive)
	start := time.Now()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { // Agent → 上游
		defer wg.Done()
		defer cancel()
		for {
			typ, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageBinary {
				continue
			}
			last.Store(time.Now().UnixNano())
			if _, err := up.Write(data); err != nil {
				return
			}
			toUp.Add(int64(len(data)))
		}
	}()
	go func() { // 上游 → Agent
		defer wg.Done()
		defer cancel()
		buf := make([]byte, 32<<10)
		for {
			n, err := up.Read(buf)
			if n > 0 {
				last.Store(time.Now().UnixNano())
				wctx, wc := context.WithTimeout(ctx, 30*time.Second)
				werr := c.Write(wctx, websocket.MessageBinary, buf[:n])
				wc()
				if werr != nil {
					return
				}
				fromUp.Add(int64(n))
			}
			if err != nil {
				return
			}
		}
	}()
	go keepalive(ctx, cancel, c)
	go func() {
		t := time.NewTicker(min(30*time.Second, s.cfg.IdleTimeout/2))
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if time.Since(time.Unix(0, last.Load())) > s.cfg.IdleTimeout {
					cancel()
					return
				}
			}
		}
	}()
	<-ctx.Done()
	up.Close()
	c.CloseNow()
	wg.Wait()
	s.log.Info("保险库中转结束", "mode", VaultPipe, "ip", s.sourceOf(r), "seconds", int(time.Since(start).Seconds()),
		"bytes_to_vault", toUp.Load(), "bytes_from_vault", fromUp.Load())
}

// vaultGuard 校验反向代理那组路径的令牌和协议版本。令牌在 X-WebSSH-Token 里。
func (s *Server) vaultGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.authenticate(w, r, r.Header.Get(HeaderToken), pathVaultHTTP)
		if !ok || !checkProto(w, r) {
			return
		}
		if p.sub != "" {
			subForbidden(w, "子令牌不能使用保险库中转")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

// countingWriter 记下应答的状态码和字节数，日志用。
type countingWriter struct {
	http.ResponseWriter
	status int
	n      int64
}

func (c *countingWriter) WriteHeader(code int) {
	c.status = code
	c.ResponseWriter.WriteHeader(code)
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n += int64(n)
	return n, err
}

func (c *countingWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// vaultHTTPHandler 是反向代理：只放行白名单里的路径，把请求转给固定的上游。
func (s *Server) vaultHTTPHandler() http.Handler {
	up := s.vault.url
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			rest := strings.TrimPrefix(pr.In.URL.Path, pathVaultHTTP)
			pr.Out.URL.Scheme, pr.Out.URL.Host = up.Scheme, up.Host
			pr.Out.URL.Path, pr.Out.URL.RawPath = up.Path+rest, ""
			pr.Out.Host = up.Host
			// Relay 自己的请求头不带给上游；来源地址带上，不然所有 Agent 在 Vaultwarden
			// 看来是同一个地址，共用一份登录限流。
			for _, h := range []string{HeaderToken, HeaderProto, HeaderNode, HeaderUser, "X-Forwarded-For", "X-Real-Ip", "Forwarded"} {
				pr.Out.Header.Del(h)
			}
			src := s.sourceOf(pr.In)
			pr.Out.Header.Set("X-Real-IP", src)
			pr.Out.Header.Set("X-Forwarded-For", src)
		},
		// 上游不能冒充 Relay 自己的错误。
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del(HeaderError)
			return nil
		},
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: vaultDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   vaultDialTimeout,
			ResponseHeaderTimeout: 2 * time.Minute,
			MaxIdleConnsPerHost:   8,
			IdleConnTimeout:       5 * time.Minute,
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			s.log.Warn("保险库中转：上游没有应答", "upstream", up.Host, "err", err)
			writeErr(w, http.StatusBadGateway, "VAULT_UPSTREAM_DOWN", "Relay 连不上它配置的保险库上游")
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, pathVaultHTTP)
		if !vaultAllowed(r.Method, rest) {
			writeErr(w, http.StatusNotFound, "NOT_FOUND", "这个路径不在中转的范围里")
			return
		}
		release, ok := s.vaultSlot()
		if !ok {
			writeErr(w, http.StatusTooManyRequests, "RELAY_BUSY", "保险库中转的连接数已达上限")
			return
		}
		defer release()
		// 和别的连接一样登记：用户被停用、删除或换了令牌时，在途的请求也取消。
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		untrack, ok := s.track(principalOf(r), cancel)
		if !ok {
			stale(w)
			return
		}
		defer untrack()
		r = r.WithContext(ctx)
		body := &countingBody{ReadCloser: http.MaxBytesReader(w, r.Body, vaultBodyLimit)}
		r.Body = body
		start := time.Now()
		cw := &countingWriter{ResponseWriter: w, status: http.StatusOK}
		proxy.ServeHTTP(cw, r)
		sent := body.n.Load() // 在下面把剩下的请求体读掉之前取：没转发出去的不算
		io.Copy(io.Discard, r.Body)
		// 反向代理的请求不是长连接，不进中转列表，字节数直接计入所属用户的累计。
		// Relay 自己答的错误（上游连不上）什么也没转发，不计。
		if cw.Header().Get(HeaderError) == "" {
			s.addTraffic(principalOf(r), sent, cw.n)
		}
		s.log.Info("保险库中转", "mode", VaultHTTP, "ip", s.sourceOf(r), "method", r.Method, "path", rest, "status", cw.status,
			"ms", time.Since(start).Milliseconds(), "bytes", cw.n)
	})
}
