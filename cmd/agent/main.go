// webssh-agent 是装在用户电脑上的程序：提供浏览器界面、读写保险库、执行 SSH。
//
//	webssh-agent [-data 目录] [-log 文件]   运行
//	webssh-agent install [-data 目录]       注册开机（登录）自启并立即启动（Linux 上是系统服务，要 root）
//	webssh-agent uninstall                  移除自启注册，数据目录保留
//	webssh-agent -version                   显示版本
//	webssh-agent help                       列出管理命令（status、login、config、node……，见 cli.go）
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/service"
	"github.com/xuebkgithub/webssh/internal/update"
	"github.com/xuebkgithub/webssh/internal/webapi"
	"github.com/xuebkgithub/webssh/web"
)

// version 在发布构建时由 -ldflags 写入。
var version = "dev"

const (
	updateInterval = 6 * time.Hour
	// 新版本启动后稳定运行这么久，就算这次更新成功。
	healthyAfter = 30 * time.Second
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "session" {
		// 会话进程：由主进程启动，持有一个终端会话。
		if err := runSession(); err != nil {
			fail(err)
		}
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "help" || findCommand(os.Args[1]) != nil) {
		// 管理命令：对着运行中的 Agent 操作。
		os.Exit(runCLI(os.Args[1], os.Args[2:]))
	}
	sub := ""
	args := os.Args[1:]
	if len(args) > 0 && (args[0] == "install" || args[0] == "uninstall") {
		sub, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("webssh-agent", flag.ExitOnError)
	fs.Usage = func() { printHelp(os.Stderr, "") }
	dataDir := fs.String("data", os.Getenv("WEBSSH_DATA"), "数据目录（默认在用户配置目录下的 webssh）")
	logFile := fs.String("log", "", "日志文件（默认是数据目录下的 agent.log）")
	showVersion := fs.Bool("version", false, "显示版本后退出")
	selfTest := fs.Bool("selftest", false, "自检后退出（更新时由旧版本调用）")
	fs.Parse(args)

	if *showVersion {
		fmt.Println(version)
		return
	}
	if *dataDir == "" {
		d, err := config.DefaultDir()
		if err != nil {
			fail(err)
		}
		*dataDir = d
	}
	if abs, err := filepath.Abs(*dataDir); err == nil {
		*dataDir = abs
	}

	switch {
	case sub == "install":
		if err := service.Precheck(); err != nil {
			fail(err)
		}
		exe, err := os.Executable()
		if err != nil {
			fail(err)
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		if err := os.MkdirAll(*dataDir, 0o700); err != nil {
			fail(err)
		}
		// 把程序复制到固定位置再注册，之后的自动更新也是替换那一份。
		target, err := service.ProgramPath()
		if err != nil {
			fail(err)
		}
		service.Stop()
		if exe != target {
			if err := installBinary(exe, target); err != nil {
				fail(err)
			}
		}
		msg, err := service.Install(target, *dataDir)
		if err != nil {
			fail(err)
		}
		fmt.Println(msg)
		fmt.Printf("程序已安装到 %s，当前这个文件可以删除。\n在浏览器打开 http://127.0.0.1:%d\n", target, configuredPort(*dataDir))
		return
	case sub == "uninstall":
		if err := service.Precheck(); err != nil {
			fail(err)
		}
		msg, err := service.Uninstall()
		if err != nil {
			fail(err)
		}
		if target, err := service.ProgramPath(); err == nil {
			os.Remove(target)
		}
		fmt.Println(msg + "。数据目录保留，没有删除。")
		return
	case *selfTest:
		if err := runSelfTest(*dataDir); err != nil {
			fail(err)
		}
		fmt.Println("selftest ok " + version)
		return
	}

	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		fail(err)
	}
	if *logFile == "" {
		*logFile = filepath.Join(*dataDir, "agent.log")
	}
	// 日志总是写文件。在终端里直接运行时同时打到标准错误；作为服务运行时不打，
	// 因为服务管理器把标准错误也重定向到了同一个文件。
	var console io.Writer
	if fi, err := os.Stderr.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		console = os.Stderr
	}
	logs, err := logx.Open(*logFile, console)
	if err != nil {
		fail(err)
	}
	defer logs.Close()
	log := logs.Logger()
	if err := run(*dataDir, logs, log); err != nil {
		log.Error("启动失败", "err", err)
		logs.Close()
		os.Exit(1)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "失败:", err)
	os.Exit(1)
}

// configuredPort 返回数据目录里配置的端口，读不到就用默认值。
func configuredPort(dataDir string) int {
	if cfg, err := config.Open(dataDir); err == nil {
		return cfg.Get().Port
	}
	return config.DefaultPort
}

// installBinary 把程序复制到 dst：先写临时文件再改名，不会留下半个文件。
func installBinary(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// runSelfTest 确认这个程序能读配置、能监听端口并响应请求。不碰正在使用的端口。
func runSelfTest(dataDir string) error {
	cfg, err := config.Open(dataDir)
	if err != nil {
		return err
	}
	api := webapi.New(cfg, web.FS(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer api.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: api.Handler()}
	go srv.Serve(ln)
	defer srv.Close()
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + ln.Addr().String() + "/api/v1/status")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("状态接口返回 %d", resp.StatusCode)
	}
	return nil
}

func run(dataDir string, logs *logx.Store, log *slog.Logger) error {
	cfg, err := config.Open(dataDir)
	if err != nil {
		return err
	}
	upd, err := update.New(version, cfg.Get().UpdateURL, dataDir)
	if err != nil {
		return err
	}
	// 更新源、加速前缀和代理每次检查时现读，设置里改了不用重启。
	upd.Source = func() string { return cfg.Get().UpdateURL }
	upd.Net = func() update.Net {
		c := cfg.Get()
		return update.Net{Mirrors: c.UpdateMirrors, Proxy: c.UpdateProxy}
	}
	// 上次更新后的新版本反复起不来时，这里会换回上一版并重启，不再往下执行。
	if err := upd.Startup(); err != nil {
		log.Error("处理未完成的更新失败", "err", err)
	}

	api := webapi.New(cfg, web.FS(), log)
	api.Version = version
	api.Updater = upd
	api.Logs = logs
	// 文件操作每个文件记一条，量大，单独写一个文件，免得把别的日志冲掉。
	if fileLogs, err := logx.Open(filepath.Join(dataDir, "files.log"), nil); err != nil {
		log.Warn("文件操作的日志文件打不开，改记进主日志", "err", err)
	} else {
		fileLogs.MaxSize, fileLogs.Keep = 20<<20, 10
		api.SetFileLogs(fileLogs)
		defer fileLogs.Close()
	}
	// 每个终端会话由一个独立的进程持有，主进程重启或更新时会话不断。
	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		api.SpawnSession = spawnSession(exe)
	} else {
		log.Warn("取不到程序自身的路径，会话将在主进程里运行，主进程重启时会断开", "err", err)
	}
	defer api.Close()
	// 本机若登记过出口节点，这里不需要主密码就上线。
	api.Start()

	srv := &http.Server{Handler: api.Handler(), ReadHeaderTimeout: 10 * time.Second}
	l := &listener{srv: srv, cfg: cfg, log: log}
	if err := l.rebind(); err != nil {
		return err
	}
	// 端口绑定成功说明没有另一个主进程在运行，这时再接管内部接口，
	// 上次运行留下的会话进程会在几秒内连回来。
	if err := api.ListenInternal(); err != nil {
		log.Error("内部接口不可用，暂时无法建立终端会话", "err", err)
	}
	api.OnListenChange = func() {
		if err := l.rebind(); err != nil {
			log.Error("切换监听地址失败", "err", err)
		}
	}
	if info := upd.Info(); info.RolledBack != "" {
		log.Warn("上次更新失败，已回滚", "failed", info.RolledBack, "running", version)
	}

	stop := make(chan struct{})
	go updateLoop(upd, cfg, api, logx.Component(log, "update"), stop)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	got := <-sig
	close(stop)
	// 记下信号：SIGTERM 多半是服务管理器在停服务，SIGINT 是终端里按了 Ctrl-C。
	log.Info("正在退出", "signal", got.String())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
	return nil
}

// updateLoop 先确认本次启动健康，然后定时检查更新。重启会打断东西时（见
// webapi.Server.RestartBlocker）只下载不安装，由用户在界面上决定何时重启。
func updateLoop(upd *update.Updater, cfg *config.Store, api *webapi.Server, log *slog.Logger, stop <-chan struct{}) {
	select {
	case <-stop:
		return
	case <-time.After(healthyAfter):
		upd.Confirm()
	}
	t := time.NewTicker(updateInterval)
	defer t.Stop()
	for {
		// 开发构建没有正式版本号，不参与自动更新。
		if cfg.Get().AutoUpdate && update.IsRelease(version) {
			autoUpdate(upd, api, log)
		}
		select {
		case <-stop:
			return
		case <-t.C:
		}
	}
}

// autoUpdate 走一遍自动更新。它和界面上手动点的是同一套任务，进度和日志在界面里一样看得到；
// 用户正好在手动更新时这一轮就跳过。
func autoUpdate(upd *update.Updater, api *webapi.Server, log *slog.Logger) {
	if err := upd.Start(update.TaskCheck); err != nil {
		log.Info("跳过这一轮自动更新", "reason", err)
		return
	}
	upd.Wait()
	info := upd.Info()
	switch {
	case info.Task != nil && info.Task.State == update.StateFailed:
		log.Warn("检查或下载更新失败", "err", info.Task.Error)
	case !info.Staged:
	case api.RestartBlocker() != "":
		log.Info("新版本已下载，等待用户确认", "version", info.Latest, "reason", api.RestartBlocker())
	default:
		log.Info("安装更新并重启", "from", version, "to", info.Latest)
		if err := upd.Start(update.TaskInstall); err != nil {
			log.Error("安装更新失败", "err", err)
			return
		}
		upd.Wait()
		if t := upd.Info().Task; t != nil && t.State == update.StateFailed {
			log.Error("安装更新失败", "err", t.Error)
		}
	}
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
	ln, err := listenRetry(addr, prev == "")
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

// listenRetry 在启动时多等一会儿：更新重启后，旧进程可能还没释放端口。
func listenRetry(addr string, startup bool) (net.Listener, error) {
	tries := 1
	if startup {
		tries = 20
	}
	var err error
	for i := 0; i < tries; i++ {
		var ln net.Listener
		if ln, err = net.Listen("tcp", addr); err == nil {
			return ln, nil
		}
		if i+1 < tries {
			time.Sleep(500 * time.Millisecond)
		}
	}
	return nil, err
}
