package webapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/update"
	"github.com/xuebkgithub/webssh/internal/vault"
)

const webSessionTTL = 7 * 24 * time.Hour

func (s *Server) authenticated(r *http.Request) bool {
	if fromAdmin(r) {
		return true
	}
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.webSessions[c.Value]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(s.webSessions, c.Value)
		return false
	}
	return true
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) error {
	c := s.cfg.Get()
	out := map[string]any{
		"configured": c.Configured(), "version": s.Version, "authenticated": s.authenticated(r),
		"unlocked": false, "online": false, "lan": c.LAN,
	}
	if v := s.v(); v != nil {
		st := v.Status()
		out["unlocked"], out["online"] = st.Unlocked, st.Online
		if out["authenticated"] == true {
			out["email"], out["serverUrl"] = c.Email, c.ServerURL
			if !st.Online && st.OfflineReason != "" {
				out["offlineReason"] = st.OfflineReason
			}
			out["sessions"] = s.sessions.Active()
			out["forwards"] = s.forwards.mgr.Count()
			out["vaultVia"] = st.Via
			out["localShell"] = s.localShellAllowed(r)
			out["relay"] = s.relaySummary()
			if s.Updater != nil {
				out["update"] = s.Updater.Info()
			}
			if !st.LastSync.IsZero() {
				out["lastSync"] = st.LastSync
			}
			if st.LastSyncTook > 0 {
				out["lastSyncMs"] = st.LastSyncTook.Milliseconds()
			}
		}
	}
	s.mu.Lock()
	if wait := time.Until(s.loginBlocked); wait > 0 {
		out["loginRetryAfter"] = int(wait.Seconds()) + 1
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
	return nil
}

// handleSetup 首次配置 Vaultwarden 地址和账号邮箱。已配置后需要登录才能改，
// 改了之后保险库重新锁定。
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) error {
	if s.cfg.Get().Configured() && !s.authenticated(r) {
		return &apiError{Status: http.StatusUnauthorized, Code: "UNAUTHORIZED", Message: "已完成配置，修改前请先登录"}
	}
	var in struct {
		ServerURL string `json:"serverUrl"`
		Email     string `json:"email"`
		// 直连不上 Vaultwarden 的机器，首次配置时可以给出 Relay 的地址和令牌，经它中转。
		RelayURL     string            `json:"relayUrl"`
		RelayToken   string            `json:"relayToken"`
		RelayHeaders map[string]string `json:"relayHeaders"`
	}
	if err := readJSON(r, &in); err != nil {
		return err
	}
	in.ServerURL = strings.TrimRight(strings.TrimSpace(in.ServerURL), "/")
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	u, err := url.Parse(in.ServerURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return badRequest("Vaultwarden 地址应以 https:// 开头")
	}
	if !strings.Contains(in.Email, "@") {
		return badRequest("邮箱格式不正确")
	}
	// 先确认这个地址确实是 Vaultwarden，并且账号的 KDF 设置受支持。
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	probe := vault.NewClient(in.ServerURL, "", "")
	manual := vault.RelayRoute{URL: strings.TrimRight(strings.TrimSpace(in.RelayURL), "/"), Token: strings.TrimSpace(in.RelayToken), Headers: in.RelayHeaders, User: in.Email}
	if manual.URL != "" || manual.Token != "" {
		if ru, err := url.Parse(manual.URL); err != nil || (ru.Scheme != "https" && ru.Scheme != "http") || ru.Host == "" || manual.Token == "" {
			return badRequest("经 Relay 连接要同时填 Relay 的地址（https:// 开头）和令牌")
		}
		probe.SetRoute(s.vaultRouteMode, func() (vault.RelayRoute, bool) { return manual, true }, nil)
		// 先单独问一下 Relay，地址或令牌不对、它没开中转，都能给出明确的说法。
		if _, err := probe.RelayKind(ctx); err != nil {
			var re *vault.RelayError
			msg := "连不上 Relay，请检查地址"
			if errors.As(err, &re) {
				msg = re.Message
				if re.Code == "UNAUTHORIZED" {
					msg = "Relay 令牌不正确"
				}
			}
			return &apiError{Status: http.StatusBadGateway, Code: "VAULT_RELAY_FAILED", Message: msg}
		}
	} else {
		s.applyVaultRoute(probe.SetRoute)
	}
	if _, err := probe.Prelogin(ctx, in.Email); err != nil {
		e := s.toAPIError(err)
		if e.Code == "INTERNAL" || e.Code == "VAULT_ERROR" {
			e = &apiError{Status: http.StatusBadGateway, Code: "VAULT_UNREACHABLE", Message: "这个地址没有按 Vaultwarden 的方式响应"}
		}
		return e
	}
	if err := s.cfg.Update(func(c *config.Config) error {
		c.ServerURL, c.Email = in.ServerURL, in.Email
		return nil
	}); err != nil {
		return err
	}
	if manual.Configured() {
		if err := s.setVaultRelay(manual, relayFromManual); err != nil {
			return err
		}
	}
	s.dropAllWebSessions()
	s.openVault()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "via": probe.Via()})
	return nil
}

// handleLogin 校验主密码。保险库未解锁时登录即解锁；已解锁时仍要校验主密码
// 才下发会话。失败按次数指数退避。
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) error {
	v := s.v()
	if v == nil {
		return badRequest("尚未配置 Vaultwarden 地址")
	}
	var in struct {
		Password string `json:"password"`
		TOTP     string `json:"totp"`
	}
	if err := readJSON(r, &in); err != nil {
		return err
	}
	if in.Password == "" {
		return badRequest("请输入主密码")
	}
	s.mu.Lock()
	if wait := time.Until(s.loginBlocked); wait > 0 {
		s.mu.Unlock()
		secs := int(wait.Seconds()) + 1
		return &apiError{Status: http.StatusTooManyRequests, Code: "LOGIN_THROTTLED",
			Message: "尝试过于频繁，请稍后再试", Extra: map[string]any{"retryAfter": secs}}
	}
	// 校验期间先占住，避免并发请求绕过退避。
	s.loginBlocked = time.Now().Add(30 * time.Second)
	s.mu.Unlock()

	var err error
	wasUnlocked := v.Status().Unlocked
	if wasUnlocked {
		err = v.VerifyPassword(in.Password)
	} else {
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		_, err = v.Unlock(ctx, in.Password, strings.TrimSpace(in.TOTP))
		cancel()
		// 登录成功但同步失败时保险库已解锁（用的是缓存），不算登录失败。
		if err != nil && v.Status().Unlocked {
			s.vaultLog.Warn("解锁成功，但同步失败，使用本地缓存", "err", err)
			err = nil
		}
	}

	s.mu.Lock()
	if err != nil {
		e := s.toAPIError(err)
		if e.Code == "LOGIN_FAILED" {
			s.loginFails++
			wait := time.Second << min(s.loginFails-1, 9)
			s.loginBlocked = time.Now().Add(min(wait, 5*time.Minute))
			e.Extra = map[string]any{"retryAfter": int(min(wait, 5*time.Minute).Seconds())}
		} else {
			s.loginBlocked = time.Time{}
		}
		fails := s.loginFails
		s.mu.Unlock()
		s.authLog.Warn("登录失败", "from", r.RemoteAddr, "code", e.Code, "consecutiveFails", fails)
		return e
	}
	s.loginFails, s.loginBlocked = 0, time.Time{}
	tok := make([]byte, 32)
	rand.Read(tok)
	token := hex.EncodeToString(tok)
	s.webSessions[token] = time.Now().Add(webSessionTTL)
	s.lastActivity = time.Now()
	s.mu.Unlock()

	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: int(webSessionTTL.Seconds())})
	// 解锁后把离线期间确认的主机公钥写回。
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if v.Status().Online {
			s.hostKeys.flush(ctx, v, s.vaultLog)
		}
		s.reconcileNode(v)
		s.refreshRelay(ctx)
		if !wasUnlocked {
			// 新的一次解锁：之前手动停掉的自动转发重新算数。
			s.forwards.mu.Lock()
			s.forwards.stopped = map[string]bool{}
			s.forwards.mu.Unlock()
		}
		s.reconcileForwards()
	}()
	st := v.Status()
	if st.Online {
		s.authLog.Info("登录成功", "from", r.RemoteAddr, "online", true)
	} else {
		s.authLog.Warn("登录成功，但保险库是离线只读", "from", r.RemoteAddr, "online", false, "reason", st.OfflineReason)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "online": st.Online})
	return nil
}

func clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: -1})
}

// handleLogout 只结束当前浏览器的会话。
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) error {
	if c, err := r.Cookie(cookieName); err == nil {
		s.mu.Lock()
		delete(s.webSessions, c.Value)
		for st := range s.streams {
			if st.token == c.Value {
				st.cancel()
			}
		}
		s.mu.Unlock()
	}
	clearCookie(w)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	return nil
}

// handleLock 清除内存密钥，所有浏览器会话失效，SSH 会话保留。
func (s *Server) handleLock(w http.ResponseWriter, r *http.Request) error {
	if v := s.v(); v != nil {
		v.Lock()
	}
	s.authLog.Info("保险库已手动锁定", "from", r.RemoteAddr)
	s.dropAllWebSessions()
	clearCookie(w)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	return nil
}

func (s *Server) dropAllWebSessions() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.webSessions = map[string]time.Time{}
	for st := range s.streams {
		st.cancel()
	}
}

func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) error {
	v := s.v()
	if v == nil {
		return vault.ErrLocked
	}
	s.touch()
	ctx, cancel := context.WithTimeout(r.Context(), v.SyncBudget())
	defer cancel()
	if err := s.syncAndFlush(ctx, v); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "lastSync": v.Status().LastSync})
	return nil
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) error {
	c := s.cfg.Get()
	vs := c.Vault()
	writeJSON(w, http.StatusOK, map[string]any{
		"lan": c.LAN, "port": c.Port, "autoLockMinutes": c.AutoLockMinutes,
		"sessionKeepMinutes": c.SessionKeepMinutes, "autoUpdate": c.AutoUpdate,
		"serverUrl": c.ServerURL, "email": c.Email, "dataDir": s.cfg.Dir(),
		"localShell": c.LocalShell, "localShellLan": c.LocalShellLAN, "remoteShell": c.RemoteShell, "peerSessions": !c.NoPeerSessions, "peerForwards": !c.NoPeerForwards,
		"vaultConnectSeconds": vs.ConnectSeconds, "vaultTimeoutSeconds": vs.TimeoutSeconds, "vaultRetries": vs.Retries,
		"vaultSyncMinutes": vs.SyncMinutes, "vaultRetrySeconds": vs.RetrySeconds,
		// 线路的设置，以及此刻实际走的线路、本机知不知道 Relay 的地址。
		"vaultRoute": s.vaultRouteMode(), "vaultRouteInfo": s.vaultRouteView(),
		// 更新的下载方式。代理地址里的密码不外传。
		"clientListen": c.ClientListen,
		"updateUrl":    c.UpdateURL, "updateMirrors": append([]string{}, c.UpdateMirrors...), "updateProxy": update.RedactProxy(c.UpdateProxy),
		// 本机终端的开关只能在这台机器自己的浏览器里改。
		"localShellEditable": s.fromThisMachine(r),
		// 本机在局域网里的地址，界面用它拼出别的设备该打开的网址。
		"lanAddrs": lanAddrs(),
	})
	return nil
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		LAN                *bool `json:"lan"`
		Port               *int  `json:"port"`
		AutoLockMinutes    *int  `json:"autoLockMinutes"`
		SessionKeepMinutes *int  `json:"sessionKeepMinutes"`
		AutoUpdate         *bool `json:"autoUpdate"`
		LocalShell         *bool `json:"localShell"`
		LocalShellLAN      *bool `json:"localShellLan"`
		RemoteShell        *bool `json:"remoteShell"`
		// PeerSessions 为真表示允许其他 Agent 查看和接入本机的终端会话。
		PeerSessions *bool `json:"peerSessions"`
		// PeerForwards 为真表示允许其他 Agent 查看和启停本机的端口转发。
		PeerForwards *bool `json:"peerForwards"`

		VaultConnectSeconds *int `json:"vaultConnectSeconds"`
		VaultTimeoutSeconds *int `json:"vaultTimeoutSeconds"`
		VaultRetries        *int `json:"vaultRetries"`
		VaultSyncMinutes    *int `json:"vaultSyncMinutes"`
		VaultRetrySeconds   *int `json:"vaultRetrySeconds"`
		// VaultRoute 是线路的设置：auto、direct 或 relay。
		VaultRoute *string `json:"vaultRoute"`

		// ClientListen 是远程客户端直连入口的监听地址，空表示关闭。
		ClientListen *string `json:"clientListen"`

		UpdateURL     *string   `json:"updateUrl"`
		UpdateMirrors *[]string `json:"updateMirrors"`
		UpdateProxy   *string   `json:"updateProxy"`
	}
	if err := readJSON(r, &in); err != nil {
		return err
	}
	before := s.cfg.Get()
	if (in.LocalShell != nil && *in.LocalShell != before.LocalShell) || (in.LocalShellLAN != nil && *in.LocalShellLAN != before.LocalShellLAN) ||
		(in.RemoteShell != nil && *in.RemoteShell != before.RemoteShell) ||
		(in.PeerSessions != nil && *in.PeerSessions == before.NoPeerSessions) ||
		(in.PeerForwards != nil && *in.PeerForwards == before.NoPeerForwards) ||
		(in.ClientListen != nil && strings.TrimSpace(*in.ClientListen) != before.ClientListen) {
		// 否则局域网里拿到主密码的人可以自己把本机的 shell 打开。
		if !s.fromThisMachine(r) {
			return &apiError{Status: http.StatusForbidden, Code: "LOCAL_ONLY", Message: "本机终端、远程终端、会话接入、转发管理和客户端直连入口的开关只能在这台机器自己的浏览器里修改"}
		}
	}
	err := s.cfg.Update(func(c *config.Config) error {
		if in.LAN != nil {
			c.LAN = *in.LAN
		}
		if in.Port != nil {
			if *in.Port < 1024 || *in.Port > 65535 {
				return badRequest("端口应在 1024 到 65535 之间")
			}
			c.Port = *in.Port
		}
		if in.AutoLockMinutes != nil {
			if *in.AutoLockMinutes < 0 || *in.AutoLockMinutes > 24*60 {
				return badRequest("自动锁定时长应在 0 到 1440 分钟之间")
			}
			c.AutoLockMinutes = *in.AutoLockMinutes
		}
		if in.SessionKeepMinutes != nil {
			if *in.SessionKeepMinutes < 1 || *in.SessionKeepMinutes > 7*24*60 {
				return badRequest("会话保留时长应在 1 到 10080 分钟之间")
			}
			c.SessionKeepMinutes = *in.SessionKeepMinutes
		}
		if in.AutoUpdate != nil {
			c.AutoUpdate = *in.AutoUpdate
		}
		if in.LocalShell != nil {
			c.LocalShell = *in.LocalShell
		}
		if in.LocalShellLAN != nil {
			c.LocalShellLAN = *in.LocalShellLAN
		}
		if in.RemoteShell != nil {
			c.RemoteShell = *in.RemoteShell
		}
		if in.PeerSessions != nil {
			c.NoPeerSessions = !*in.PeerSessions
		}
		if in.PeerForwards != nil {
			c.NoPeerForwards = !*in.PeerForwards
		}
		if in.VaultRoute != nil {
			if !vault.ValidRoute(*in.VaultRoute) {
				return badRequest("线路应为 auto、direct 或 relay")
			}
			c.VaultRoute = *in.VaultRoute
		}
		lim := config.VaultLimits
		for _, f := range []struct {
			in   *int
			lim  [2]int
			name string
			set  func(int)
		}{
			{in.VaultConnectSeconds, lim.Connect, "连接超时（秒）", func(v int) { c.VaultConnectSeconds = v }},
			{in.VaultTimeoutSeconds, lim.Timeout, "请求超时（秒）", func(v int) { c.VaultTimeoutSeconds = v }},
			{in.VaultRetries, lim.Retries, "重试次数", func(v int) { c.VaultRetries = &v }},
			{in.VaultSyncMinutes, lim.Sync, "同步间隔（分钟）", func(v int) { c.VaultSyncMinutes = v }},
			{in.VaultRetrySeconds, lim.Retry, "离线重试间隔（秒）", func(v int) { c.VaultRetrySeconds = v }},
		} {
			if f.in == nil {
				continue
			}
			if *f.in < f.lim[0] || *f.in > f.lim[1] {
				return badRequest(fmt.Sprintf("%s应在 %d 到 %d 之间", f.name, f.lim[0], f.lim[1]))
			}
			f.set(*f.in)
		}
		if in.ClientListen != nil {
			v := strings.TrimSpace(*in.ClientListen)
			if v != "" {
				if err := validListenAddr(v); err != nil {
					return badRequest(err.Error())
				}
			}
			c.ClientListen = v
		}
		if in.UpdateURL != nil {
			v := strings.TrimRight(strings.TrimSpace(*in.UpdateURL), "/")
			if u, err := url.Parse(v); v != "" && (err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http")) {
				return badRequest("更新源要写成 https://… 的地址，留空用默认的 GitHub Releases")
			}
			c.UpdateURL = v
		}
		if in.UpdateMirrors != nil {
			if len(*in.UpdateMirrors) > 8 {
				return badRequest("加速前缀最多 8 个")
			}
			var list []string
			for _, m := range *in.UpdateMirrors {
				if strings.TrimSpace(m) == "" {
					continue
				}
				norm, err := update.NormalizeMirror(m)
				if err != nil {
					return badRequest(err.Error())
				}
				if !slices.Contains(list, norm) {
					list = append(list, norm)
				}
			}
			c.UpdateMirrors = list
		}
		// 界面拿到的是打过码的地址，原样交回来表示没改。
		if in.UpdateProxy != nil && *in.UpdateProxy != update.RedactProxy(c.UpdateProxy) {
			p, err := update.NormalizeProxy(*in.UpdateProxy)
			if err != nil {
				return badRequest(err.Error())
			}
			c.UpdateProxy = p
		}
		return nil
	})
	if err != nil {
		return err
	}
	after := s.cfg.Get()
	if before.LocalShell != after.LocalShell || before.LocalShellLAN != after.LocalShellLAN {
		s.authLog.Info("本机终端的开关已修改", "localShell", after.LocalShell, "lan", after.LocalShellLAN)
	}
	if before.RemoteShell != after.RemoteShell {
		s.authLog.Warn("“允许其他 Agent 打开本机终端和文件”已修改", "remoteShell", after.RemoteShell)
		if !after.RemoteShell {
			s.closeRemoteShells()
			// 本机终端的会话对其他 Agent 不再可见：已经接入着的也断开。
			s.closePeerBridges(true)
		}
	}
	if before.ClientListen != after.ClientListen {
		s.authLog.Warn("远程客户端的直连入口已修改", "listen", after.ClientListen)
		if err := s.syncClientListen(); err != nil {
			s.authLog.Warn("远程客户端的直连入口没有打开", "err", err)
		}
	}
	if before.NoPeerSessions != after.NoPeerSessions {
		s.authLog.Warn("“允许其他 Agent 查看和接入本机的终端会话”已修改", "peerSessions", !after.NoPeerSessions)
		if after.NoPeerSessions {
			s.closePeerBridges(false)
		}
	}
	if before.NoPeerForwards != after.NoPeerForwards {
		// 正在运行的转发不受影响：这个开关只管其他 Agent 能不能看、能不能启停。
		s.authLog.Warn("“允许其他 Agent 查看和启停本机的端口转发”已修改", "peerForwards", !after.NoPeerForwards)
	}
	if before.LocalShell && !after.LocalShell {
		// 关掉开关：已经开着的本机终端一并结束。
		// 其他 Agent 打开的不在此列：它们归"允许其他 Agent 打开本机终端"管，和这个开关无关。
		// 这个开关关掉之后，本机的浏览器看不到它们，也不能再附着；此刻已经附着着的数据流
		// 没有被断开。
		for _, info := range s.sessions.List() {
			if info.Path == pathLocal && info.Opener == "" {
				s.sessions.Close(info.ID)
			}
		}
		// 别的文件会话里正从本机磁盘读的任务也停下。
		s.dropLocalPeers()
	}
	if err := s.handleGetSettings(w, r); err != nil {
		return err
	}
	if (before.LAN != after.LAN || before.Port != after.Port) && s.OnListenChange != nil {
		// 等响应发完再换监听地址。
		go func() {
			time.Sleep(200 * time.Millisecond)
			s.OnListenChange()
		}()
	}
	return nil
}

// lanAddrs 返回本机各网卡上的 IPv4 地址（不含回环和链路本地地址）。
func lanAddrs() []string {
	out := []string{}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return out
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipn.IP.To4()
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			continue
		}
		out = append(out, ip.String())
	}
	return out
}
