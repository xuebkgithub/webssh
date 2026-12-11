// webssh-relay 是中继：让两台都只能出站的 Agent 互相连上。它只转发密文，不保存 Agent 的
// 任何凭据，也看不到隧道里的内容。多人共用时它有一张用户表（邮箱和令牌的哈希）。
//
//	webssh-relay [-data 目录]    运行
//	webssh-relay healthcheck     探测本机服务，供容器健康检查用
//	webssh-relay status          在线节点、连接数、各来源的占用（见 admin.go）
//	webssh-relay token show      查看令牌
//	webssh-relay token rotate    更换令牌，立即生效
//	webssh-relay user ...        管理用户：每个用户一个邮箱和一个令牌（见 admin.go）
//	webssh-relay config check    检查配置，列出生效的值和来源
//	webssh-relay cert generate   生成中继端口用的自签证书；cert show 显示证书和指纹（见 cert.go）
//	webssh-relay install         装成 systemd 系统服务，可以带配置项（见 service.go）
//	webssh-relay install-info    这台机器上的安装记录（见 record.go）
//	webssh-relay update          更新到最新版本（见 update.go）
//	webssh-relay uninstall       移除系统服务
//	webssh-relay -version        显示版本
//
// 配置在 <数据目录>/relay.toml，环境变量 WEBSSH_RELAY_* 优先。
package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/update"
)

var version = "dev"

type settings struct {
	Listen         string
	Token          string
	MaxConnections int
	MaxPerSource   int
	IdleMinutes    int
	TrustedProxy   bool
	CheckUpdate    bool
	// 检查新版本时用的加速前缀（逗号分隔，按顺序尝试，都不行再直连）和代理。
	UpdateMirrors []string
	UpdateProxy   string
	// 替 Agent 中转到 Vaultwarden 的流量：上游地址（空表示不提供）和并发上限。
	VaultUpstream       string
	VaultMaxConnections int
	// 还接不接受共享令牌（Token）。关掉后只认用户表里的令牌。
	SharedToken bool
	// 管理端口的监听地址（空表示不开）和管理令牌。
	AdminListen string
	AdminToken  string
	// 中继端口的 /admin/ 下也提供管理接口。管理令牌要更长，见 validate。
	AdminOnRelayPort bool
	// 中继端口的证书和私钥文件。两项都有时中继端口只接受 TLS，都没有时是明文。
	TLSCert string
	TLSKey  string
}

// validate 检查各项之间的关系。单项的写法由 apply 查。
func (s *settings) validate() error {
	if len(s.Token) < 16 {
		return errors.New("令牌太短，至少 16 个字符")
	}
	if (s.TLSCert == "") != (s.TLSKey == "") {
		return errors.New("tls_cert 和 tls_key 要同时配置（证书和私钥文件），只写一项不行")
	}
	if s.AdminOnRelayPort {
		// 中继端口可能对公网开放：令牌要经得起暴力尝试（另有认证失败的限流）。
		if len(s.AdminToken) < 32 {
			return errors.New("打开了中继端口上的管理接口（admin_on_relay_port），管理令牌 admin_token 至少 32 个字符，例如用 openssl rand -base64 32 生成")
		}
		if s.AdminToken == s.Token {
			return errors.New("管理令牌 admin_token 和令牌 token 不能相同：不然拿到中继令牌的人都能做管理操作")
		}
	}
	if s.AdminListen != "" {
		if len(s.AdminToken) < 16 {
			return errors.New("开了管理端口（admin_listen），管理令牌 admin_token 至少 16 个字符")
		}
		if s.AdminToken == s.Token {
			return errors.New("管理令牌 admin_token 和令牌 token 不能相同：不然拿到中继令牌的人都能做管理操作")
		}
	}
	return nil
}

func defaults() settings {
	return settings{Listen: "127.0.0.1:8080", MaxConnections: 64, IdleMinutes: 10, CheckUpdate: true, VaultMaxConnections: 16, SharedToken: true}
}

// apply 设置一项配置。relay.toml 只用到 "键 = 值" 这一种写法。
func (s *settings) apply(key, val string) error {
	val = unquote(val)
	var err error
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "listen":
		if err := checkListen(val); err != nil {
			return fmt.Errorf("配置项 %s 的值 %q 无效，应是 地址:端口，例如 0.0.0.0:8080: %w", key, val, err)
		}
		s.Listen = val
	case "token":
		s.Token = val
	case "shared_token":
		s.SharedToken, err = strconv.ParseBool(val)
	case "admin_listen":
		if val != "" {
			if err := checkListen(val); err != nil {
				return fmt.Errorf("配置项 %s 的值 %q 无效，应是 地址:端口，例如 127.0.0.1:8081: %w", key, val, err)
			}
		}
		s.AdminListen = val
	case "admin_token":
		s.AdminToken = val
	case "admin_on_relay_port":
		s.AdminOnRelayPort, err = strconv.ParseBool(val)
	case "tls_cert":
		s.TLSCert = val
	case "tls_key":
		s.TLSKey = val
	case "max_connections":
		s.MaxConnections, err = strconv.Atoi(val)
	case "max_connections_per_source":
		s.MaxPerSource, err = strconv.Atoi(val)
	case "idle_minutes":
		s.IdleMinutes, err = strconv.Atoi(val)
	case "trusted_proxy":
		s.TrustedProxy, err = strconv.ParseBool(val)
	case "check_update":
		s.CheckUpdate, err = strconv.ParseBool(val)
	case "update_mirrors":
		s.UpdateMirrors = nil
		for _, m := range strings.Split(val, ",") {
			if m = strings.TrimSpace(m); m == "" {
				continue
			}
			var norm string
			if norm, err = update.NormalizeMirror(m); err != nil {
				return fmt.Errorf("配置项 %s: %w", key, err)
			}
			s.UpdateMirrors = append(s.UpdateMirrors, norm)
		}
	case "update_proxy":
		if s.UpdateProxy, err = update.NormalizeProxy(val); err != nil {
			return fmt.Errorf("配置项 %s: %w", key, err)
		}
	case "vault_upstream":
		if _, err := relay.ParseVaultUpstream(val); err != nil {
			return fmt.Errorf("配置项 %s: %w", key, err)
		}
		s.VaultUpstream = val
	case "vault_max_connections":
		s.VaultMaxConnections, err = strconv.Atoi(val)
	default:
		return fmt.Errorf("不认识的配置项 %q", key)
	}
	if err != nil {
		return fmt.Errorf("配置项 %s 的值 %q 无效", key, val)
	}
	return nil
}

func newToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// settingKeys 是全部配置项，按显示顺序。
var settingKeys = []string{"listen", "token", "shared_token", "max_connections", "max_connections_per_source", "idle_minutes", "trusted_proxy", "check_update", "update_mirrors", "update_proxy", "vault_upstream", "vault_max_connections", "admin_listen", "admin_token", "admin_on_relay_port", "tls_cert", "tls_key"}

// 配置项的来源。
const (
	srcDefault = "默认值"
	srcFile    = "relay.toml"
	srcEnv     = "环境变量"
)

// load 读取配置：默认值 → relay.toml → 环境变量。没有配置文件时生成令牌并写一份。
func load(dataDir string) (s settings, created bool, err error) {
	s, _, created, err = loadFrom(dataDir, true)
	return s, created, err
}

// loadFrom 是 load 的完整形式：另外返回每一项的来源。create 为假时不生成配置文件
// （管理命令用，它们不该改动数据目录）。
func loadFrom(dataDir string, create bool) (s settings, src map[string]string, created bool, err error) {
	s = defaults()
	src = map[string]string{}
	for _, k := range settingKeys {
		src[k] = srcDefault
	}
	path := filepath.Join(dataDir, "relay.toml")
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := parseConfig(string(b), path, &s, src); err != nil {
			return s, src, false, err
		}
	case errors.Is(err, os.ErrNotExist):
		if create && os.Getenv("WEBSSH_RELAY_TOKEN") == "" {
			token := newToken()
			if err := os.MkdirAll(dataDir, 0o700); err != nil {
				return s, src, false, err
			}
			body := initialConfig(token)
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				return s, src, false, err
			}
			if err := parseConfig(body, path, &s, src); err != nil {
				return s, src, false, err
			}
			created = true
		}
	default:
		return s, src, false, err
	}
	for _, k := range settingKeys {
		if v, ok := os.LookupEnv("WEBSSH_RELAY_" + strings.ToUpper(k)); ok && v != "" {
			if err := s.apply(k, v); err != nil {
				return s, src, false, fmt.Errorf("环境变量 WEBSSH_RELAY_%s: %w", strings.ToUpper(k), err)
			}
			src[k] = srcEnv
		}
	}
	if s.Token == "" {
		return s, src, false, errors.New("没有令牌：" + path + " 不存在，也没有设置 WEBSSH_RELAY_TOKEN")
	}
	if err := s.validate(); err != nil {
		return s, src, false, err
	}
	return s, src, created, nil
}

// splitListen 拆开监听地址。
func splitListen(listen string) (host, port string, err error) {
	return net.SplitHostPort(listen)
}

// probeAddr 是探测本机服务时该连的地址：监听所有网卡时连 127.0.0.1，否则连它监听的那个。
func probeAddr(listen string) (string, error) {
	host, port, err := splitListen(listen)
	if err != nil {
		return "", err
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), nil
}

// healthcheck 探测本机的中继端口。useTLS 时用 https，并且不校验证书：探的是本机自己的
// 端口，只看 /healthz 是否应答，不带任何令牌；自签证书的主机名常常对不上 127.0.0.1。
func healthcheck(listen string, useTLS bool) error {
	addr, err := probeAddr(listen)
	if err != nil {
		return err
	}
	c := http.Client{Timeout: 3 * time.Second}
	scheme := "http://"
	if useTLS {
		scheme = "https://"
		// 每次新建，用完不留连接（update 之后会循环探测）。
		c.Transport = &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // 见上面的说明
	}
	resp, err := c.Get(scheme + addr + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func main() {
	args := os.Args[1:]
	sub := ""
	if len(args) > 0 {
		switch args[0] {
		case "status", "token", "user", "config", "help":
			os.Exit(runCLI(args[0], args[1:]))
		case "install", "uninstall", "install-info":
			os.Exit(runService(args[0], args[1:]))
		case "update":
			os.Exit(runUpdate(args[1:]))
		case "cert":
			os.Exit(runCert(args[1:], os.Stdout, os.Stderr))
		case "healthcheck":
			sub, args = args[0], args[1:]
		}
	}
	fs := flag.NewFlagSet("webssh-relay", flag.ExitOnError)
	fs.Usage = func() { printHelp(os.Stderr) }
	dataDir := fs.String("data", defaultDataDir(), "数据目录，里面放 relay.toml")
	showVersion := fs.Bool("version", false, "显示版本后退出")
	fs.Parse(args)
	if *showVersion {
		fmt.Println(version)
		return
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if sub == "healthcheck" {
		listen := cmp(os.Getenv("WEBSSH_RELAY_LISTEN"), defaults().Listen)
		useTLS := os.Getenv("WEBSSH_RELAY_TLS_CERT") != ""
		// 不用 load：健康检查不该在数据目录里生成配置文件。
		if s, _, _, err := loadFrom(*dataDir, false); err == nil {
			listen, useTLS = s.Listen, s.TLSCert != ""
		}
		if err := healthcheck(listen, useTLS); err != nil {
			fmt.Fprintln(os.Stderr, "unhealthy:", err)
			os.Exit(1)
		}
		return
	}

	s, created, err := load(*dataDir)
	if err != nil {
		log.Error("读取配置失败", "err", err)
		os.Exit(1)
	}
	if created {
		// 只在生成时打印这一次。
		log.Info("首次启动，已生成令牌并写入 relay.toml。把它填到 Agent 的 Relay 设置里", "token", s.Token)
	}
	tlsCfg, err := tlsSetup(*dataDir, s, log, time.Now())
	if err != nil {
		log.Error("中继端口的证书有问题，没有启动", "err", err)
		os.Exit(1)
	}
	srv, err := newServer(*dataDir, s, log)
	if err != nil {
		log.Error("启动失败", "err", err)
		os.Exit(1)
	}
	srv.Version = version
	var latest atomic.Value
	srv.Latest = func() string { v, _ := latest.Load().(string); return v }

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if s.CheckUpdate && update.IsRelease(version) {
		go func() {
			t := time.NewTicker(6 * time.Hour)
			defer t.Stop()
			for {
				cctx, cancel := context.WithTimeout(ctx, time.Minute)
				v, err := update.LatestVersion(cctx, os.Getenv("WEBSSH_RELAY_UPDATE_URL"), "webssh-relay/"+version,
					update.Net{Mirrors: s.UpdateMirrors, Proxy: s.UpdateProxy})
				cancel()
				if err != nil {
					log.Warn("检查新版本失败", "err", err)
				} else if update.Newer(v, version) {
					if srv.Latest() != v {
						log.Info("Relay 有新版本。用 Docker 的执行 docker compose pull webssh && docker compose up -d webssh；装成系统服务的执行 sudo webssh-relay update", "current", version, "latest", v)
					}
					latest.Store(v)
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}

	// 流量统计：定时写进数据目录，退出时再写一次。
	statsDone := make(chan struct{})
	go func() { defer close(statsDone); srv.RunStats(ctx, 5*time.Minute) }()
	// 退出前等最后一次写完。先 stop：不管从哪条路走到这里，RunStats 都收得到结束的信号。
	flushStats := func() { stop(); <-statsDone }
	defer flushStats()

	// 管理端口：单独的网络监听，要管理令牌。默认不开。
	_, stopAdminPort := startAdminPort(s, srv, log)
	warnRelayPortAdmin(s, log)
	defer stopAdminPort()

	// 管理接口：数据目录里的本机套接字，给 status、token rotate 这些命令用。
	if stopAdmin, err := serveAdmin(*dataDir, srv, log); err != nil {
		log.Warn("管理接口不可用，status 和 token rotate 用不了，转发不受影响", "err", err)
	} else {
		defer stopAdmin()
	}

	ln, err := relayListener(s.Listen, tlsCfg)
	if err != nil {
		log.Error("中继端口监听失败", "listen", s.Listen, "err", err)
		flushStats() // os.Exit 不执行 defer
		os.Exit(1)
	}
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		hs.Shutdown(sctx)
	}()
	log.Info("WebSSH Relay 已启动", "version", version, "listen", s.Listen, "tls", tlsCfg != nil, "maxConnections", s.MaxConnections,
		"idleMinutes", s.IdleMinutes, "trustedProxy", s.TrustedProxy, "checkUpdate", s.CheckUpdate,
		"users", srv.Stats().Users, "sharedToken", s.SharedToken)
	switch st := srv.Stats(); {
	case st.Users > 0 && s.SharedToken:
		log.Warn("这个 Relay 有用户，同时还接受共享令牌：被停用或删除的用户换回共享令牌仍然能连。全部账号迁移完后，换掉共享令牌并在 relay.toml 里写 shared_token = false")
	case st.Users == 0 && !s.SharedToken:
		log.Warn("共享令牌已关闭，而用户表是空的：现在没有任何 Agent 连得上。用 webssh-relay user add <邮箱> 建用户")
	}
	switch srv.VaultMode() {
	case relay.VaultPipe:
		log.Info("保险库中转已开启：盲管道，只转发密文", "upstream", s.VaultUpstream)
	case relay.VaultHTTP:
		log.Warn("保险库中转已开启：反向代理，这个 Relay 能看到 Agent 和 Vaultwarden 之间的 HTTP 内容", "upstream", s.VaultUpstream)
	}
	if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("服务退出", "err", err)
		flushStats() // os.Exit 不执行 defer
		os.Exit(1)
	}
}

// newServer 按配置建 Relay，并从数据目录加载用户表和子令牌表。用户表在但读不了时报错：
// 把它当成空表会让全部用户悄悄失联或降级。
func newServer(dataDir string, s settings, log *slog.Logger) (*relay.Server, error) {
	users, err := relay.LoadUsers(filepath.Join(dataDir, "users.json"))
	if err != nil {
		return nil, err
	}
	subs, err := relay.LoadSubtokens(filepath.Join(dataDir, "subtokens.json"))
	if err != nil {
		return nil, err
	}
	return relay.New(relay.Config{
		Token: s.Token, MaxConnections: s.MaxConnections, MaxPerSource: s.MaxPerSource,
		IdleTimeout: time.Duration(s.IdleMinutes) * time.Minute, TrustedProxy: s.TrustedProxy,
		VaultUpstream: s.VaultUpstream, VaultMaxConnections: s.VaultMaxConnections,
		Users: users, Subtokens: subs, SharedTokenOff: !s.SharedToken,
		StatsPath: filepath.Join(dataDir, "stats.json"), AdminToken: s.AdminToken, AdminOnRelayPort: s.AdminOnRelayPort,
		AuditPath: filepath.Join(dataDir, "admin-audit.log"),
	}, log), nil
}

// loopbackListen 报告监听地址是不是只有本机能连。
func loopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// warnRelayPortAdmin 在中继端口上开了管理接口时记一条日志；中继端口既没有 TLS 也没有
// trusted_proxy 时是警告。不拒绝启动：前面也可能是自己配的反向代理在做 TLS，Relay 判断不了。
func warnRelayPortAdmin(s settings, log *slog.Logger) {
	if !s.AdminOnRelayPort {
		return
	}
	if s.TLSCert == "" && !s.TrustedProxy {
		log.Warn("中继端口上开了管理接口，而中继端口既没有 TLS（tls_cert）也没有 trusted_proxy：管理令牌会以明文经过网络。" +
			"给中继端口开 TLS，或者放在做 HTTPS 的反向代理后面")
		return
	}
	log.Info("中继端口上的 /admin/v1/* 提供管理接口", "trustedProxy", s.TrustedProxy, "tls", s.TLSCert != "")
}

// startAdminPort 在配了 admin_listen 时监听管理端口，返回实际的地址和停止它的函数。
// 没有配置或监听失败时地址是空串：管理端口起不来不影响中继，记一条错误接着跑。
func startAdminPort(s settings, srv *relay.Server, log *slog.Logger) (addr string, stop func()) {
	if s.AdminListen == "" {
		return "", func() {}
	}
	ln, err := net.Listen("tcp", s.AdminListen)
	if err != nil {
		log.Error("管理端口监听失败，管理接口用不了，转发不受影响", "listen", s.AdminListen, "err", err)
		return "", func() {}
	}
	hs := &http.Server{Handler: srv.AdminHandler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	go func() { _ = hs.Serve(ln) }()
	log.Info("管理端口已监听", "listen", ln.Addr().String())
	if !loopbackListen(s.AdminListen) {
		log.Warn("管理端口监听的不是本机回环地址。它没有 TLS，只应让本机或容器内部网络访问，不要发布到公网", "listen", s.AdminListen)
	}
	return ln.Addr().String(), func() { _ = hs.Close() }
}

func cmp(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
