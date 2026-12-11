package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/xuebkgithub/webssh/internal/clitable"
	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/service"
	"github.com/xuebkgithub/webssh/internal/update"
)

// 管理用的子命令：经数据目录里的内部套接字和运行中的 Agent 通信。
// 约定见 docs/命令行与文件管理方案.md 第 3 节。

// 退出码。
const (
	exitOK         = 0
	exitFailed     = 1
	exitNotRunning = 2
)

type cliCommand struct {
	name  string
	usage string // 参数的写法，不含命令名
	brief string
	run   func(c *cli, args []string) error
}

// cliCommands 按帮助里显示的顺序排列。
var cliCommands []cliCommand

func init() {
	cliCommands = []cliCommand{
		{"status", "", "版本、保险库、Tailscale、出口节点、会话数、更新", cmdStatus},
		{"start", "", "启动已注册的服务", cmdStart},
		{"stop", "", "停止服务", cmdStop},
		{"restart", "", "重启服务", cmdRestart},
		{"setup", "-server <Vaultwarden 地址> -email <邮箱> [-relay-url <Relay 地址>]", "首次配置", cmdSetup},
		{"login", "", "输入主密码，解锁保险库", cmdLogin},
		{"lock", "", "锁定保险库", cmdLock},
		{"config", "get [项] | set <项> <值>", "查看、修改本机配置", cmdConfig},
		{"tailnet", "status | join | leave", "内嵌的 Tailscale 节点", cmdTailnet},
		{"node", "list | enroll [-name 名称] | remove <ID 或名称>", "出口节点（要先解锁）", cmdNode},
		{"client", "add -name 名称 [-scopes node,config,sessions,files] [-days N] | list | revoke <ID 或名称>", "远程客户端（webssh-client）的令牌：签发、列出、吊销（要先解锁）", cmdClient},
		{"sessions", "[close <ID>]", "列出会话，或关闭一个会话", cmdSessions},
		{"forward", "list | start <名称> | stop <名称> | set <名称> [-node 节点] [-auto on|off] [-port N] [-lan on|off] | unset <名称> [-node 节点]", "端口转发：列出、启停，改某个节点上的自动启动、端口、是否允许局域网设备连接（要先解锁）", cmdForward},
		{"ls", "[<机器>:]<路径>", "列出一台机器上的文件。机器写资产或 Agent 的名称，不写是本机", cmdLs},
		{"cp", "[-r] [-f|-n] <源>... <目的目录>", "在机器之间复制文件，源和目的都写成 [<机器>:]<路径>", cmdCp},
		{"logs", "[-f] [-files] [-n 条数] [-level 级别] [-component 模块] [-machine 机器]", "查看日志，-f 持续跟随，-files 看文件操作日志", cmdLogs},
		{"update", "status | check | apply", "检查、安装更新", cmdUpdate},
		{"diag", "", "网络诊断：到 Vaultwarden、到 Relay 或 Tailscale 的情况、到各节点的路径", cmdDiag},
		{"ping", "<节点名称、ID 或地址>", "探测到一个节点的路径和延迟", cmdPing},
	}
}

func findCommand(name string) *cliCommand {
	for i := range cliCommands {
		if cliCommands[i].name == name {
			return &cliCommands[i]
		}
	}
	return nil
}

func printHelp(w io.Writer, name string) {
	if c := findCommand(name); c != nil {
		fmt.Fprintf(w, "用法: webssh-agent %s %s\n\n%s\n\n通用参数: -data <数据目录>  -json（输出 JSON）\n", c.name, c.usage, c.brief)
		return
	}
	fmt.Fprint(w, `webssh-agent：WebSSH 的 Agent。

运行与安装:
  webssh-agent [-data 目录] [-log 文件]   运行
  webssh-agent install [-data 目录]       注册自启并启动（Linux 上要 root）
  webssh-agent uninstall                  移除自启注册，数据目录保留
  webssh-agent -version                   显示版本

管理（对着运行中的 Agent）:
`)
	tw := clitable.New(w)
	for _, c := range cliCommands {
		fmt.Fprintf(tw, "  %s %s\t%s\n", c.name, c.usage, c.brief)
	}
	tw.Flush()
	fmt.Fprint(w, `
通用参数: -data <数据目录>（或环境变量 WEBSSH_DATA）  -json（输出 JSON）
退出码: 0 成功，1 失败，2 Agent 没有在运行
`)
}

// runCLI 执行一条管理命令，返回退出码。
func runCLI(name string, args []string) int {
	if name == "help" {
		sub := ""
		if len(args) > 0 {
			sub = args[0]
		}
		printHelp(os.Stdout, sub)
		return exitOK
	}
	cmd := findCommand(name)
	c := &cli{out: os.Stdout, errw: os.Stderr}
	fs := c.flags(name)
	rest, err := parseMixed(fs, args)
	if err != nil {
		return exitFailed
	}
	if err := c.init(); err != nil {
		fmt.Fprintln(os.Stderr, "失败:", err)
		return exitFailed
	}
	if err := cmd.run(c, rest); err != nil {
		var nr *notRunningError
		if errors.As(err, &nr) {
			if !nr.quiet {
				fmt.Fprintln(os.Stderr, nr.Error())
			}
			return exitNotRunning
		}
		var ue usageError
		if errors.As(err, &ue) {
			fmt.Fprintln(os.Stderr, string(ue))
			printHelp(os.Stderr, name)
			return exitFailed
		}
		fmt.Fprintln(os.Stderr, "失败:", err)
		return exitFailed
	}
	return exitOK
}

type usageError string

func (e usageError) Error() string { return string(e) }

type notRunningError struct {
	dataDir string
	quiet   bool // 已经按 -json 输出过，不再打印说明
}

func (e *notRunningError) Error() string {
	return "Agent 没有在运行（数据目录 " + e.dataDir + "）。用 webssh-agent start 启动；数据目录不是默认的那个时加 -data"
}

// apiErr 是 Agent 返回的错误。
type apiErr struct {
	Status  int
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Extra   map[string]any `json:"-"`
}

func (e *apiErr) Error() string {
	switch e.Code {
	case "VAULT_LOCKED":
		return "保险库是锁着的，先执行 webssh-agent login"
	case "":
		return fmt.Sprintf("Agent 返回 %d", e.Status)
	}
	return e.Message + "（" + e.Code + "）"
}

// cli 是一次命令的上下文。
type cli struct {
	out, errw io.Writer
	dataDir   string
	asJSON    bool
	// 各命令自己的参数。
	server, email, name, level, component, machine string
	fileLogs                                       bool
	// ls、cp 的参数。
	recursive, force, noClobber bool
	acceptKey                   string
	follow                      bool
	lines                       int
	// forward set 的参数。fwPort 为 -1 表示没写。
	fwNode, fwAuto, fwLAN string
	fwPort                int
	// client add 的参数。
	scopes string
	days   int
	// setup 经 Relay 连接时的参数。
	relayURL, relayToken string

	hc    *http.Client
	token string
}

func (c *cli) flags(cmd string) *flag.FlagSet {
	fs := flag.NewFlagSet("webssh-agent "+cmd, flag.ContinueOnError)
	fs.Usage = func() { printHelp(os.Stderr, cmd) }
	fs.StringVar(&c.dataDir, "data", os.Getenv("WEBSSH_DATA"), "数据目录")
	fs.BoolVar(&c.asJSON, "json", false, "输出 JSON")
	switch cmd {
	case "setup":
		fs.StringVar(&c.server, "server", "", "Vaultwarden 地址")
		fs.StringVar(&c.email, "email", "", "账号邮箱")
		fs.StringVar(&c.relayURL, "relay-url", "", "这台机器直连不上 Vaultwarden 时，经哪个 Relay 中转")
		fs.StringVar(&c.relayToken, "relay-token", "", "Relay 的令牌；不写会提示输入")
	case "node":
		fs.StringVar(&c.name, "name", "", "节点名称，默认是主机名")
	case "client":
		fs.StringVar(&c.name, "name", "", "客户端名称")
		fs.StringVar(&c.scopes, "scopes", "", "授予的范围，逗号分隔：node、config、sessions、files，默认 node,config")
		fs.IntVar(&c.days, "days", 0, "有效天数，0 表示不过期")
	case "forward":
		fs.StringVar(&c.fwNode, "node", "", "改哪个节点上的设置：节点的名称或 ID，不写是本机")
		fs.StringVar(&c.fwAuto, "auto", "", "保险库解锁后自动启动：on 或 off")
		fs.StringVar(&c.fwLAN, "lan", "", "允许局域网设备连接：on 或 off")
		fs.IntVar(&c.fwPort, "port", -1, "这个节点上监听的端口，0 表示用资产的默认端口")
	case "ls", "cp":
		fs.StringVar(&c.acceptKey, "accept-hostkey", "", "主机第一次连接时不询问，指纹和这个一样就接受")
		if cmd == "cp" {
			fs.BoolVar(&c.recursive, "r", false, "连目录一起复制")
			fs.BoolVar(&c.force, "f", false, "目的地有同名的文件时覆盖")
			fs.BoolVar(&c.noClobber, "n", false, "目的地有同名的文件时跳过")
		}
	case "logs":
		fs.BoolVar(&c.follow, "f", false, "持续跟随")
		fs.BoolVar(&c.fileLogs, "files", false, "看文件操作日志（谁在哪台机器上动了哪个文件），不看运行日志")
		fs.IntVar(&c.lines, "n", 50, "先显示最近多少条")
		fs.StringVar(&c.level, "level", "", "最低级别：debug、info、warn、error")
		fs.StringVar(&c.component, "component", "", "模块")
		fs.StringVar(&c.machine, "machine", "", "只看关于这台机器的：资产或出口节点的名称、ID，本机写 local")
	}
	return fs
}

// parseMixed 解析参数，允许选项写在位置参数后面（标准库遇到第一个位置参数就停）。
func parseMixed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func (c *cli) init() error {
	if c.dataDir == "" {
		d, err := config.DefaultDir()
		if err != nil {
			return err
		}
		c.dataDir = d
	}
	if abs, err := filepath.Abs(c.dataDir); err == nil {
		c.dataDir = abs
	}
	socket := ipc.SocketPath(c.dataDir)
	c.hc = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}}
	return nil
}

// call 调用一个本地接口。path 是 /api/v1 之后的部分。out 为 nil 时丢弃响应。
func (c *cli) call(method, path string, in, out any) error {
	return c.callCtx(context.Background(), method, path, in, out)
}

func (c *cli) callCtx(ctx context.Context, method, path string, in, out any) error {
	if c.token == "" {
		secret, err := ipc.ReadSecret(c.dataDir)
		if err != nil {
			if os.IsPermission(err) {
				return fmt.Errorf("没有权限读数据目录 %s（Agent 以别的用户运行时，用那个用户或 sudo 执行）", c.dataDir)
			}
			return &notRunningError{dataDir: c.dataDir}
		}
		c.token = ipc.AdminToken(secret)
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://agent"+ipc.PathAdmin+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		var ne *net.OpError
		if errors.As(err, &ne) && ne.Op == "dial" {
			if os.IsPermission(ne.Err) || errors.Is(ne.Err, os.ErrPermission) {
				return fmt.Errorf("没有权限连接 Agent 的内部接口（Agent 以别的用户运行时，用那个用户或 sudo 执行）")
			}
			return &notRunningError{dataDir: c.dataDir}
		}
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		e := &apiErr{Status: resp.StatusCode}
		if json.Unmarshal(raw, e) == nil {
			json.Unmarshal(raw, &e.Extra)
		}
		if resp.StatusCode == http.StatusNotFound && e.Code == "" {
			return errors.New("运行中的 Agent 版本太旧，不支持命令行管理，请先更新")
		}
		return e
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// emit 在 -json 时输出 v 并返回 true。
func (c *cli) emit(v any) bool {
	if !c.asJSON {
		return false
	}
	enc := json.NewEncoder(c.out)
	enc.SetIndent("", "  ")
	enc.Encode(v)
	return true
}

func (c *cli) table() *clitable.Table { return clitable.New(c.out) }

type obj = map[string]any

func str(m obj, k string) string {
	switch v := m[k].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return yesNo(v)
	}
	return ""
}

func sub(m obj, k string) obj {
	v, _ := m[k].(map[string]any)
	return v
}

func list(m obj, k string) []obj {
	arr, _ := m[k].([]any)
	out := make([]obj, 0, len(arr))
	for _, a := range arr {
		if o, ok := a.(map[string]any); ok {
			out = append(out, o)
		}
	}
	return out
}

func cmpStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func truthy(m obj, k string) bool { b, _ := m[k].(bool); return b }

func yesNo(b bool) string {
	if b {
		return "是"
	}
	return "否"
}

func localTime(s string) string {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.IsZero() {
		return s
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

// ---- status ----

func cmdStatus(c *cli, _ []string) error {
	var st obj
	if err := c.call("GET", "/status", nil, &st); err != nil {
		var nr *notRunningError
		if errors.As(err, &nr) && c.emit(obj{"running": false, "dataDir": c.dataDir}) {
			return &notRunningError{dataDir: c.dataDir, quiet: true}
		}
		return err
	}
	st["running"], st["dataDir"] = true, c.dataDir
	if c.emit(st) {
		return nil
	}
	tw := c.table()
	row := func(k, v string) { fmt.Fprintf(tw, "%s\t%s\n", k, v) }
	row("版本", str(st, "version"))
	row("数据目录", c.dataDir)
	if !truthy(st, "configured") {
		row("保险库", "还没有配置，执行 webssh-agent setup")
		return tw.Flush()
	}
	row("账号", str(st, "email")+" @ "+str(st, "serverUrl"))
	switch {
	case !truthy(st, "unlocked"):
		row("保险库", "已锁定")
	case truthy(st, "online") && str(st, "vaultVia") == "relay":
		row("保险库", "已解锁，在线（经 Relay 中转）")
	case truthy(st, "online"):
		row("保险库", "已解锁，在线")
	default:
		row("保险库", "已解锁，离线只读 "+str(st, "offlineReason"))
	}
	row("会话数", str(st, "sessions"))
	row("局域网访问", yesNo(truthy(st, "lan")))
	relay := sub(st, "relay")
	row("传输方式", str(relay, "transport"))
	row("Tailscale", tailnetLine(sub(relay, "tailnet")))
	if ex := sub(relay, "exit"); ex != nil {
		line := str(ex, "name") + "（" + str(ex, "nodeId") + "），"
		if truthy(ex, "connected") {
			line += "在线，隧道 " + str(ex, "tunnels") + " 条"
		} else {
			line += "不在线 " + str(ex, "error")
		}
		if truthy(ex, "needsReenroll") {
			line += "，需要重新登记"
		}
		row("本机出口节点", line)
	} else {
		row("本机出口节点", "没有登记")
	}
	if up := sub(st, "update"); up != nil {
		row("更新", updateLine(up))
	}
	return tw.Flush()
}

func tailnetLine(t obj) string {
	switch str(t, "state") {
	case "running":
		return "已入网，" + str(t, "name") + " " + str(t, "addr")
	case "needsLogin":
		return "等待登录 " + str(t, "loginUrl")
	case "starting":
		return "正在启动"
	case "off", "":
		return "没有加入"
	}
	return str(t, "state") + " " + str(t, "error")
}

func updateLine(up obj) string {
	switch {
	case truthy(up, "staged"):
		return "新版本 " + str(up, "latest") + " 已下载，执行 webssh-agent update apply 安装"
	case truthy(up, "available"):
		return "有新版本 " + str(up, "latest")
	case str(up, "error") != "":
		return "上次检查失败：" + str(up, "error")
	}
	return "已是最新"
}

// ---- 服务 ----

func cmdStart(c *cli, _ []string) error {
	if err := service.Start(); err != nil {
		return err
	}
	return c.waitRunning("已启动")
}

func cmdStop(c *cli, _ []string) error {
	if err := service.Precheck(); err != nil {
		return err
	}
	service.Stop()
	fmt.Fprintln(c.out, "已停止。终端会话由各自的会话进程持有，不受影响")
	return nil
}

func cmdRestart(c *cli, _ []string) error {
	if err := service.Precheck(); err != nil {
		return err
	}
	service.Stop()
	if err := service.Start(); err != nil {
		return err
	}
	return c.waitRunning("已重启")
}

// waitRunning 等 Agent 的内部接口能连上。
func (c *cli) waitRunning(msg string) error {
	deadline := time.Now().Add(20 * time.Second)
	for {
		c.token = "" // 第一次启动时密钥是新生成的
		err := c.call("GET", "/status", nil, nil)
		if err == nil {
			fmt.Fprintln(c.out, msg)
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("服务已拉起，但 20 秒内没有连上 Agent：%v。看一下 %s", err, filepath.Join(c.dataDir, "agent.log"))
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// ---- setup / login / lock ----

func cmdSetup(c *cli, _ []string) error {
	if c.server == "" || c.email == "" {
		return usageError("要同时给出 -server 和 -email")
	}
	in := obj{"serverUrl": c.server, "email": c.email}
	if c.relayURL != "" {
		if c.relayToken == "" {
			tok, err := readSecret("Relay 令牌: ")
			if err != nil {
				return err
			}
			c.relayToken = tok
		}
		in["relayUrl"], in["relayToken"] = c.relayURL, c.relayToken
	}
	var out obj
	if err := c.call("POST", "/setup", in, &out); err != nil {
		return err
	}
	if str(out, "via") == "relay" {
		fmt.Fprintln(c.out, "直连不上 Vaultwarden，这次是经 Relay 中转连上的")
	}
	fmt.Fprintln(c.out, "已配置。接着执行 webssh-agent login 解锁保险库")
	return nil
}

// readSecret 读一行不回显的输入。标准输入不是终端时（管道）直接读一行。
func readSecret(prompt string) (string, error) {
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, prompt)
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		return string(b), err
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func cmdLogin(c *cli, _ []string) error {
	// 先确认连得上，免得输完主密码才发现 Agent 没在运行。
	var st obj
	if err := c.call("GET", "/status", nil, &st); err != nil {
		return err
	}
	if !truthy(st, "configured") {
		return errors.New("还没有配置，先执行 webssh-agent setup -server <地址> -email <邮箱>")
	}
	pw, err := readSecret("主密码: ")
	if err != nil {
		return err
	}
	if pw == "" {
		return errors.New("没有输入主密码")
	}
	in := obj{"password": pw}
	var out obj
	err = c.call("POST", "/login", in, &out)
	var ae *apiErr
	if errors.As(err, &ae) && ae.Code == "TWO_FACTOR_REQUIRED" {
		fmt.Fprint(os.Stderr, "两步验证码: ")
		code, rerr := bufio.NewReader(os.Stdin).ReadString('\n')
		if rerr != nil && code == "" {
			return rerr
		}
		in["totp"] = strings.TrimSpace(code)
		err = c.call("POST", "/login", in, &out)
	}
	if errors.As(err, &ae) && ae.Extra["retryAfter"] != nil {
		return fmt.Errorf("%s，%v 秒后再试", ae.Message, ae.Extra["retryAfter"])
	}
	if err != nil {
		return err
	}
	if c.emit(out) {
		return nil
	}
	if truthy(out, "online") {
		fmt.Fprintln(c.out, "已解锁")
	} else {
		fmt.Fprintln(c.out, "已解锁，但连不上 Vaultwarden，现在是离线只读")
	}
	return nil
}

func cmdLock(c *cli, _ []string) error {
	if err := c.call("POST", "/lock", nil, nil); err != nil {
		return err
	}
	fmt.Fprintln(c.out, "已锁定。已开的终端继续可用，浏览器要重新登录")
	return nil
}

// ---- config ----

type configKey struct {
	name, field, kind, brief string
}

var configKeys = []configKey{
	{"port", "port", "int", "界面端口（1024 到 65535）"},
	{"lan", "lan", "bool", "局域网访问"},
	{"auto-lock", "autoLockMinutes", "int", "空闲多少分钟后自动锁定，0 表示不锁"},
	{"session-keep", "sessionKeepMinutes", "int", "无人查看的会话保留多少分钟"},
	{"auto-update", "autoUpdate", "bool", "自动更新"},
	{"local-shell", "localShell", "bool", "本机终端"},
	{"local-shell-lan", "localShellLan", "bool", "允许局域网设备使用本机终端"},
	{"remote-shell", "remoteShell", "bool", "允许其他 Agent 打开本机终端和文件"},
	{"peer-forwards", "peerForwards", "bool", "允许其他 Agent 查看和启停本机的端口转发"},
	{"vault-connect-timeout", "vaultConnectSeconds", "int", "连 Vaultwarden 时每个地址等多少秒（3 到 60）"},
	{"vault-timeout", "vaultTimeoutSeconds", "int", "Vaultwarden 单次请求的超时秒数（5 到 300）"},
	{"vault-retries", "vaultRetries", "int", "同步连不上时再试几次（0 到 5）"},
	{"vault-sync-interval", "vaultSyncMinutes", "int", "每隔多少分钟同步一次保险库（1 到 1440）"},
	{"vault-retry-interval", "vaultRetrySeconds", "int", "保险库离线后每隔多少秒再试（10 到 600）"},
	{"vault-route", "vaultRoute", "string", "到 Vaultwarden 走哪条线路：auto（先直连，不通换 Relay）、direct、relay"},
	{"client-listen", "clientListen", "string", "给远程客户端直连的监听地址，例如 0.0.0.0:7422；留空（写 \"\"）不开直连入口"},
	{"update-url", "updateUrl", "string", "更新源，留空（写 \"\"）用默认的 GitHub Releases"},
	{"update-mirrors", "updateMirrors", "list", "连不上 GitHub 时的加速前缀，多个用逗号分隔，例如 https://gh-proxy.com/"},
	{"update-proxy", "updateProxy", "string", "下载更新用的代理，例如 socks5://127.0.0.1:1080"},
}

func cmdConfig(c *cli, args []string) error {
	if len(args) == 0 {
		args = []string{"get"}
	}
	switch args[0] {
	case "get":
		var st obj
		if err := c.call("GET", "/settings", nil, &st); err != nil {
			var nr *notRunningError
			if !errors.As(err, &nr) {
				return err
			}
			// Agent 没在运行时直接读配置文件。
			if st, err = readConfigFile(c.dataDir); err != nil {
				return nr
			}
		}
		if len(args) > 1 {
			for _, k := range configKeys {
				if k.name == args[1] {
					if !c.emit(st[k.field]) {
						fmt.Fprintln(c.out, valueText(st[k.field]))
					}
					return nil
				}
			}
			return usageError("不认识的配置项 " + args[1] + "。可用的：" + configKeyNames())
		}
		if c.emit(st) {
			return nil
		}
		tw := c.table()
		for _, k := range configKeys {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", k.name, valueText(st[k.field]), k.brief)
		}
		return tw.Flush()
	case "set":
		if len(args) != 3 {
			return usageError("写法是 config set <项> <值>")
		}
		for _, k := range configKeys {
			if k.name != args[1] {
				continue
			}
			var val any
			var err error
			switch k.kind {
			case "bool":
				val, err = parseBool(args[2])
			case "string":
				val = args[2]
			case "list":
				items := []string{}
				for _, it := range strings.Split(args[2], ",") {
					if it = strings.TrimSpace(it); it != "" {
						items = append(items, it)
					}
				}
				val = items
			default:
				val, err = strconv.Atoi(args[2])
			}
			if err != nil {
				return fmt.Errorf("%s 的值 %q 无效", k.name, args[2])
			}
			var st obj
			if err := c.call("PUT", "/settings", obj{k.field: val}, &st); err != nil {
				return err
			}
			if !c.emit(st) {
				fmt.Fprintf(c.out, "%s = %s\n", k.name, valueText(st[k.field]))
			}
			return nil
		}
		return usageError("不认识的配置项 " + args[1] + "。可用的：" + configKeyNames())
	}
	return usageError("不认识的子命令 " + args[0])
}

func configKeyNames() string {
	names := make([]string, len(configKeys))
	for i, k := range configKeys {
		names[i] = k.name
	}
	return strings.Join(names, "、")
}

func parseBool(s string) (bool, error) {
	switch strings.ToLower(s) {
	case "on", "true", "1", "yes", "开":
		return true, nil
	case "off", "false", "0", "no", "关":
		return false, nil
	}
	return false, errors.New("不是开关值")
}

func valueText(v any) string {
	switch x := v.(type) {
	case bool:
		if x {
			return "on"
		}
		return "off"
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case nil:
		return "off"
	case string:
		if x == "" {
			return "（没有设置）"
		}
		return x
	case []any:
		if len(x) == 0 {
			return "（没有设置）"
		}
		parts := make([]string, len(x))
		for i, it := range x {
			parts[i] = fmt.Sprint(it)
		}
		return strings.Join(parts, ",")
	}
	return fmt.Sprint(v)
}

// readConfigFile 直接读配置文件，字段名和设置接口一致。文件不存在时不创建。
func readConfigFile(dataDir string) (obj, error) {
	b, err := os.ReadFile(filepath.Join(dataDir, "config.json"))
	if err != nil {
		return nil, err
	}
	var m obj
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	// 保险库的几个参数没写时文件里没有，补上实际生效的默认值。
	var cfg config.Config
	if json.Unmarshal(b, &cfg) == nil {
		vs := cfg.Vault()
		m["vaultConnectSeconds"], m["vaultTimeoutSeconds"], m["vaultRetries"] = vs.ConnectSeconds, vs.TimeoutSeconds, vs.Retries
		m["vaultSyncMinutes"], m["vaultRetrySeconds"] = vs.SyncMinutes, vs.RetrySeconds
		if m["vaultRoute"] = cfg.VaultRoute; cfg.VaultRoute == "" {
			m["vaultRoute"] = "auto"
		}
		// 和设置接口一样，代理地址里的密码不显示。
		m["updateUrl"], m["updateProxy"] = cfg.UpdateURL, update.RedactProxy(cfg.UpdateProxy)
		mirrors := make([]any, len(cfg.UpdateMirrors))
		for i, x := range cfg.UpdateMirrors {
			mirrors[i] = x
		}
		m["updateMirrors"] = mirrors
	}
	return m, nil
}

// ---- tailnet ----

func cmdTailnet(c *cli, args []string) error {
	if len(args) == 0 {
		args = []string{"status"}
	}
	var st obj
	switch args[0] {
	case "status":
		if err := c.call("GET", "/tailnet", nil, &st); err != nil {
			return err
		}
		if !c.emit(st) {
			fmt.Fprintln(c.out, tailnetLine(st))
		}
		return nil
	case "join":
		if err := c.call("POST", "/tailnet/join", obj{}, &st); err != nil {
			return err
		}
		shown := ""
		deadline := time.Now().Add(10 * time.Minute)
		for {
			switch str(st, "state") {
			case "running":
				if !c.emit(st) {
					fmt.Fprintln(c.out, tailnetLine(st))
				}
				return nil
			case "needsLogin":
				if u := str(st, "loginUrl"); u != "" && u != shown {
					shown = u
					fmt.Fprintf(c.errw, "在任意一台设备的浏览器里打开这个链接登录：\n\n  %s\n\n登录完成后这里会自动继续（最多等 10 分钟）……\n", u)
				}
			}
			if e := str(st, "error"); e != "" && str(st, "state") != "needsLogin" && str(st, "state") != "starting" {
				return errors.New(e)
			}
			if time.Now().After(deadline) {
				return errors.New("等了 10 分钟还没有入网。登录链接仍然有效，登录后用 webssh-agent tailnet status 查看")
			}
			time.Sleep(time.Second)
			if err := c.call("GET", "/tailnet", nil, &st); err != nil {
				return err
			}
		}
	case "leave":
		if err := c.call("POST", "/tailnet/leave", obj{}, &st); err != nil {
			return err
		}
		if !c.emit(st) {
			fmt.Fprintln(c.out, "已登出并删除本机的 Tailscale 状态")
		}
		return nil
	}
	return usageError("不认识的子命令 " + args[0])
}

// ---- node ----

func cmdNode(c *cli, args []string) error {
	if len(args) == 0 {
		args = []string{"list"}
	}
	switch args[0] {
	case "list":
		var out obj
		if err := c.call("GET", "/nodes", nil, &out); err != nil {
			return err
		}
		if c.emit(out) {
			return nil
		}
		nodes := list(out, "nodes")
		if len(nodes) == 0 {
			fmt.Fprintln(c.out, "还没有出口节点。在要充当出口的机器上执行 webssh-agent node enroll")
			return nil
		}
		tw := c.table()
		fmt.Fprintln(tw, "ID\t名称\t在线\t路径\t地址\t本机")
		for _, n := range nodes {
			self := ""
			if truthy(n, "self") {
				self = "*"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", str(n, "id"), str(n, "name"), yesNo(truthy(n, "online")), str(n, "via"), str(n, "tailnetAddr"), self)
		}
		return tw.Flush()
	case "enroll":
		name := c.name
		if name == "" {
			name, _ = os.Hostname()
		}
		var out obj
		if err := c.call("POST", "/nodes/enroll", obj{"name": name}, &out); err != nil {
			return err
		}
		if !c.emit(out) {
			n := sub(out, "node")
			fmt.Fprintf(c.out, "本机已登记为出口节点 %s（%s）。之后开机自动上线，不需要主密码\n", str(n, "name"), str(n, "id"))
		}
		return nil
	case "remove":
		if len(args) != 2 {
			return usageError("写法是 node remove <ID 或名称>")
		}
		var out obj
		if err := c.call("GET", "/nodes", nil, &out); err != nil {
			return err
		}
		id, err := pick(list(out, "nodes"), args[1], "节点")
		if err != nil {
			return err
		}
		if err := c.call("DELETE", "/nodes/"+url.PathEscape(id), nil, nil); err != nil {
			return err
		}
		fmt.Fprintln(c.out, "已移除节点", id)
		return nil
	}
	return usageError("不认识的子命令 " + args[0])
}

// ---- client ----

func cmdClient(c *cli, args []string) error {
	if len(args) == 0 {
		args = []string{"list"}
	}
	switch args[0] {
	case "add":
		if strings.TrimSpace(c.name) == "" {
			return usageError("写法是 client add -name 名称 [-scopes node,config,sessions,files] [-days N]")
		}
		body := obj{"name": c.name, "days": c.days}
		if strings.TrimSpace(c.scopes) != "" {
			scopes := []string{}
			for _, sc := range strings.Split(c.scopes, ",") {
				if sc = strings.TrimSpace(sc); sc != "" {
					scopes = append(scopes, sc)
				}
			}
			body["scopes"] = scopes
		}
		var out obj
		if err := c.call("POST", "/clients", body, &out); err != nil {
			return err
		}
		if c.emit(out) {
			return nil
		}
		cl := sub(out, "client")
		_, _ = fmt.Fprintf(c.out, "已签发客户端 %s（%s），范围 %s", str(cl, "name"), str(cl, "id"), scopeText(cl))
		if e := str(cl, "expires"); e != "" {
			_, _ = fmt.Fprintf(c.out, "，到期 %s", localTime(e))
		}
		_, _ = fmt.Fprintln(c.out)
		_, _ = fmt.Fprintln(c.out, "令牌只显示这一次，请妥善保存；24 小时内要在客户端上执行 webssh-client join：")
		_, _ = fmt.Fprintln(c.out, str(out, "token"))
		switch str(out, "relay") {
		case "unsupported":
			_, _ = fmt.Fprintln(c.out, "注意：Relay 版本过旧，不支持子令牌，客户端只能直连（需要 config set client-listen）。请升级 Relay")
		case "none":
			_, _ = fmt.Fprintln(c.out, "注意：没有配置 Relay，客户端只能直连（需要 config set client-listen）")
		}
		return nil
	case "list":
		var out obj
		if err := c.call("GET", "/clients", nil, &out); err != nil {
			return err
		}
		if c.emit(out) {
			return nil
		}
		items := list(out, "clients")
		if len(items) == 0 {
			_, _ = fmt.Fprintln(c.out, "还没有客户端。用 webssh-agent client add -name 名称 签发一个令牌")
			return nil
		}
		tw := c.table()
		_, _ = fmt.Fprintln(tw, "ID\t名称\t范围\t状态\t出口节点\tRelay\t最后连接\t主机\t到期")
		for _, it := range items {
			nodeText := "-"
			if nd := sub(it, "node"); nd != nil {
				switch {
				case truthy(nd, "enrolled"):
					nodeText = "已登记"
				case truthy(nd, "pending"):
					nodeText = "等待解锁后登记"
				default:
					nodeText = "未登记"
				}
			}
			state := map[string]string{"pending": "待加入", "active": "已加入"}[str(it, "state")]
			seen, exp := "-", "不过期"
			if v := str(it, "lastSeen"); v != "" {
				seen = localTime(v)
			}
			if v := str(it, "expires"); v != "" {
				exp = localTime(v)
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", str(it, "id"), str(it, "name"), scopeText(it), state, nodeText, str(it, "relay"), seen, str(it, "host"), exp)
		}
		return tw.Flush()
	case "revoke":
		if len(args) != 2 {
			return usageError("写法是 client revoke <ID 或名称>")
		}
		var out obj
		if err := c.call("GET", "/clients", nil, &out); err != nil {
			return err
		}
		id, err := pick(list(out, "clients"), args[1], "客户端")
		if err != nil {
			return err
		}
		if err := c.call("DELETE", "/clients/"+url.PathEscape(id), nil, nil); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(c.out, "已吊销客户端", id)
		return nil
	}
	return usageError("不认识的子命令 " + args[0])
}

func scopeText(o obj) string {
	var parts []string
	if l, ok := o["scopes"].([]any); ok {
		for _, x := range l {
			parts = append(parts, fmt.Sprint(x))
		}
	}
	return strings.Join(parts, ",")
}

// pick 按 ID、名称或 ID 的前缀在 items 里找一项，返回它的 ID。
func pick(items []obj, key, what string) (string, error) {
	var byPrefix []string
	for _, it := range items {
		id := str(it, "id")
		if id == key || str(it, "name") == key {
			return id, nil
		}
		if strings.HasPrefix(id, key) {
			byPrefix = append(byPrefix, id)
		}
	}
	switch len(byPrefix) {
	case 1:
		return byPrefix[0], nil
	case 0:
		return "", fmt.Errorf("没有这个%s：%s", what, key)
	}
	return "", fmt.Errorf("%s 对应不止一个%s，写完整一些", key, what)
}

// ---- sessions ----

func cmdSessions(c *cli, args []string) error {
	var out obj
	if err := c.call("GET", "/sessions", nil, &out); err != nil {
		return err
	}
	sessions := list(out, "sessions")
	if len(args) > 0 {
		if args[0] != "close" || len(args) != 2 {
			return usageError("写法是 sessions close <ID>")
		}
		id, err := pick(sessions, args[1], "会话")
		if err != nil {
			return err
		}
		if err := c.call("DELETE", "/sessions/"+url.PathEscape(id), nil, nil); err != nil {
			return err
		}
		fmt.Fprintln(c.out, "已关闭会话", id)
		return nil
	}
	if c.emit(out) {
		return nil
	}
	if len(sessions) == 0 {
		fmt.Fprintln(c.out, "没有会话")
		return nil
	}
	sort.Slice(sessions, func(i, j int) bool { return str(sessions[i], "createdAt") < str(sessions[j], "createdAt") })
	tw := c.table()
	fmt.Fprintln(tw, "ID\t标题\t路径\t创建时间\t查看中\t状态")
	for _, s := range sessions {
		path := str(s, "path")
		if n := str(s, "pathName"); n != "" {
			path = "经 " + n
			if via := str(s, "via"); via != "" {
				path += " · " + via
			}
		}
		state := "运行中"
		switch {
		case truthy(s, "exited") && str(s, "exitError") != "":
			state = "已中断：" + str(s, "exitError")
		case truthy(s, "exited"):
			state = "已退出 " + str(s, "exitCode")
		case str(s, "notice") != "":
			state = str(s, "notice")
		}
		title := str(s, "title")
		if str(s, "kind") == "files" {
			title += "（文件）"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", str(s, "id"), title, path, localTime(str(s, "createdAt")), str(s, "attached"), state)
	}
	return tw.Flush()
}

// ---- logs ----

func cmdLogs(c *cli, _ []string) error {
	q := url.Values{}
	if c.level != "" {
		q.Set("level", c.level)
	}
	if c.component != "" {
		q.Set("component", c.component)
	}
	if c.machine != "" {
		q.Set("machine", c.machine)
	}
	if c.fileLogs {
		q.Set("source", "files")
	}
	after := int64(0)
	first := true
	for {
		q.Set("after", strconv.FormatInt(after, 10))
		var out struct {
			Entries []obj `json:"entries"`
			Last    int64 `json:"last"`
		}
		if err := c.call("GET", "/logs?"+q.Encode(), nil, &out); err != nil {
			return err
		}
		if out.Last < after {
			// Agent 重启过，序号从头开始。
			after = 0
			continue
		}
		entries := out.Entries
		if first && c.lines > 0 && len(entries) > c.lines {
			entries = entries[len(entries)-c.lines:]
		}
		first = false
		for _, e := range entries {
			if c.asJSON {
				json.NewEncoder(c.out).Encode(e)
				continue
			}
			at := ""
			if m := cmpStr(str(e, "machineName"), str(e, "machine")); m != "" && c.machine == "" {
				at = "<" + m + "> "
			}
			fmt.Fprintf(c.out, "%s %-5s [%s] %s%s\n", localTime(str(e, "time")), strings.ToUpper(str(e, "level")), str(e, "component"), at, str(e, "msg"))
		}
		after = out.Last
		if !c.follow {
			return nil
		}
		time.Sleep(time.Second)
	}
}

// ---- update ----

func cmdUpdate(c *cli, args []string) error {
	if len(args) == 0 {
		args = []string{"status"}
	}
	switch args[0] {
	case "status":
		var up obj
		if err := c.call("GET", "/update", nil, &up); err != nil {
			return err
		}
		if c.emit(up) {
			return nil
		}
		fmt.Fprintf(c.out, "当前版本 %s。%s\n", str(up, "current"), updateLine(up))
		if rb := str(up, "rolledBack"); rb != "" {
			fmt.Fprintf(c.out, "版本 %s 安装后起不来，已回滚\n", rb)
		}
		return nil
	case "check", "apply":
		if err := c.call("POST", "/update/"+args[0], obj{}, nil); err != nil {
			return err
		}
		return c.followUpdate(args[0] == "apply")
	}
	return usageError("不认识的子命令 " + args[0])
}

// followUpdate 跟着更新任务打印日志，直到它结束。安装任务中途 Agent 会重启，
// 这段时间连不上不算失败。
func (c *cli) followUpdate(restarts bool) error {
	after := 0
	var lostSince time.Time
	for {
		var up obj
		err := c.call("GET", "/update?after="+strconv.Itoa(after), nil, &up)
		if err != nil {
			var nr *notRunningError
			if !restarts || !errors.As(err, &nr) {
				return err
			}
			if lostSince.IsZero() {
				lostSince = time.Now()
			} else if time.Since(lostSince) > 90*time.Second {
				return errors.New("Agent 重启后 90 秒没有回来，看一下 " + filepath.Join(c.dataDir, "agent.log"))
			}
			time.Sleep(time.Second)
			continue
		}
		lostSince = time.Time{}
		task := sub(up, "task")
		if task == nil {
			return errors.New("没有更新任务")
		}
		for _, l := range list(task, "logs") {
			fmt.Fprintf(c.errw, "%s %s\n", localTime(str(l, "time")), str(l, "msg"))
			if seq, ok := l["seq"].(float64); ok && int(seq) > after {
				after = int(seq)
			}
		}
		switch str(task, "state") {
		case "succeeded":
			if !c.emit(up) {
				fmt.Fprintf(c.out, "当前版本 %s。%s\n", str(up, "current"), updateLine(up))
			}
			return nil
		case "failed":
			return errors.New(str(task, "error"))
		case "canceled":
			return errors.New("任务已取消")
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// ---- diag / ping ----

// probeLine 把一次分段探测写成一行。
func probeLine(p obj) string {
	if p == nil {
		return "没有探测"
	}
	line := str(p, "verdict")
	if truthy(p, "ok") {
		line += fmt.Sprintf("（解析 %d，连接 %d，握手 %d，首字节 %d 毫秒", num(p, "dnsMs"), num(p, "connectMs"), num(p, "tlsMs"), num(p, "firstByteMs"))
		if truthy(p, "proxied") {
			line += "，经代理"
		}
		line += "）"
	}
	return line
}

// cmdDiag 现探测一次 Vaultwarden（用 Relay 时还有 Relay），再输出诊断页的全部内容。
func cmdDiag(c *cli, _ []string) error {
	var out, tmp obj
	if err := c.call("GET", "/diag", nil, &out); err != nil {
		return err
	}
	relayMode := str(out, "transport") == "relay"
	// 探测失败不影响其余内容的输出：结果已经记在诊断里了。
	c.call("POST", "/diag/vault", obj{}, &tmp)
	if relayMode && truthy(sub(out, "relay"), "configured") {
		c.call("POST", "/diag/relay", obj{}, &tmp)
	}
	if err := c.call("GET", "/diag", nil, &out); err != nil {
		return err
	}
	if c.emit(out) {
		return nil
	}
	tw := c.table()
	v := sub(out, "vault")
	fmt.Fprintf(tw, "Vaultwarden\t%s\n", str(v, "url"))
	fmt.Fprintf(tw, "  探测\t%s\n", probeLine(sub(v, "probe")))
	if rp := sub(sub(v, "probe"), "relay"); rp != nil {
		fmt.Fprintf(tw, "  备用线路\t%s\n", str(rp, "verdict"))
	}
	if str(sub(v, "probe"), "via") == "relay" {
		fmt.Fprintln(tw, "  当前线路\t经 Relay 中转")
	}
	switch {
	case !truthy(v, "unlocked"):
		fmt.Fprintln(tw, "  保险库\t已锁定")
	case truthy(v, "online"):
		fmt.Fprintf(tw, "  保险库\t在线，上次同步 %s，用了 %d 毫秒\n", localTime(str(v, "lastSync")), num(v, "lastSyncMs"))
	default:
		fmt.Fprintf(tw, "  保险库\t离线只读。%s\n", str(v, "offlineReason"))
	}
	if relayMode {
		rl := sub(out, "relay")
		fmt.Fprintf(tw, "传输方式\t自建 Relay %s\n", str(rl, "url"))
		if !truthy(rl, "configured") {
			fmt.Fprintln(tw, "  Relay\t还没有配置")
		} else {
			p := sub(rl, "probe")
			fmt.Fprintf(tw, "  探测\t%s\n", probeLine(p))
			if str(p, "version") != "" {
				fmt.Fprintf(tw, "  版本\t%s，协议 %s，在线节点 %s 个\n", str(p, "version"), str(p, "proto"), str(p, "nodesOnline"))
			}
			ws := map[string]string{"ok": "能过", "failed": "HTTP 正常但出口节点的控制连接连不上，检查 Relay 前面的反向代理有没有放行 WebSocket", "unknown": "还不知道，探测一个节点（webssh-agent ping）就知道了"}[str(rl, "websocket")]
			fmt.Fprintf(tw, "  WebSocket\t%s\n", ws)
			if ex := sub(rl, "exit"); ex != nil {
				line := "不在线 " + str(ex, "error")
				if truthy(ex, "connected") {
					line = "在线，隧道 " + str(ex, "tunnels") + " 条"
				}
				fmt.Fprintf(tw, "  本机出口节点\t%s，%s\n", str(ex, "name"), line)
			}
		}
	} else {
		tn := sub(out, "tailnet")
		fmt.Fprintf(tw, "传输方式\tTailscale，%s\n", tailnetLine(sub(tn, "status")))
		if d := sub(tn, "diag"); d != nil {
			nat := map[string]string{"easy": "容易打洞", "hard": "对称型，难打洞"}[str(d, "nat")]
			fmt.Fprintf(tw, "  NAT\t%s\n", nat)
			fmt.Fprintf(tw, "  UDP / IPv4 / IPv6\t%s / %s / %s\n", yesNo(truthy(d, "udp")), yesNo(truthy(d, "ipv4")), yesNo(truthy(d, "ipv6")))
			fmt.Fprintf(tw, "  公网地址\t%s %s\n", str(d, "publicV4"), str(d, "publicV6"))
			fmt.Fprintf(tw, "  最近的中继\t%s\n", str(d, "derp"))
			fmt.Fprintf(tw, "  探测时间\t%s\n", localTime(str(d, "checked")))
		} else {
			fmt.Fprintln(tw, "  网络探测\t还没有结果")
		}
	}
	tw.Flush()
	if nodes := list(out, "nodes"); len(nodes) > 0 {
		fmt.Fprintln(c.out)
		tw = c.table()
		fmt.Fprintln(tw, "节点\t地址\t在线\t路径\t对端\t说明")
		for _, n := range nodes {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", str(n, "name"), str(n, "addr"), yesNo(truthy(n, "online")), str(n, "path"), str(n, "endpoint"), str(n, "note"))
		}
		tw.Flush()
	}
	return nil
}

func cmdPing(c *cli, args []string) error {
	if len(args) != 1 {
		return usageError("写法是 ping <节点名称、ID 或地址>")
	}
	var diag obj
	if err := c.call("GET", "/diag", nil, &diag); err != nil {
		return err
	}
	var target obj
	for _, n := range list(diag, "nodes") {
		if args[0] == str(n, "name") || args[0] == str(n, "id") || (str(n, "addr") != "" && args[0] == str(n, "addr")) {
			target = n
		}
	}
	if target == nil {
		return fmt.Errorf("没有这个节点：%s。用 webssh-agent diag 看有哪些", args[0])
	}
	var res obj
	if err := c.call("POST", "/diag/ping", obj{"id": str(target, "id"), "addr": str(target, "addr")}, &res); err != nil {
		return err
	}
	if c.emit(res) {
		return nil
	}
	line := str(target, "name") + "：路径 " + str(res, "path")
	if ep := str(res, "endpoint"); ep != "" {
		line += " " + ep
	}
	if _, ok := res["latencyMs"]; ok {
		line += fmt.Sprintf("，延迟 %d 毫秒", num(res, "latencyMs"))
	}
	if _, ok := res["tunnelMs"]; ok {
		line += fmt.Sprintf("；隧道往返 %d 毫秒", num(res, "tunnelMs"))
		if truthy(res, "reused") {
			line += "（用的是已有的隧道）"
		} else {
			line += fmt.Sprintf("（隧道是新建的，用了 %d 毫秒）", num(res, "setupMs"))
		}
	}
	if te := str(res, "tunnelError"); te != "" {
		line += "；网络通，但隧道没建成：" + te
	}
	fmt.Fprintln(c.out, line)
	return nil
}
