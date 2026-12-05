// webssh-relay 是中继：让两台都只能出站的 Agent 互相连上。它只转发密文，不保存任何
// 凭据，也看不到隧道里的内容。
//
//	webssh-relay [-data 目录]    运行
//	webssh-relay healthcheck     探测本机服务，供容器健康检查用
//	webssh-relay status          在线节点、连接数、各来源的占用（见 admin.go）
//	webssh-relay token show      查看令牌
//	webssh-relay token rotate    更换令牌，立即生效
//	webssh-relay config check    检查配置，列出生效的值和来源
//	webssh-relay install         装成 systemd 系统服务（见 service.go）
//	webssh-relay uninstall       移除系统服务
//	webssh-relay -version        显示版本
//
// 配置在 <数据目录>/relay.toml，环境变量 WEBSSH_RELAY_* 优先。
package main

import (
	"bufio"
	"context"
	"crypto/rand"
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
}

func defaults() settings {
	return settings{Listen: "127.0.0.1:8080", MaxConnections: 64, IdleMinutes: 10, CheckUpdate: true, VaultMaxConnections: 16}
}

// apply 设置一项配置。relay.toml 只用到 "键 = 值" 这一种写法。
func (s *settings) apply(key, val string) error {
	val = strings.TrimSpace(val)
	if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
		val = val[1 : len(val)-1]
	}
	var err error
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "listen":
		s.Listen = val
	case "token":
		s.Token = val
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
var settingKeys = []string{"listen", "token", "max_connections", "max_connections_per_source", "idle_minutes", "trusted_proxy", "check_update", "update_mirrors", "update_proxy", "vault_upstream", "vault_max_connections"}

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
	f, err := os.Open(path)
	switch {
	case err == nil:
		defer f.Close()
		sc := bufio.NewScanner(f)
		for n := 1; sc.Scan(); n++ {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				return s, src, false, fmt.Errorf("%s 第 %d 行不是 “键 = 值”", path, n)
			}
			if err := s.apply(k, v); err != nil {
				return s, src, false, fmt.Errorf("%s 第 %d 行: %w", path, n, err)
			}
			src[strings.ToLower(strings.TrimSpace(k))] = srcFile
		}
		if err := sc.Err(); err != nil {
			return s, src, false, err
		}
	case errors.Is(err, os.ErrNotExist):
		if create && os.Getenv("WEBSSH_RELAY_TOKEN") == "" {
			s.Token = newToken()
			if err := os.MkdirAll(dataDir, 0o700); err != nil {
				return s, src, false, err
			}
			body := "# WebSSH Relay 配置。改动后重启生效。环境变量 WEBSSH_RELAY_* 优先于这里。\n" +
				"token = \"" + s.Token + "\"\n" +
				"# 同时存在的隧道连接上限\nmax_connections = 64\n" +
				"# 同一个来源地址同时存在的隧道连接上限，-1 表示不限\nmax_connections_per_source = 16\n" +
				"# 一条隧道连接多少分钟没有数据就关闭\nidle_minutes = 10\n" +
				"# 每 6 小时检查一次新版本，只提示不下载；关闭后不访问任何外部地址\ncheck_update = true\n" +
				"# 连不上 GitHub 时：加速前缀（多个用逗号分隔，按顺序尝试，都不行再直连），或 HTTP、SOCKS5 代理\n" +
				"# update_mirrors = \"https://gh-proxy.com/\"\n# update_proxy = \"socks5://127.0.0.1:1080\"\n" +
				"# 替 Agent 中转到 Vaultwarden 的流量（直连不通时的备用线路）。不写就不提供。\n" +
				"# 盲管道，Relay 只见密文：vault_upstream = \"tcp://<Vaultwarden 域名>:443\"\n" +
				"# 反向代理，Relay 能看到 HTTP 内容：vault_upstream = \"http://vaultwarden:80\"\n" +
				"# 中转的并发上限\n# vault_max_connections = 16\n"
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				return s, src, false, err
			}
			created = true
			src["token"] = srcFile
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
	if len(s.Token) < 16 {
		if s.Token == "" {
			return s, src, false, errors.New("没有令牌：" + path + " 不存在，也没有设置 WEBSSH_RELAY_TOKEN")
		}
		return s, src, false, errors.New("令牌太短，至少 16 个字符")
	}
	return s, src, created, nil
}

func healthcheck(listen string) error {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	c := http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + net.JoinHostPort("127.0.0.1", port) + "/healthz")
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
		case "status", "token", "config", "help":
			os.Exit(runCLI(args[0], args[1:]))
		case "install", "uninstall":
			os.Exit(runService(args[0], args[1:]))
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
		// 不用 load：健康检查不该在数据目录里生成配置文件。
		if s, _, _, err := loadFrom(*dataDir, false); err == nil {
			listen = s.Listen
		}
		if err := healthcheck(listen); err != nil {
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
	srv := relay.New(relay.Config{
		Token: s.Token, MaxConnections: s.MaxConnections, MaxPerSource: s.MaxPerSource,
		IdleTimeout: time.Duration(s.IdleMinutes) * time.Minute, TrustedProxy: s.TrustedProxy,
		VaultUpstream: s.VaultUpstream, VaultMaxConnections: s.VaultMaxConnections,
	}, log)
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
						log.Info("Relay 有新版本。用 Docker 的执行 docker compose pull webssh && docker compose up -d webssh；装成系统服务的下载新程序后再运行一次 install", "current", version, "latest", v)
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

	// 管理接口：数据目录里的本机套接字，给 status、token rotate 这些命令用。
	if stopAdmin, err := serveAdmin(*dataDir, srv, log); err != nil {
		log.Warn("管理接口不可用，status 和 token rotate 用不了，转发不受影响", "err", err)
	} else {
		defer stopAdmin()
	}

	hs := &http.Server{Addr: s.Listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		hs.Shutdown(sctx)
	}()
	log.Info("WebSSH Relay 已启动", "version", version, "listen", s.Listen, "maxConnections", s.MaxConnections,
		"idleMinutes", s.IdleMinutes, "trustedProxy", s.TrustedProxy, "checkUpdate", s.CheckUpdate)
	switch srv.VaultMode() {
	case relay.VaultPipe:
		log.Info("保险库中转已开启：盲管道，只转发密文", "upstream", s.VaultUpstream)
	case relay.VaultHTTP:
		log.Warn("保险库中转已开启：反向代理，这个 Relay 能看到 Agent 和 Vaultwarden 之间的 HTTP 内容", "upstream", s.VaultUpstream)
	}
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("服务退出", "err", err)
		os.Exit(1)
	}
}

func cmp(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
