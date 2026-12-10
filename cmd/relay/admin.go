package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/xuebkgithub/webssh/internal/clitable"
	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/update"
)

// 管理接口和管理命令。约定见 docs/命令行与文件管理方案.md 第 3 节。
//
// 管理接口是数据目录里的本机套接字 relay.sock（0600），不经网络端口，也不要令牌：
// 能连上它的只有容器里和 Relay 同一个用户的进程（docker compose exec）。
// 用户管理（/users）也在这里：能建用户、拿到令牌的只有这台机器上运行 Relay 的那个用户。

const (
	exitOK         = 0
	exitFailed     = 1
	exitNotRunning = 2
)

func socketPath(dataDir string) string { return filepath.Join(dataDir, "relay.sock") }

// serveAdmin 开始监听管理接口，返回停止它的函数。
func serveAdmin(dataDir string, srv *relay.Server, log *slog.Logger) (stop func(), err error) {
	path := socketPath(dataDir)
	if len(path) > 100 {
		return nil, errors.New("数据目录的路径太长，放不下套接字")
	}
	// 上次运行留下的套接字文件已经没有人在听，删掉才能重新绑定。
	os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	os.Chmod(path, 0o600)
	var rotate sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, srv.Stats())
	})
	mux.HandleFunc("GET /token", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"token": srv.Token()})
	})
	mux.HandleFunc("POST /token/rotate", func(w http.ResponseWriter, r *http.Request) {
		rotate.Lock()
		defer rotate.Unlock()
		token, err := rotateToken(dataDir)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"message": err.Error()})
			return
		}
		srv.SetToken(token)
		writeJSON(w, http.StatusOK, map[string]any{"token": token})
	})
	mux.HandleFunc("GET /users", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"users": srv.ListUsers()})
	})
	mux.HandleFunc("POST /users", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Email string `json:"email"`
			Note  string `json:"note"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
			writeAdminErr(w, http.StatusBadRequest, "BAD_REQUEST", "请求内容不是 JSON")
			return
		}
		if utf8.RuneCountInString(in.Note) > 200 || strings.ContainsFunc(in.Note, unicode.IsControl) {
			writeAdminErr(w, http.StatusBadRequest, "BAD_REQUEST", "备注不超过 200 个字符，不能有换行这类控制字符")
			return
		}
		u, token, err := srv.AddUser(in.Email, in.Note)
		if err != nil {
			writeUserErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"email": u.Email, "token": token})
	})
	mux.HandleFunc("POST /users/{email}/disable", func(w http.ResponseWriter, r *http.Request) {
		if err := srv.DisableUser(r.PathValue("email")); err != nil {
			writeUserErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sharedToken": srv.Stats().SharedToken})
	})
	mux.HandleFunc("POST /users/{email}/enable", func(w http.ResponseWriter, r *http.Request) {
		if err := srv.EnableUser(r.PathValue("email")); err != nil {
			writeUserErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /users/{email}/reset", func(w http.ResponseWriter, r *http.Request) {
		token, err := srv.ResetUser(r.PathValue("email"))
		if err != nil {
			writeUserErr(w, err)
			return
		}
		email, _ := relay.NormalizeEmail(r.PathValue("email"))
		writeJSON(w, http.StatusOK, map[string]any{"email": email, "token": token, "sharedToken": srv.Stats().SharedToken})
	})
	mux.HandleFunc("DELETE /users/{email}", func(w http.ResponseWriter, r *http.Request) {
		if err := srv.RemoveUser(r.PathValue("email")); err != nil {
			writeUserErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sharedToken": srv.Stats().SharedToken})
	})
	hs := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go hs.Serve(ln)
	log.Info("管理接口已监听", "socket", path)
	return func() {
		hs.Close()
		os.Remove(path)
	}, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeAdminErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"code": code, "message": msg})
}

// writeUserErr 把用户表的错误转成应答。
func writeUserErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, relay.ErrBadEmail):
		writeAdminErr(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
	case errors.Is(err, relay.ErrUserExists):
		writeAdminErr(w, http.StatusConflict, "USER_EXISTS", err.Error())
	case errors.Is(err, relay.ErrUserNotFound):
		writeAdminErr(w, http.StatusNotFound, "NOT_FOUND", err.Error())
	default:
		writeAdminErr(w, http.StatusInternalServerError, "INTERNAL", err.Error())
	}
}

// rotateToken 生成新令牌并写回 relay.toml。令牌来自环境变量时拒绝：写了文件也不生效。
func rotateToken(dataDir string) (string, error) {
	if os.Getenv("WEBSSH_RELAY_TOKEN") != "" {
		return "", errors.New("令牌来自环境变量 WEBSSH_RELAY_TOKEN，不能在这里更换。改环境变量后重启，或去掉它改用 relay.toml")
	}
	token := newToken()
	if err := writeToken(filepath.Join(dataDir, "relay.toml"), token); err != nil {
		return "", fmt.Errorf("写不了 relay.toml，令牌没有更换: %w", err)
	}
	return token, nil
}

// writeToken 把 relay.toml 里的 token 一项换成新值，其余的行原样保留。先写临时文件再改名。
func writeToken(path, token string) error {
	return setKey(path, "token", `"`+token+`"`)
}

// ---- 命令 ----

func printHelp(w io.Writer) {
	fmt.Fprint(w, `webssh-relay：WebSSH 的中继。

  webssh-relay [-data 目录]    运行
  webssh-relay healthcheck     探测本机服务，供容器健康检查用
  webssh-relay status          版本、在线节点、隧道连接数、各来源地址的占用
  webssh-relay token show      查看令牌
  webssh-relay token rotate    更换令牌并写回 relay.toml，立即生效；已有的连接保留
  webssh-relay user list       多人共用时的用户：邮箱、状态、在线节点数
  webssh-relay user add <邮箱> [-note 备注]
                               建一个用户并显示它的令牌（只显示这一次），交给这个账号
                               填进 Agent 的“设置 → 节点与中继”
  webssh-relay user disable|enable <邮箱>
                               停用、重新启用；停用时断开这个用户的全部连接
  webssh-relay user reset <邮箱>
                               换一个令牌并断开这个用户的全部连接（令牌泄露时用）
  webssh-relay user remove <邮箱>
                               删除用户并断开他的全部连接
  webssh-relay config check    检查 relay.toml 和环境变量，列出生效的值和来源
  webssh-relay cert generate [-host 主机名或IP,...] [-days 天数] [-force]
                               在数据目录里生成中继端口用的自签证书 tls.crt 和私钥 tls.key，
                               打印证书公钥的指纹和要写进 relay.toml 的两行。不需要 Relay 在运行
  webssh-relay cert show       显示证书（tls_cert 指向的，没有配置时是数据目录里的 tls.crt）的
                               主机名、有效期和指纹，Agent 确认指纹时拿它核对
  webssh-relay install         装成 systemd 系统服务并启动（Linux，要 root）。可以重复运行，
                               升级、改配置都是它：没写的参数不动已有的配置
  webssh-relay install-info    安装记录：版本、数据目录、install 建了什么、每次改了什么
  webssh-relay update          更新到最新版本并重启服务，起不来就换回去（要 root）。
                               -check 只看有没有新版本；-mirrors、-proxy 这一次用的下载方式
  webssh-relay uninstall       停止并移除系统服务，数据目录留着；-purge 连数据一起删
  webssh-relay -version        显示版本

install 的参数:
  -port <端口>                 只换监听端口，地址部分不变
  -listen <地址:端口>          每个配置项都有同名的参数（下划线写成短横线）：
  -admin-listen  -admin-token  -admin-on-relay-port
  -token  -shared-token  -max-connections  -max-connections-per-source  -idle-minutes
  -trusted-proxy  -check-update  -update-mirrors  -update-proxy
  -vault-upstream  -vault-max-connections  -tls-cert  -tls-key
  -config <文件>               把文件里的项合并进 relay.toml（格式相同）；参数优先于它
  -data <目录>                 数据目录。不写沿用上一次安装的
  -reset-unit                  服务配置被手工改过时也重写（先备份）；默认留着不动
  配置项的说明见数据目录里的 relay.toml.example。

通用参数: -data <数据目录>  -json（输出 JSON）
数据目录: 环境变量 WEBSSH_RELAY_DATA；装成系统服务的机器上是安装时用的那个（默认
          /var/lib/webssh-relay）；镜像里是 /data
退出码: 0 成功，1 失败，2 Relay 没有在运行

在容器里执行：docker compose exec webssh /app/webssh-relay status
装成系统服务的机器上用 root 执行：sudo webssh-relay status
`)
}

var errNotRunning = errors.New("Relay 没有在运行，或者它的管理接口不可用（看启动日志）")

// errUsage 表示命令的写法不对。
var errUsage = errors.New("命令的写法不对")

type relayCLI struct {
	dataDir string
	asJSON  bool
	note    string // user add 的 -note
	out     io.Writer
	// errOut 是写给人看的说明去的地方，nil 表示标准错误。
	errOut io.Writer
}

func (c *relayCLI) hint(text string) {
	w := c.errOut
	if w == nil {
		w = os.Stderr
	}
	_, _ = fmt.Fprintln(w, text)
}

func runCLI(name string, args []string) int {
	if name == "help" {
		printHelp(os.Stdout)
		return exitOK
	}
	c := &relayCLI{out: os.Stdout}
	fs := flag.NewFlagSet("webssh-relay "+name, flag.ContinueOnError)
	fs.Usage = func() { printHelp(os.Stderr) }
	fs.StringVar(&c.dataDir, "data", defaultDataDir(), "数据目录")
	fs.BoolVar(&c.asJSON, "json", false, "输出 JSON")
	fs.StringVar(&c.note, "note", "", "user add 的备注")
	// 允许选项写在位置参数后面。
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return exitFailed
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	// root 管理以别的用户运行的 Relay 时，换成那个用户再做：写出来的 relay.toml 它才读得了。
	if err := becomeOwner(c.dataDir); err != nil {
		fmt.Fprintln(os.Stderr, "失败:", err)
		return exitFailed
	}
	var err error
	switch {
	case name == "status" && len(pos) == 0:
		err = c.status()
	case name == "token" && len(pos) == 1 && pos[0] == "show":
		err = c.tokenShow()
	case name == "token" && len(pos) == 1 && pos[0] == "rotate":
		err = c.tokenRotate()
	case name == "config" && len(pos) == 1 && pos[0] == "check":
		err = c.configCheck()
	case name == "user":
		err = c.userCmd(pos)
	default:
		err = errUsage
	}
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, errUsage):
		printHelp(os.Stderr)
		return exitFailed
	case errors.Is(err, errNotRunning):
		fmt.Fprintln(os.Stderr, err)
		return exitNotRunning
	}
	fmt.Fprintln(os.Stderr, "失败:", err)
	return exitFailed
}

// call 调用运行中的 Relay 的管理接口。
func (c *relayCLI) call(method, path string, out any) error {
	return c.send(method, path, nil, out)
}

// send 和 call 一样，另外带一个 JSON 请求体（in 为 nil 时不带）。
func (c *relayCLI) send(method, path string, in, out any) error {
	socket := socketPath(c.dataDir)
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}}
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, "http://relay"+path, body)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		var ne *net.OpError
		if errors.As(err, &ne) && ne.Op == "dial" {
			if errors.Is(ne.Err, os.ErrPermission) {
				return errors.New("没有权限连接 Relay 的管理接口，要用运行 Relay 的那个用户执行")
			}
			return errNotRunning
		}
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Message != "" {
			return errors.New(e.Message)
		}
		return fmt.Errorf("管理接口返回 %d", resp.StatusCode)
	}
	return json.Unmarshal(raw, out)
}

func (c *relayCLI) emit(v any) bool {
	if !c.asJSON {
		return false
	}
	enc := json.NewEncoder(c.out)
	enc.SetIndent("", "  ")
	enc.Encode(v)
	return true
}

func (c *relayCLI) status() error {
	var st relay.Stats
	if err := c.call("GET", "/status", &st); err != nil {
		if errors.Is(err, errNotRunning) && c.asJSON {
			c.emit(map[string]any{"running": false})
		}
		return err
	}
	if c.asJSON {
		raw, _ := json.Marshal(st)
		var m map[string]any
		json.Unmarshal(raw, &m)
		m["running"] = true
		c.emit(m)
		return nil
	}
	tw := clitable.New(c.out)
	ver := st.Version
	if st.Latest != "" && st.Latest != st.Version {
		ver += "（有新版本 " + st.Latest + "）"
	}
	fmt.Fprintf(tw, "版本\t%s\n", ver)
	fmt.Fprintf(tw, "已运行\t%s\n", time.Since(st.Started).Round(time.Second))
	fmt.Fprintf(tw, "隧道连接\t%d / %d\n", st.Connections, st.MaxConnections)
	per := "不限"
	if st.MaxPerSource > 0 {
		per = fmt.Sprint(st.MaxPerSource)
	}
	fmt.Fprintf(tw, "每个来源的上限\t%s\n", per)
	switch st.Vault {
	case relay.VaultPipe:
		fmt.Fprintf(tw, "保险库中转\t盲管道，%d / %d\n", st.VaultConnections, st.VaultMaxConnections)
	case relay.VaultHTTP:
		fmt.Fprintf(tw, "保险库中转\t反向代理，%d / %d\n", st.VaultConnections, st.VaultMaxConnections)
	default:
		fmt.Fprintf(tw, "保险库中转\t没有开启\n")
	}
	_, _ = fmt.Fprintf(tw, "用户\t%d\n", st.Users)
	if st.SharedToken {
		_, _ = fmt.Fprintf(tw, "共享令牌\t接受\n")
	} else {
		_, _ = fmt.Fprintf(tw, "共享令牌\t不接受\n")
	}
	fmt.Fprintf(tw, "在线节点\t%d\n", len(st.Nodes))
	tw.Flush()
	if len(st.Nodes) > 0 {
		fmt.Fprintln(c.out)
		tw = clitable.New(c.out)
		_, _ = fmt.Fprintln(tw, "节点\t用户\t版本\t来源地址\t上线时间")
		for _, n := range st.Nodes {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", n.ID, cmp(n.User, "共享令牌"), cmp(n.Version, "-"), n.IP, n.Since.Local().Format("2006-01-02 15:04:05"))
		}
		tw.Flush()
	}
	if len(st.Sources) > 0 {
		fmt.Fprintln(c.out)
		tw = clitable.New(c.out)
		fmt.Fprintln(tw, "来源地址\t占用的连接")
		srcs := make([]string, 0, len(st.Sources))
		for s := range st.Sources {
			srcs = append(srcs, s)
		}
		sort.Strings(srcs)
		for _, s := range srcs {
			fmt.Fprintf(tw, "%s\t%d\n", s, st.Sources[s])
		}
		tw.Flush()
	}
	return nil
}

func (c *relayCLI) tokenShow() error {
	var out struct {
		Token string `json:"token"`
	}
	err := c.call("GET", "/token", &out)
	if errors.Is(err, errNotRunning) {
		// 没在运行时读配置：这是下次启动会用的令牌。
		s, _, _, lerr := loadFrom(c.dataDir, false)
		if lerr != nil {
			return lerr
		}
		out.Token = s.Token
		fmt.Fprintln(os.Stderr, "Relay 没有在运行，下面是配置里的令牌")
	} else if err != nil {
		return err
	}
	if !c.emit(out) {
		fmt.Fprintln(c.out, out.Token)
	}
	return nil
}

func (c *relayCLI) tokenRotate() error {
	var out struct {
		Token string `json:"token"`
	}
	err := c.call("POST", "/token/rotate", &out)
	running := true
	if errors.Is(err, errNotRunning) {
		running = false
		if out.Token, err = rotateToken(c.dataDir); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if c.emit(out) {
		return nil
	}
	fmt.Fprintln(c.out, out.Token)
	if running {
		fmt.Fprintln(os.Stderr, "新令牌已生效。已有的连接保留，新的连接要用新令牌：在任意一台 Agent 的“设置 → 节点与中继”里把 Relay 的令牌改成它")
	} else {
		fmt.Fprintln(os.Stderr, "新令牌已写入 relay.toml，Relay 下次启动时生效")
	}
	return nil
}

func (c *relayCLI) configCheck() error {
	s, src, _, err := loadFrom(c.dataDir, false)
	mask := func(token string) string {
		if len(token) > 4 {
			return token[:4] + "…（共 " + fmt.Sprint(len(token)) + " 个字符）"
		}
		return token
	}
	// 管理令牌不合格（不足 16 个字符）时一个字符也不显示：显示前 4 个就是显示了一大半。
	maskAdmin := func(token string) string {
		if token != "" && len(token) < 16 {
			return "（共 " + fmt.Sprint(len(token)) + " 个字符，太短）"
		}
		return mask(token)
	}
	token := mask(s.Token)
	values := map[string]any{
		"listen": s.Listen, "token": token, "shared_token": s.SharedToken, "max_connections": s.MaxConnections,
		"max_connections_per_source": s.MaxPerSource, "idle_minutes": s.IdleMinutes,
		"trusted_proxy": s.TrustedProxy, "check_update": s.CheckUpdate,
		"update_mirrors": strings.Join(s.UpdateMirrors, ","), "update_proxy": update.RedactProxy(s.UpdateProxy),
		"vault_upstream": s.VaultUpstream, "vault_max_connections": s.VaultMaxConnections,
		"admin_listen": s.AdminListen, "admin_token": maskAdmin(s.AdminToken), "admin_on_relay_port": s.AdminOnRelayPort,
		"tls_cert": s.TLSCert, "tls_key": s.TLSKey,
	}
	if src["max_connections_per_source"] == srcDefault {
		values["max_connections_per_source"] = 16
	}
	if c.asJSON {
		out := map[string]any{"ok": err == nil, "values": values, "sources": src}
		if err != nil {
			out["error"] = err.Error()
		}
		c.emit(out)
	} else {
		tw := clitable.New(c.out)
		fmt.Fprintln(tw, "配置项\t生效的值\t来源")
		for _, k := range settingKeys {
			fmt.Fprintf(tw, "%s\t%v\t%s\n", k, values[k], src[k])
		}
		tw.Flush()
	}
	if err != nil {
		return err
	}
	if !c.asJSON {
		if s.AdminListen != "" && !loopbackListen(s.AdminListen) {
			c.hint("注意：管理端口 admin_listen 监听的不是本机回环地址。它没有 TLS，只应让本机或容器内部网络访问，不要发布到公网")
		}
		fmt.Fprintln(c.out, "\n配置没有问题")
	}
	return nil
}

// userCmd 是 user 子命令。它们都要 Relay 在运行：用户表由运行中的进程管，
// 离线直接改文件会和它抢着写。
func (c *relayCLI) userCmd(pos []string) error {
	if len(pos) == 1 && pos[0] == "list" {
		return c.userList()
	}
	if len(pos) != 2 {
		return errUsage
	}
	email := pos[1]
	path := "/users/" + url.PathEscape(email)
	type tokenOut struct {
		Email string `json:"email"`
		Token string `json:"token"`
		// 共享令牌是不是还接受。只在撤销类的操作上有意义，见 sharedCaveat。
		SharedToken bool `json:"sharedToken,omitempty"`
	}
	// 共享令牌还接受的时候，撤销一个用户挡不住他换回共享令牌接着用。
	const sharedCaveat = "注意：这个 Relay 还接受共享令牌，知道共享令牌的人仍然可以用它连接。" +
		"要彻底挡住，先 webssh-relay token rotate 换掉共享令牌，全部账号迁移完后在 relay.toml 里写 shared_token = false"
	showToken := func(out tokenOut, what string) error {
		shared := out.SharedToken
		out.SharedToken = false
		if c.emit(out) {
			return nil
		}
		_, _ = fmt.Fprintln(c.out, out.Token)
		c.hint(what + "上面是 " + out.Email + " 的令牌，只显示这一次：交给这个账号，填进任意一台 Agent 的“设置 → 节点与中继”")
		if shared {
			c.hint(sharedCaveat)
		}
		return nil
	}
	var ok struct {
		SharedToken bool `json:"sharedToken"`
	}
	done := func(text string) error {
		if !c.emit(map[string]any{"ok": true}) {
			c.hint(text)
			if ok.SharedToken {
				c.hint(sharedCaveat)
			}
		}
		return nil
	}
	switch pos[0] {
	case "add":
		var out tokenOut
		if err := c.send("POST", "/users", map[string]string{"email": email, "note": c.note}, &out); err != nil {
			return err
		}
		return showToken(out, "用户已创建。")
	case "reset":
		var out tokenOut
		if err := c.call("POST", path+"/reset", &out); err != nil {
			return err
		}
		return showToken(out, "令牌已更换，这个用户原有的连接都已断开（和 token rotate 不同）。")
	case "disable":
		if err := c.call("POST", path+"/disable", &ok); err != nil {
			return err
		}
		return done("已停用，这个用户的连接都已断开")
	case "enable":
		if err := c.call("POST", path+"/enable", &ok); err != nil {
			return err
		}
		return done("已启用，令牌没有变")
	case "remove":
		if err := c.call("DELETE", path, &ok); err != nil {
			return err
		}
		return done("已删除，这个用户的连接都已断开")
	}
	return errUsage
}

func (c *relayCLI) userList() error {
	var out struct {
		Users []relay.UserStat `json:"users"`
	}
	if err := c.call("GET", "/users", &out); err != nil {
		return err
	}
	if c.emit(out) {
		return nil
	}
	if len(out.Users) == 0 {
		c.hint("还没有用户。用 webssh-relay user add <邮箱> 建一个")
		return nil
	}
	tw := clitable.New(c.out)
	_, _ = fmt.Fprintln(tw, "邮箱\t状态\t在线节点\t创建时间\t备注")
	for _, u := range out.Users {
		state := "启用"
		if u.Disabled {
			state = "停用"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n", u.Email, state, u.Nodes, u.Created.Local().Format("2006-01-02 15:04:05"), cmp(u.Note, "-"))
	}
	return tw.Flush()
}
