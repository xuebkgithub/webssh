// webssh-relay 是中继：让两台都只能出站的 Agent 互相连上。它只转发密文，不保存任何
// 凭据，也看不到隧道里的内容。
//
//	webssh-relay [-data 目录]    运行
//	webssh-relay healthcheck     探测本机服务，供容器健康检查用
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
}

func defaults() settings {
	return settings{Listen: "127.0.0.1:8080", MaxConnections: 64, IdleMinutes: 10, CheckUpdate: true}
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

// load 读取配置：默认值 → relay.toml → 环境变量。没有配置文件时生成令牌并写一份。
func load(dataDir string) (s settings, created bool, err error) {
	s = defaults()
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
				return s, false, fmt.Errorf("%s 第 %d 行不是 “键 = 值”", path, n)
			}
			if err := s.apply(k, v); err != nil {
				return s, false, fmt.Errorf("%s 第 %d 行: %w", path, n, err)
			}
		}
		if err := sc.Err(); err != nil {
			return s, false, err
		}
	case errors.Is(err, os.ErrNotExist):
		if os.Getenv("WEBSSH_RELAY_TOKEN") == "" {
			s.Token = newToken()
			if err := os.MkdirAll(dataDir, 0o700); err != nil {
				return s, false, err
			}
			body := "# WebSSH Relay 配置。改动后重启生效。环境变量 WEBSSH_RELAY_* 优先于这里。\n" +
				"token = \"" + s.Token + "\"\n" +
				"# 同时存在的隧道连接上限\nmax_connections = 64\n" +
				"# 同一个来源地址同时存在的隧道连接上限，-1 表示不限\nmax_connections_per_source = 16\n" +
				"# 一条隧道连接多少分钟没有数据就关闭\nidle_minutes = 10\n" +
				"# 每 6 小时检查一次新版本，只提示不下载；关闭后不访问任何外部地址\ncheck_update = true\n"
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				return s, false, err
			}
			created = true
		}
	default:
		return s, false, err
	}
	for _, k := range []string{"listen", "token", "max_connections", "max_connections_per_source", "idle_minutes", "trusted_proxy", "check_update"} {
		if v, ok := os.LookupEnv("WEBSSH_RELAY_" + strings.ToUpper(k)); ok && v != "" {
			if err := s.apply(k, v); err != nil {
				return s, false, fmt.Errorf("环境变量 WEBSSH_RELAY_%s: %w", strings.ToUpper(k), err)
			}
		}
	}
	if len(s.Token) < 16 {
		return s, false, errors.New("令牌太短，至少 16 个字符")
	}
	return s, created, nil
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
	if len(args) > 0 && args[0] == "healthcheck" {
		sub, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("webssh-relay", flag.ExitOnError)
	dataDir := fs.String("data", cmp(os.Getenv("WEBSSH_RELAY_DATA"), "/data"), "数据目录，里面放 relay.toml")
	showVersion := fs.Bool("version", false, "显示版本后退出")
	fs.Parse(args)
	if *showVersion {
		fmt.Println(version)
		return
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if sub == "healthcheck" {
		listen := cmp(os.Getenv("WEBSSH_RELAY_LISTEN"), defaults().Listen)
		if s, _, err := load(*dataDir); err == nil {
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
				v, err := update.LatestVersion(cctx, os.Getenv("WEBSSH_RELAY_UPDATE_URL"), "webssh-relay/"+version)
				cancel()
				if err != nil {
					log.Warn("检查新版本失败", "err", err)
				} else if update.Newer(v, version) {
					if srv.Latest() != v {
						log.Info("Relay 有新版本，执行 docker compose pull webssh && docker compose up -d webssh 升级", "current", version, "latest", v)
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

	hs := &http.Server{Addr: s.Listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		hs.Shutdown(sctx)
	}()
	log.Info("WebSSH Relay 已启动", "version", version, "listen", s.Listen, "maxConnections", s.MaxConnections,
		"idleMinutes", s.IdleMinutes, "trustedProxy", s.TrustedProxy, "checkUpdate", s.CheckUpdate)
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
