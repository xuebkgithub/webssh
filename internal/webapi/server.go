// Package webapi 提供 Agent 的本地 HTTP / WebSocket 接口和登录。
// 接口约定见 docs/接口与协议.md 第 3、4 节。
package webapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/session"
	"github.com/xuebkgithub/webssh/internal/sshx"
	"github.com/xuebkgithub/webssh/internal/tsnode"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/update"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// Updater 是接口层用到的更新能力。
type Updater interface {
	Info() update.Info
	// Snapshot 带上序号大于 after 的任务日志。
	Snapshot(after int) update.Info
	Start(kind string) error
	Cancel() error
}

const cookieName = "webssh_session"

// Server 是本地接口的全部状态。
type Server struct {
	Version string
	// OnListenChange 在局域网开关变化后被调用，由入口程序重新绑定监听地址。
	OnListenChange func()
	// Busy 返回 true 时本机暂不接受新的中继隧道（例如正在安装更新）。
	Busy func() bool
	// Updater 为 nil 时更新相关的接口返回"不可用"。
	Updater Updater
	// Logs 是界面读取日志的来源；为 nil 时日志接口返回空。
	Logs *logx.Store
	// SpawnSession 启动一个独立的会话进程。为 nil 时会话进程的代码在本进程里运行，
	// 会话不能在主进程重启后存活（测试和开发时如此）。
	SpawnSession func(ipc.Launch) error

	cfg      *config.Store
	rootLog  *slog.Logger
	forwards *forwardState // 本机运行的端口转发
	sessions *session.Manager
	static   fs.FS
	log      *slog.Logger // 模块 web
	authLog  *slog.Logger
	vaultLog *slog.Logger
	// vroute 是本机记着的 Relay 副本，经它访问保险库时用。
	vroute  vaultRouteState
	connLog *slog.Logger
	// relayLabels 见 relayreport.go。
	relayLabels relayLabels
	sessLog     *slog.Logger
	// filesLog 记文件操作。有 FileLogs 时写进它（files.log），否则和别的日志在一起。
	filesLog *slog.Logger
	// adoptMu 让"挑出没人管的任务交给新的文件会话"一次只做一个。
	adoptMu sync.Mutex
	// FileLogs 是文件操作日志的存储，量大，和主日志分开。用 SetFileLogs 设置。
	FileLogs *logx.Store
	// transfers 是正在经浏览器上传下载的请求数，lastTransfer 是最近一次结束的时间。
	transfers    atomic.Int32
	lastTransfer atomic.Int64
	internal     internalState
	// holdCtx 结束时，在本进程里运行的会话进程代码随之停止。
	holdCtx    context.Context
	holdCancel context.CancelFunc
	hostKeys   *pendingHostKeys
	node       *node.Manager  // 本机作为出口节点
	dialer     *tunnel.Dialer // 经出口节点拨号
	tailnet    tailnet        // 内嵌的 Tailscale 节点
	// tailAddrs 记住拨过的出口节点的 tailnet 地址，保险库锁定后仍能查询会话的路径。
	tailAddrs sync.Map
	paths     *pathCache
	caps      capsCache // 各节点允许的可选功能
	relay     relayState
	// hub 是远程客户端的入口，见 clients.go。
	hub *clientHub
	// peers 是 tailnet 设备列表的短时缓存，见 peersCached。
	peersMu sync.Mutex
	peers   map[string]tsnode.Peer
	peersAt time.Time
	diag    diagState
	// dialDirect 是直连拨号，测试里替换它来模拟“连不上”或“同一地址上是另一台主机”。
	dialDirect func(ctx context.Context, addr string, timeout time.Duration) (net.Conn, error)
	// fromThisMachine 判断请求是否来自本机的浏览器，测试里替换它来模拟局域网访问。
	fromThisMachine func(r *http.Request) bool

	mu          sync.Mutex
	vault       *vault.Vault
	webSessions map[string]time.Time // 令牌 -> 过期时间
	streams     map[*stream]struct{}
	// peerBridges 是其他 Agent 正接入着的本机会话，每次接入一条。见 peersessions.go。
	peerBridges map[*peerBridge]struct{}
	// openClaimed 记着刚替别的 Agent 建好、还在等它来接入的本机终端：会话 ID 到"它来了没有"。
	// 等待期过后这一项就拿掉。见 peerOpen。
	openClaimed  sync.Map
	loginFails   int
	loginBlocked time.Time
	lastActivity time.Time
	stop         chan struct{}
	// born 是这个主进程启动的时间。
	born time.Time
}

// New 创建接口服务。static 是编译进程序的前端文件，可为 nil。
func New(cfg *config.Store, static fs.FS, log *slog.Logger) *Server {
	s := &Server{
		cfg: cfg, static: static, rootLog: log, log: logx.Component(log, "web"),
		authLog: logx.Component(log, "auth"), vaultLog: logx.Component(log, "vault"), connLog: logx.Component(log, "connect"),
		sessLog:     logx.Component(log, "session"),
		filesLog:    logx.Component(log, "files"),
		webSessions: map[string]time.Time{}, streams: map[*stream]struct{}{}, peerBridges: map[*peerBridge]struct{}{},
		lastActivity: time.Now(), stop: make(chan struct{}), born: time.Now(),
		hostKeys: newPendingHostKeys(cfg.Path("pending-hostkeys.json")),
	}
	s.sessions = session.NewManager(func() time.Duration {
		return time.Duration(max(cfg.Get().SessionKeepMinutes, 1)) * time.Minute
	})
	s.holdCtx, s.holdCancel = context.WithCancel(context.Background())
	s.sessions.Log = s.sessLog
	s.sessions.Busy = func(id string) bool {
		s.internal.mu.Lock()
		link := s.internal.links[id]
		s.internal.mu.Unlock()
		return link != nil && link.busy.Load()
	}
	// 文件会话的打开、中断、关闭、回收也算文件操作，记进文件操作日志。
	s.sessions.LogFor = func(m session.Meta) *slog.Logger {
		if m.Kind == kindFiles {
			return s.filesLog
		}
		return nil
	}
	s.node = node.Open(cfg.Path("node.json"), logx.Component(log, "node"))
	s.node.Busy = func() bool { return s.Busy != nil && s.Busy() }
	s.node.Proxy = s.exitProxy
	s.node.Shell = func() bool { return s.cfg.Get().RemoteShell }
	s.node.Peer = s.peerHooks()
	s.node.PeerForwards = s.peerForwardHooks()
	s.node.AgentPort = func() int { return s.cfg.Get().Port }
	s.node.User = func() string { return s.cfg.Get().Email }
	s.setTailnet(tsnode.Open(cfg.Path("tailscale"), logx.Component(log, "tailscale")))
	s.dialer = &tunnel.Dialer{Transport: s.dialNode, TunnelKey: s.tunnelSigner, NodeKey: s.nodeHostKey, Log: logx.Component(log, "tunnel"),
		OnRelayClose: s.logRelayClose}
	s.dialer.NodeName = s.nodeName
	s.dialer.Locked = func() bool {
		v := s.v()
		return v == nil || !v.Status().Unlocked
	}
	s.paths = newPathCache()
	s.hub = s.newClientHub()
	s.dialDirect = sshx.DialTCP
	s.fromThisMachine = func(r *http.Request) bool { return fromAdmin(r) || fromLoopback(r) }
	s.initForwards()
	s.loadVaultRelay()
	s.openVault()
	go s.background()
	return s
}

// Start 启动需要联网的后台角色：本机加入过 Tailscale 网络就让内嵌节点上线；
// 本机若已登记为出口节点，就开始提供隧道服务。自检等一次性用途不调用它。
func (s *Server) Start() {
	go func() {
		if err := s.tailnet.Start(); err != nil {
			s.log.Error("内嵌的 Tailscale 节点无法启动", "err", err)
		}
	}()
	s.node.Start(s.Version)
	go s.relayLoop()
	s.startClients()
}

// Close 结束所有会话和后台任务。
func (s *Server) Close() {
	select {
	case <-s.stop:
		return // 已经关过
	default:
	}
	close(s.stop)
	// 会话进程里的终端不结束，只断开联系，留给下一次启动的主进程接回。
	s.sessions.Shutdown()
	s.closeInternal()
	s.holdCancel()
	s.closeForwards()
	s.stopClients()
	s.dialer.Close()
	s.node.Close()
	s.tailnet.Close()
	if v := s.v(); v != nil {
		v.Lock()
	}
}

// ActiveTunnels 返回正在使用的中继隧道数量：本机发起的，加上本机作为出口替别人服务的。
func (s *Server) ActiveTunnels() int { return s.dialer.Active() + s.node.Tunnels() }

// RestartBlocker 说明现在重启主进程会打断什么；不会打断任何东西时返回空。
// 终端会话在会话进程里，主进程重启后能接回，所以大多数时候可以直接重启。例外：
//   - 经出口节点的会话和远程终端：重启后保险库是锁着的，要用户重新登录才能接上，
//     对端只等保留时长那么久。
//   - 本机替旧版本的 Agent 直接转发的连接：它们在主进程里，重启就断。
func (s *Server) RestartBlocker() string {
	for _, i := range s.sessions.List() {
		if !i.Exited && (i.Transport != "" || i.Kind == "remote") {
			return "有经出口节点的会话，重启后要重新登录才能接上"
		}
	}
	if s.transferring() {
		return "有文件正在经浏览器上传或下载，重启会打断它"
	}
	if s.node.Forwards() > 0 {
		return "正在替别的 Agent 转发连接，重启会断开它们"
	}
	if n := s.forwards.mgr.Count(); n > 0 {
		return "有 " + strconv.Itoa(n) + " 条端口转发在运行，重启后要重新登录它们才会恢复"
	}
	return ""
}

// Sessions 返回会话管理器（供更新等模块判断是否有活动会话）。
func (s *Server) Sessions() *session.Manager { return s.sessions }

func (s *Server) openVault() {
	c := s.cfg.Get()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.vault != nil {
		s.vault.Lock()
		s.vault = nil
	}
	if !c.Configured() {
		return
	}
	host, _ := os.Hostname()
	s.vault = vault.Open(vault.Config{
		ServerURL: c.ServerURL, Email: c.Email, CachePath: s.cfg.Path("vault-cache.json"),
		DeviceID: c.DeviceID, DeviceName: "WebSSH Agent (" + host + ")",
	})
	s.applyVaultRoute(s.vault.SetRoute)
	// 每次请求时现读，设置里改了不用重启。
	s.vault.SetTuning(func() vault.Tuning {
		vs := s.cfg.Get().Vault()
		t := vault.Tuning{Connect: time.Duration(vs.ConnectSeconds) * time.Second,
			Request: time.Duration(vs.TimeoutSeconds) * time.Second, Retries: vs.Retries}
		if t.Retries == 0 {
			t.Retries = -1 // Tuning 里 0 表示用默认值，负数才是不重试
		}
		return t
	})
}

func (s *Server) v() *vault.Vault {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.vault
}

func (s *Server) touch() {
	s.mu.Lock()
	s.lastActivity = time.Now()
	s.mu.Unlock()
}

// background 负责空闲自动锁定和定时同步。
func (s *Server) background() {
	lockTick := time.NewTicker(20 * time.Second)
	// 同步和重试的间隔可以在设置里改，所以不用固定间隔的定时器：每几秒看一次到没到时间。
	syncTick := time.NewTicker(5 * time.Second)
	defer lockTick.Stop()
	defer syncTick.Stop()
	lastTry := time.Now()
	for {
		select {
		case <-s.stop:
			return
		case <-lockTick.C:
			v := s.v()
			mins := s.cfg.Get().AutoLockMinutes
			s.mu.Lock()
			idle := time.Since(s.lastActivity)
			s.mu.Unlock()
			if v != nil && mins > 0 && v.Status().Unlocked && idle > time.Duration(mins)*time.Minute {
				// 只清除密钥：浏览器会话和已开的终端保留，需要保险库的操作会要求重新输入主密码。
				v.Lock()
				s.authLog.Info("空闲超时，保险库已自动锁定", "idleMinutes", mins)
			}
		case <-syncTick.C:
			v := s.v()
			if v == nil {
				continue
			}
			st, vs := v.Status(), s.cfg.Get().Vault()
			due := time.Since(lastTry) >= time.Duration(vs.SyncMinutes)*time.Minute
			// 因为连不上而离线时不等到下一次定时同步：一次失败不该让界面只读那么久。
			// 服务器明确拒绝（两步验证、限流）的不在这里重试，免得反复撞登录接口。
			if !st.Online && st.OfflineRetry && time.Since(lastTry) >= time.Duration(vs.RetrySeconds)*time.Second {
				due = true
			}
			if st.Unlocked && due {
				ctx, cancel := context.WithTimeout(context.Background(), v.SyncBudget())
				s.syncAndFlush(ctx, v)
				cancel()
				lastTry = time.Now()
			}
		}
	}
}

// syncAndFlush 同步保险库，成功后把离线期间确认的主机公钥写回。
func (s *Server) syncAndFlush(ctx context.Context, v *vault.Vault) error {
	started := time.Now()
	wasOnline := v.Status().Online
	if err := v.Sync(ctx); err != nil {
		st := v.Status()
		attrs := []any{"err", err, "took", time.Since(started), "online", st.Online, "reason", st.OfflineReason}
		// 卡在哪一步、试过哪些地址、一共试了几次：连不上的时候靠这几项判断是哪里的问题。
		if stage := vault.Stage(err); stage != "" {
			attrs = append(attrs, "stage", stage)
		}
		if tried := vault.Tried(err); len(tried) > 0 {
			attrs = append(attrs, "tried", strings.Join(tried, ","))
		}
		var se *vault.SyncError
		if errors.As(err, &se) {
			attrs = append(attrs, "attempts", se.Attempts)
		}
		s.vaultLog.Warn("同步保险库失败", attrs...)
		return err
	}
	if !wasOnline {
		s.vaultLog.Info("保险库恢复在线", "took", time.Since(started))
	}
	s.vaultLog.Debug("保险库已同步", "took", time.Since(started))
	s.hostKeys.flush(ctx, v, s.vaultLog)
	s.reconcileNode(v)
	s.reconcileForwards()
	return nil
}

// ---- 路由 ----

// Handler 返回完整的 HTTP 处理器。
func (s *Server) Handler() http.Handler {
	return s.guard(s.routes())
}

// routes 返回不带安全检查的路由。浏览器的请求要先过 guard；命令行经内部套接字来的
// 请求由 adminHandler 校验令牌。
func (s *Server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	api := func(pattern string, auth bool, h func(http.ResponseWriter, *http.Request) error) {
		method, path, _ := strings.Cut(pattern, " ")
		mux.HandleFunc(method+" /api/v1"+path, func(w http.ResponseWriter, r *http.Request) {
			if auth && !s.authenticated(r) {
				writeError(w, r, &apiError{Status: http.StatusUnauthorized, Code: "UNAUTHORIZED", Message: "请先登录"})
				return
			}
			if err := h(w, r); err != nil {
				e := s.toAPIError(err)
				if e.Status >= http.StatusInternalServerError {
					id, _ := r.Context().Value(requestIDKey{}).(string)
					s.log.Warn("请求失败", "method", r.Method, "path", r.URL.Path, "status", e.Status, "code", e.Code, "requestId", id)
				}
				writeError(w, r, e)
			}
		})
	}
	api("GET /status", false, s.handleStatus)
	api("POST /setup", false, s.handleSetup)
	api("POST /login", false, s.handleLogin)
	api("POST /logout", false, s.handleLogout)
	api("POST /lock", true, s.handleLock)
	api("POST /sync", true, s.handleSync)
	api("GET /assets", true, s.handleListAssets)
	api("POST /assets", true, s.handleCreateAsset)
	api("PATCH /assets/{id}", true, s.handleUpdateAsset)
	api("DELETE /assets/{id}", true, s.handleDeleteAsset)
	api("GET /folders", true, s.handleListFolders)
	api("POST /folders", true, s.handleCreateFolder)
	api("PATCH /folders/{id}", true, s.handleUpdateFolder)
	api("DELETE /folders/{id}", true, s.handleDeleteFolder)
	api("GET /sessions", true, s.handleListSessions)
	api("POST /sessions", true, s.handleCreateSession)
	api("DELETE /sessions/{id}", true, s.handleCloseSession)
	api("GET /sessions/{id}/stream", true, s.handleStream)
	api("GET /terminals", true, s.handleListTerminals)
	api("POST /files", true, s.handleCreateFiles)
	api("GET /files/{id}/slots/{slot}/{op}", true, s.handleFileOp)
	api("POST /files/{id}/slots/{slot}/{op}", true, s.handleFileOp)
	api("PUT /files/{id}/slots/{slot}/{op}", true, s.handleFileOp)
	api("GET /files/{id}/jobs", true, s.handleFileJobs)
	api("POST /files/{id}/jobs", true, s.handleFileJobs)
	api("PATCH /files/{id}/jobs/{job}", true, s.handleFileJobs)
	api("DELETE /files/{id}/jobs/{job}", true, s.handleFileJobs)
	api("GET /forwards", true, s.handleListForwards)
	api("POST /forwards/{id}/start", true, s.handleStartForward)
	api("POST /forwards/{id}/stop", true, s.handleStopForward)
	api("GET /nodes/{id}/forwards", true, s.handleNodeForwards)
	api("POST /nodes/{id}/forwards/{fid}/start", true, s.handleStartNodeForward)
	api("POST /nodes/{id}/forwards/{fid}/stop", true, s.handleStopNodeForward)
	api("POST /clients", true, s.handleIssueClient)
	api("GET /clients", true, s.handleListClients)
	api("DELETE /clients/{id}", true, s.handleDeleteClient)
	api("GET /nodes", true, s.handleListNodes)
	api("POST /nodes/enroll", true, s.handleEnrollNode)
	api("DELETE /nodes/{id}", true, s.handleDeleteNode)
	api("GET /nodes/{id}/sessions", true, s.handleNodeSessions)
	api("DELETE /nodes/{id}/sessions/{sid}", true, s.handleEndNodeSession)
	api("GET /tailnet", true, s.handleGetTailnet)
	api("GET /diag", true, s.handleDiag)
	api("POST /diag/vault", true, s.handleDiagVault)
	api("POST /diag/relay", true, s.handleDiagRelay)
	api("POST /diag/ping", true, s.handleDiagPing)
	api("GET /tailnet/diag", true, s.handleTailnetDiag)
	api("POST /tailnet/ping", true, s.handleTailnetPing)
	api("GET /logs", true, s.handleGetLogs)
	api("PUT /logs/verbose", true, s.handlePutLogsVerbose)
	api("GET /logs/download", true, s.handleDownloadLogs)
	api("POST /tailnet/join", true, s.handleJoinTailnet)
	api("POST /tailnet/leave", true, s.handleLeaveTailnet)
	api("PUT /transport", true, s.handlePutTransport)
	api("GET /relay", true, s.handleGetRelay)
	api("PUT /relay", true, s.handlePutRelay)
	// Relay 管理：三个设置接口加九个转交到 Relay 管理端口的接口，见 relayadmin.go。
	(&relayAdmin{
		store:  vaultRelayAdminStore{s},
		direct: vaultRelayAdminStore{s},
		dial: func(ctx context.Context, nodeID, addr string) (net.Conn, error) {
			return dialRelayAdmin(ctx, s.node.NodeID(), nodeID, addr, s.dialer.Dial, s.dialDirect)
		},
		user:    func() string { return s.cfg.Get().Email },
		log:     s.connLog,
		timeout: relayAdminTimeout,
	}).register(api)
	api("GET /settings", true, s.handleGetSettings)
	api("PUT /settings", true, s.handlePutSettings)
	api("GET /update", true, s.handleGetUpdate)
	api("POST /update/check", true, s.handleUpdateCheck)
	api("POST /update/cancel", true, s.handleUpdateCancel)
	api("POST /update/apply", true, s.handleUpdateApply)
	api("POST /update/test", true, s.handleUpdateTest)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, &apiError{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "接口不存在"})
	})
	mux.HandleFunc("/", s.handleStatic)
	return mux
}

// guard 是所有请求都要过的安全检查：Host 白名单（防 DNS 重绑定）、Origin 一致
// （防恶意网页跨站请求）、带请求体的接口必须是 JSON。
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := make([]byte, 6)
		rand.Read(id)
		reqID := hex.EncodeToString(id)
		w.Header().Set("X-Request-Id", reqID)
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, reqID))

		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self' ws://"+r.Host+"; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")

		if !s.hostAllowed(r.Host) {
			writeError(w, r, &apiError{Status: http.StatusForbidden, Code: "FORBIDDEN_HOST", Message: "不允许的访问地址"})
			return
		}
		isAPI := strings.HasPrefix(r.URL.Path, "/api/")
		unsafe := r.Method != http.MethodGet && r.Method != http.MethodHead
		upgrade := strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
		if origin := r.Header.Get("Origin"); origin != "" || upgrade {
			u, err := url.Parse(origin)
			if err != nil || u.Host != r.Host || (u.Scheme != "http" && u.Scheme != "https") {
				writeError(w, r, &apiError{Status: http.StatusForbidden, Code: "FORBIDDEN_ORIGIN", Message: "不允许的请求来源"})
				return
			}
		}
		if site := r.Header.Get("Sec-Fetch-Site"); isAPI && site != "" && site != "same-origin" && site != "none" {
			writeError(w, r, &apiError{Status: http.StatusForbidden, Code: "FORBIDDEN_ORIGIN", Message: "不允许的请求来源"})
			return
		}
		// 上传的请求体是文件内容。它的类型不是表单能发出的那几种，跨站发不出来；
		// 上面的 Origin 和 Sec-Fetch-Site 检查对它同样有效。
		upload := isUpload(r)
		if isAPI && unsafe && r.ContentLength != 0 {
			mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if mt != "application/json" && !(upload && mt == "application/octet-stream") {
				writeError(w, r, &apiError{Status: http.StatusUnsupportedMediaType, Code: "BAD_REQUEST", Message: "请求体必须是 JSON"})
				return
			}
		}
		if isAPI {
			h.Set("Cache-Control", "no-store")
			r.Body = http.MaxBytesReader(w, r.Body, bodyLimit(r))
		}
		next.ServeHTTP(w, r)
	})
}

// bodyLimit 返回请求体的上限：一般的接口是一小段 JSON，上传的一段可以大得多。
func bodyLimit(r *http.Request) int64 {
	if isUpload(r) {
		return uploadChunkMax
	}
	return 1 << 20
}

// hostAllowed 判断请求的 Host 是否可信。只监听本机时只接受回环地址；
// 打开局域网开关后还接受任意 IP 字面量和本机主机名。域名一律拒绝，
// 因为 DNS 重绑定攻击必须借助一个域名。
func (s *Server) hostAllowed(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || s.cfg.Get().LAN
	}
	if !s.cfg.Get().LAN {
		return false
	}
	name, _ := os.Hostname()
	name = strings.ToLower(name)
	short, _, _ := strings.Cut(name, ".")
	return host == name || host == short || host == short+".local"
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if s.static == nil {
		http.Error(w, "前端文件没有编译进这个程序，请先执行 make web", http.StatusNotFound)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		path = "index.html"
	}
	if f, err := s.static.Open(path); err != nil {
		path = "index.html" // 单页应用，未知路径都交给前端
	} else {
		f.Close()
	}
	if path == "index.html" {
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeFileFS(w, r, s.static, path)
}

// ---- 错误 ----

type requestIDKey struct{}

type apiError struct {
	Status  int            `json:"-"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Extra   map[string]any `json:"-"`
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

func badRequest(msg string) *apiError {
	return &apiError{Status: http.StatusBadRequest, Code: "BAD_REQUEST", Message: msg}
}

// toAPIError 把内部错误映射成对外的错误码。说明文字可以展示，不含凭据。
func (s *Server) toAPIError(err error) *apiError {
	var ae *apiError
	var hk *sshx.HostKeyError
	var ve *vault.APIError
	var tooBig *http.MaxBytesError
	var te *tunnel.TargetError
	var certErr *tunnel.CertError
	switch {
	case errors.As(err, &ae):
		return ae
	case errors.Is(err, tunnel.ErrNotConfigured):
		return &apiError{Status: http.StatusConflict, Code: "RELAY_UNAVAILABLE", Message: "还没有配置 Relay，请先在设置的“节点与中继”里填写"}
	case errors.Is(err, tsnode.ErrNotJoined):
		return &apiError{Status: http.StatusConflict, Code: "TAILNET_NOT_JOINED", Message: "本机还没有加入 Tailscale 网络，请先在设置的“节点与中继”里加入"}
	case errors.Is(err, tunnel.ErrNodeOffline):
		return &apiError{Status: http.StatusBadGateway, Code: "NODE_OFFLINE", Message: strings.TrimPrefix(err.Error(), "tunnel: ")}
	case errors.Is(err, tunnel.ErrTunnelLost):
		return &apiError{Status: http.StatusBadGateway, Code: "NODE_OFFLINE", Message: strings.TrimPrefix(err.Error(), "tunnel: ")}
	case errors.Is(err, tunnel.ErrTunnelAuth):
		return &apiError{Status: http.StatusBadGateway, Code: "TUNNEL_AUTH_FAILED", Message: strings.TrimPrefix(err.Error(), "tunnel: ")}
	case errors.Is(err, tunnel.ErrProtoMismatch):
		return &apiError{Status: http.StatusBadGateway, Code: "PROTO_MISMATCH", Message: strings.TrimPrefix(err.Error(), "tunnel: ")}
	case errors.As(err, &certErr) && errors.Is(err, tunnel.ErrCertMismatch):
		return &apiError{Status: http.StatusBadGateway, Code: "RELAY_CERT_MISMATCH",
			Message: "Relay 证书的指纹与设置里固定的不一致，已停止连接，没有发送令牌：证书可能被换过，也可能有人在中间冒充",
			Extra:   map[string]any{"pin": certErr.Pin}}
	case errors.As(err, &certErr):
		return &apiError{Status: http.StatusBadGateway, Code: "RELAY_CERT_UNTRUSTED",
			Message: "Relay 的证书不受系统信任（多半是自签证书），没有发送令牌。请核对证书指纹后确认",
			Extra:   map[string]any{"pin": certErr.Pin}}
	case errors.Is(err, tunnel.ErrRelayUnavailable):
		return &apiError{Status: http.StatusBadGateway, Code: "RELAY_UNAVAILABLE", Message: strings.TrimPrefix(err.Error(), "tunnel: ")}
	case errors.As(err, &te):
		return &apiError{Status: http.StatusBadGateway, Code: "NETWORK_UNREACHABLE", Message: "出口节点连不上这台主机（" + te.Reason + "）"}
	case errors.Is(err, node.ErrBadConfig):
		return &apiError{Status: http.StatusConflict, Code: "VAULT_ERROR", Message: "保险库里的 webssh:config 条目内容无法解析，请在官方客户端里检查或删除它"}
	case errors.As(err, &tooBig):
		return &apiError{Status: http.StatusRequestEntityTooLarge, Code: "BAD_REQUEST", Message: "请求体过大"}
	case errors.Is(err, vault.ErrLocked):
		return &apiError{Status: http.StatusLocked, Code: "VAULT_LOCKED", Message: "保险库已锁定，请输入主密码"}
	case errors.Is(err, vault.ErrOfflineReadOnly):
		msg := "本机连不上 Vaultwarden，不能修改"
		if v := s.v(); v != nil {
			if reason := v.Status().OfflineReason; reason != "" {
				msg += "（" + reason + "）"
			}
		}
		return &apiError{Status: http.StatusConflict, Code: "VAULT_OFFLINE_READONLY", Message: msg}
	case errors.Is(err, vault.ErrConflict):
		return &apiError{Status: http.StatusConflict, Code: "VAULT_CONFLICT", Message: "这条资产已在别处被修改，已重新同步，请再试一次"}
	case errors.Is(err, vault.ErrInvalidCredentials):
		return &apiError{Status: http.StatusUnauthorized, Code: "LOGIN_FAILED", Message: "主密码不正确"}
	case errors.Is(err, vault.ErrTwoFactorRequired):
		return &apiError{Status: http.StatusUnauthorized, Code: "TWO_FACTOR_REQUIRED", Message: "请输入两步验证码"}
	case errors.Is(err, vault.ErrRateLimited):
		return &apiError{Status: http.StatusTooManyRequests, Code: "LOGIN_THROTTLED", Message: "Vaultwarden 限制了登录频率，请稍后再试"}
	case errors.Is(err, vault.ErrNoCache):
		return &apiError{Status: http.StatusServiceUnavailable, Code: "VAULT_UNREACHABLE", Message: "连不上 Vaultwarden，本机也没有可用的缓存"}
	case errors.Is(err, vault.ErrUnsupportedKDF):
		return &apiError{Status: http.StatusBadGateway, Code: "VAULT_UNSUPPORTED", Message: "账号的密钥派生设置不受支持"}
	case errors.Is(err, vault.ErrNotFound):
		return &apiError{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "资产不存在"}
	case errors.Is(err, session.ErrGone):
		return &apiError{Status: http.StatusNotFound, Code: "SESSION_GONE", Message: "会话已结束"}
	case errors.As(err, &hk):
		if hk.Mismatch {
			return &apiError{Status: http.StatusConflict, Code: "HOST_KEY_MISMATCH",
				Message: "主机公钥与保险库里记录的不一致，已停止连接，没有发送任何凭据",
				Extra:   map[string]any{"fingerprint": hk.Fingerprint}}
		}
		return &apiError{Status: http.StatusConflict, Code: "HOST_KEY_UNKNOWN", Message: "首次连接这台主机，请确认指纹",
			Extra: map[string]any{"fingerprint": hk.Fingerprint, "hostKey": hk.Key, "path": "direct"}}
	case errors.Is(err, sshx.ErrAuthFailed):
		return &apiError{Status: http.StatusBadGateway, Code: "AUTH_FAILED", Message: "用户名、密码或私钥被主机拒绝"}
	case errors.Is(err, sshx.ErrNoCredential):
		return &apiError{Status: http.StatusBadRequest, Code: "AUTH_FAILED", Message: "这条资产没有设置密码或私钥"}
	case errors.Is(err, sshx.ErrBadPrivateKey):
		return &apiError{Status: http.StatusBadRequest, Code: "AUTH_FAILED", Message: "私钥无法解析，或私钥口令不正确"}
	case errors.Is(err, sshx.ErrHandshake):
		return &apiError{Status: http.StatusBadGateway, Code: "HANDSHAKE_FAILED", Message: "SSH 握手没有完成：对方中途断开了连接，或那个端口上不是 SSH 服务。没有发送任何凭据"}
	case errors.Is(err, sshx.ErrDialTimeout):
		return &apiError{Status: http.StatusGatewayTimeout, Code: "DIAL_TIMEOUT", Message: "连接主机超时"}
	case errors.Is(err, sshx.ErrUnreachable):
		return &apiError{Status: http.StatusBadGateway, Code: "NETWORK_UNREACHABLE", Message: "主机不可达（连接被拒绝，或当前网络到不了这个地址）"}
	case errors.As(err, &ve):
		return &apiError{Status: http.StatusBadGateway, Code: "VAULT_ERROR", Message: "Vaultwarden 返回错误: " + ve.Message}
	}
	var ue *url.Error
	var be *vault.BodyError
	if errors.As(err, &ue) || errors.As(err, &be) {
		return &apiError{Status: http.StatusServiceUnavailable, Code: "VAULT_UNREACHABLE", Message: "连不上 Vaultwarden"}
	}
	s.log.Error("未归类的错误", "err", err)
	return &apiError{Status: http.StatusInternalServerError, Code: "INTERNAL", Message: "内部错误"}
}

func writeError(w http.ResponseWriter, r *http.Request, e *apiError) {
	body := map[string]any{"code": e.Code, "message": e.Message}
	for k, v := range e.Extra {
		body[k] = v
	}
	if id, ok := r.Context().Value(requestIDKey{}).(string); ok {
		body["requestId"] = id
	}
	writeJSON(w, e.Status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return err
		}
		if errors.Is(err, io.EOF) {
			return badRequest("缺少请求体")
		}
		return badRequest("请求体不是合法的 JSON")
	}
	return nil
}
