// webssh-agent 是装在用户电脑上的程序：提供浏览器界面、读写保险库、执行 SSH。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/webapi"
	"github.com/xuebkgithub/webssh/web"
)

// version 在发布构建时由 -ldflags 写入。
var version = "dev"

func main() {
	dataDir := flag.String("data", os.Getenv("WEBSSH_DATA"), "数据目录（默认在用户配置目录下的 webssh）")
	showVersion := flag.Bool("version", false, "显示版本后退出")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(*dataDir, log); err != nil {
		log.Error("启动失败", "err", err)
		os.Exit(1)
	}
}

func run(dataDir string, log *slog.Logger) error {
	if dataDir == "" {
		d, err := config.DefaultDir()
		if err != nil {
			return err
		}
		dataDir = d
	}
	cfg, err := config.Open(dataDir)
	if err != nil {
		return err
	}
	api := webapi.New(cfg, web.FS(), log)
	api.Version = version
	defer api.Close()

	srv := &http.Server{Handler: api.Handler(), ReadHeaderTimeout: 10 * time.Second}
	l := &listener{srv: srv, cfg: cfg, log: log}
	if err := l.rebind(); err != nil {
		return err
	}
	api.OnListenChange = func() {
		if err := l.rebind(); err != nil {
			log.Error("切换监听地址失败", "err", err)
		}
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	log.Info("正在退出")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
	return nil
}

// listener 按配置绑定监听地址：默认只监听回环地址，打开局域网开关后监听所有网卡。
// 切换时已建立的终端连接不受影响。
type listener struct {
	srv *http.Server
	cfg *config.Store
	log *slog.Logger

	mu   sync.Mutex
	ln   net.Listener
	addr string
}

func (l *listener) rebind() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.cfg.Get()
	host := "127.0.0.1"
	if c.LAN {
		host = "0.0.0.0"
	}
	addr := net.JoinHostPort(host, strconv.Itoa(c.Port))
	if addr == l.addr {
		return nil
	}
	prev := l.addr
	if l.ln != nil {
		l.ln.Close()
		l.ln = nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil && prev != "" {
		// 新地址绑不上，退回原来的地址，避免界面彻底失联。
		l.log.Error("监听失败，退回原地址", "addr", addr, "err", err)
		addr = prev
		ln, err = net.Listen("tcp", addr)
	}
	if err != nil {
		l.addr = ""
		return fmt.Errorf("监听 %s 失败: %w", addr, err)
	}
	l.ln, l.addr = ln, addr
	go func() {
		if err := l.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			l.log.Error("HTTP 服务异常退出", "err", err)
		}
	}()
	l.log.Info("WebSSH Agent 已启动", "version", version, "url", "http://"+net.JoinHostPort("127.0.0.1", strconv.Itoa(c.Port)), "lan", c.LAN, "data", l.cfg.Dir())
	return nil
}
