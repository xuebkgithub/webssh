package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/update"
)

// 不用 Docker 时把 Relay 装成 systemd 系统服务：
//
//	webssh-relay install [-data 目录] [-config 文件] [-port 端口] [-<配置项> 值 ...] [-reset-unit]
//	webssh-relay install-info
//	webssh-relay uninstall [-purge]
//	webssh-relay update            见 update.go
//
// 服务以专门的系统用户运行，不用 root：Relay 是对外的，用不着别的权限。
//
// install 可以重复运行，升级也是它：没有写的参数不改动已有的配置，数据目录沿用上一次的。
// 每次运行前把 relay.toml 备份一份，把这次做了什么记进安装记录（record.go）。

const (
	serviceName = "webssh-relay"
	serviceUser = "webssh-relay"
	// 保留多少份 relay.toml 的备份。
	keepBackups = 10
	// 服务启动后多久之内要能响应。
	startTimeout = 10 * time.Second
)

// 这几个位置是固定的。写成变量是为了测试里能换成临时目录。
var (
	serviceUnit    = "/etc/systemd/system/webssh-relay.service"
	serviceProgram = "/usr/local/bin/webssh-relay"
	serviceDataDir = "/var/lib/webssh-relay"
)

// defaultDataDir 是没有写 -data 时的数据目录：环境变量优先；装成系统服务的机器上是
// 安装记录里的那个；镜像里是 /data。
func defaultDataDir() string {
	if v := os.Getenv("WEBSSH_RELAY_DATA"); v != "" {
		return v
	}
	if rec, _ := loadRecord(); rec != nil && rec.DataDir != "" {
		return rec.DataDir
	}
	if _, err := os.Stat("/data"); err != nil {
		if _, err := os.Stat(serviceDataDir); err == nil {
			return serviceDataDir
		}
	}
	return "/data"
}

// systemdUnit 生成服务的配置。
func systemdUnit(exe, dataDir string) string {
	return `[Unit]
Description=WebSSH Relay
After=network-online.target
Wants=network-online.target

[Service]
User=` + serviceUser + `
Group=` + serviceUser + `
ExecStart=` + strconv.Quote(exe) + ` -data ` + strconv.Quote(dataDir) + `
Restart=always
RestartSec=3
# 监听 1024 以下的端口时要用。
AmbientCapabilities=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths=` + strconv.Quote(dataDir) + `

[Install]
WantedBy=multi-user.target
`
}

// unitDataDir 从服务配置的 ExecStart 里读出数据目录。读不出来时返回空串。
func unitDataDir(unit string) string {
	for _, line := range strings.Split(unit, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecStart=")
		if !ok {
			continue
		}
		_, after, ok := strings.Cut(rest, " -data ")
		if !ok {
			return ""
		}
		after = strings.TrimSpace(after)
		if q, err := strconv.QuotedPrefix(after); err == nil {
			if dir, err := strconv.Unquote(q); err == nil {
				return dir
			}
		}
		dir, _, _ := strings.Cut(after, " ")
		return dir
	}
	return ""
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// 服务配置怎么处理。
const (
	unitWrite = "write" // 写（没有，或者是我们自己写的旧版本）
	unitSame  = "same"  // 已经一样，不用动
	unitKeep  = "keep"  // 被手工改过，留着不动
	unitReset = "reset" // 被手工改过，备份后覆盖（-reset-unit）
)

// decideUnit 决定服务配置怎么处理。existing 是磁盘上现有的，generated 是这次要写的。
// 现有的和我们上次写的不一样，就是被人手工改过：默认留着，不覆盖。
func decideUnit(existing string, exists bool, generated, dataDir string, rec *installRecord, reset bool) (string, error) {
	if !exists {
		return unitWrite, nil
	}
	if existing == generated {
		return unitSame, nil
	}
	ours := false
	if rec != nil && rec.UnitSHA256 != "" {
		ours = sha256Hex(existing) == rec.UnitSHA256
	} else if old := unitDataDir(existing); old != "" {
		// 没有安装记录的旧安装：和当时会写出来的内容比。
		ours = existing == systemdUnit(serviceProgram, old)
	}
	if ours {
		return unitWrite, nil
	}
	if reset {
		return unitReset, nil
	}
	if old := unitDataDir(existing); old != dataDir {
		return "", fmt.Errorf("%s 被手工改过，里面的数据目录是 %q，这次要用的是 %q。\n自己把它改过来，或者加 -reset-unit 让 install 重写（会先备份）", serviceUnit, old, dataDir)
	}
	return unitKeep, nil
}

// installOpts 是 install 的参数。
type installOpts struct {
	dataDir    string            // -data；空表示没有写
	values     map[string]string // 写了的配置项参数：配置项 → 值
	port       string            // -port
	configFile string            // -config
	resetUnit  bool              // -reset-unit
}

// planConfig 算出 install 之后 relay.toml 的内容，不写盘。existing 是现有的内容，没有文件时
// 是空串、exists 为假；fileBody 是 -config 指定的文件的内容。优先级：参数 > -config >
// 现有的 relay.toml > 默认值。返回新内容、改了的配置项、生效的配置；任何一项不对都报错。
func planConfig(existing string, exists bool, fileBody string, o installOpts) (body string, changed []string, s settings, err error) {
	body = existing
	if !exists {
		body = initialConfig(newToken())
	}
	over := map[string]string{}
	for n, line := range strings.Split(fileBody, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k = strings.ToLower(strings.TrimSpace(k))
		if !ok {
			return "", nil, s, fmt.Errorf("%s 第 %d 行不是 “键 = 值”", o.configFile, n+1)
		}
		if !isSettingKey(k) {
			return "", nil, s, fmt.Errorf("%s 第 %d 行: 不认识的配置项 %q", o.configFile, n+1, k)
		}
		over[k] = v
	}
	for k, v := range o.values {
		over[k] = v
	}
	if o.port != "" {
		if _, ok := o.values["listen"]; ok {
			return "", nil, s, errors.New("-port 和 -listen 只写一个：-port 只换端口，-listen 写完整的 地址:端口")
		}
		// 只换端口：地址部分沿用 -config 里的，没有就用现在的。
		cur := defaults()
		if err := parseConfig(body, "relay.toml", &cur, nil); err != nil {
			return "", nil, s, err
		}
		listen := cur.Listen
		if v, ok := over["listen"]; ok {
			listen = unquote(v)
		}
		host, _, err := splitListen(listen)
		if err != nil {
			return "", nil, s, fmt.Errorf("现有的监听地址 %q 不是 地址:端口，用 -listen 写完整的", listen)
		}
		over["listen"] = net.JoinHostPort(host, o.port)
	}
	for _, k := range settingKeys {
		v, ok := over[k]
		if !ok {
			continue
		}
		fv, err := formatValue(k, v)
		if err != nil {
			return "", nil, s, err
		}
		// 先单独查这一项，报错里才说得清是哪个参数。
		probe := defaults()
		if err := probe.apply(k, fv); err != nil {
			return "", nil, s, err
		}
		if next := setKeyIn(body, k, fv); next != body {
			body, changed = next, append(changed, k)
		}
	}
	s = defaults()
	if err := parseConfig(body, "relay.toml", &s, nil); err != nil {
		return "", nil, s, err
	}
	if err := s.validate(); err != nil {
		return "", nil, s, err
	}
	return body, changed, s, nil
}

// backupConfig 把 relay.toml 复制成 relay.toml.bak-<时间>，只留最近 keepBackups 份。
// 内容和最近一份备份相同时不再多存一份。返回备份的文件名，没有存时是空串。
func backupConfig(path string, now time.Time) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	olds, _ := filepath.Glob(path + ".bak-*")
	sort.Strings(olds)
	if n := len(olds); n > 0 {
		if last, err := os.ReadFile(olds[n-1]); err == nil && string(last) == string(b) {
			return "", nil
		}
	}
	name := path + ".bak-" + now.Format("20060102-150405")
	if err := os.WriteFile(name, b, 0o600); err != nil {
		return "", err
	}
	if len(olds) == 0 || olds[len(olds)-1] != name {
		olds = append(olds, name)
	}
	for len(olds) > keepBackups {
		os.Remove(olds[0])
		olds = olds[1:]
	}
	return filepath.Base(name), nil
}

func sh(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func servicePrecheck() error {
	if runtime.GOOS != "linux" {
		return errors.New("install 和 uninstall 只支持 Linux（systemd）。别的系统用 Docker，见 docs/部署与更新.md")
	}
	if os.Geteuid() != 0 {
		return errors.New("要用 root 运行：sudo " + strings.Join(os.Args, " "))
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("这台机器没有 systemd（找不到 systemctl）")
	}
	return nil
}

// placeProgram 把正在运行的这个程序放到固定位置。服务可能正在用旧的那份，所以写到
// 旁边再改名，不在原处改写。
func placeProgram() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(self); err == nil {
		self = real
	}
	if self == serviceProgram {
		return nil
	}
	return copyProgram(self, serviceProgram)
}

// copyProgram 把程序文件 src 复制成 dst：写到旁边再改名。
func copyProgram(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".new"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err == nil {
		err = out.Chmod(0o755)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// ensureUser 建服务用的系统用户。已有就不动，created 为假。
func ensureUser() (created bool, err error) {
	if exec.Command("id", "-u", serviceUser).Run() == nil {
		return false, nil
	}
	shell := "/usr/sbin/nologin"
	if _, err := os.Stat(shell); err != nil {
		shell = "/sbin/nologin"
	}
	return true, sh("useradd", "--system", "--user-group", "--no-create-home", "--home-dir", serviceDataDir, "--shell", shell, serviceUser)
}

// optValue 是一个配置项参数：写了就记进 m。开关类的可以不带值（-trusted-proxy）。
type optValue struct {
	m      map[string]string
	key    string
	isBool bool
}

func (v *optValue) String() string   { return "" }
func (v *optValue) IsBoolFlag() bool { return v != nil && v.isBool }
func (v *optValue) Set(s string) error {
	v.m[v.key] = s
	return nil
}

// flagName 是配置项对应的参数名：下划线换成短横线。
func flagName(key string) string { return strings.ReplaceAll(key, "_", "-") }

func runService(name string, args []string) int {
	fs := flag.NewFlagSet("webssh-relay "+name, flag.ContinueOnError)
	fs.Usage = func() { printHelp(os.Stderr) }
	var err error
	switch name {
	case "install":
		o := installOpts{values: map[string]string{}}
		fs.StringVar(&o.dataDir, "data", "", "数据目录")
		fs.StringVar(&o.configFile, "config", "", "配置文件，里面的项合并进 relay.toml")
		fs.StringVar(&o.port, "port", "", "只换监听端口")
		fs.BoolVar(&o.resetUnit, "reset-unit", false, "服务配置被手工改过时也重写（先备份）")
		for _, k := range settingKeys {
			fs.Var(&optValue{m: o.values, key: k, isBool: boolKeys[k]}, flagName(k), "配置项 "+k+"，写进 relay.toml")
		}
		if code := parseServiceArgs(fs, args); code != exitOK {
			return code
		}
		if err = servicePrecheck(); err == nil {
			err = install(o)
		}
	case "uninstall":
		purge := fs.Bool("purge", false, "连数据目录、安装记录和 install 建的系统用户一起删掉")
		if code := parseServiceArgs(fs, args); code != exitOK {
			return code
		}
		if err = servicePrecheck(); err == nil {
			err = uninstall(*purge)
		}
	case "install-info":
		asJSON := fs.Bool("json", false, "输出 JSON")
		if code := parseServiceArgs(fs, args); code != exitOK {
			return code
		}
		err = installInfo(os.Stdout, *asJSON)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "失败:", err)
		return exitFailed
	}
	return exitOK
}

func parseServiceArgs(fs *flag.FlagSet, args []string) int {
	if err := fs.Parse(args); err != nil {
		return exitFailed
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "多余的参数 %q\n", fs.Arg(0))
		printHelp(os.Stderr)
		return exitFailed
	}
	return exitOK
}

// clearSettingEnv 去掉环境里的 WEBSSH_RELAY_<配置项>，返回去掉了哪些。安装时它们不算数：
// 服务起来时没有这些环境变量，照着它们生成、显示配置只会和实际的对不上。
func clearSettingEnv() []string {
	var cleared []string
	for _, k := range settingKeys {
		name := "WEBSSH_RELAY_" + strings.ToUpper(k)
		if os.Getenv(name) != "" {
			cleared = append(cleared, name)
		}
		os.Unsetenv(name)
	}
	return cleared
}

func install(o installOpts) error {
	now := time.Now()
	ignoredEnv := clearSettingEnv()
	rec, recErr := loadRecord()
	if recErr != nil {
		fmt.Fprintf(os.Stderr, "安装记录 %s 读不了（%v），当作没有\n", recordPath, recErr)
	}
	unitBytes, unitErr := os.ReadFile(serviceUnit)
	unitExists := unitErr == nil
	oldUnit := string(unitBytes)

	// 数据目录：这次写了的 > 环境变量 > 上一次安装用的 > 默认的。
	prevDir := ""
	if rec != nil {
		prevDir = rec.DataDir
	}
	if prevDir == "" && unitExists {
		prevDir = unitDataDir(oldUnit)
	}
	dataDir := cmp(cmp(cmp(o.dataDir, os.Getenv("WEBSSH_RELAY_DATA")), prevDir), serviceDataDir)
	dataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}

	toml := filepath.Join(dataDir, "relay.toml")
	existing, exists := "", false
	if b, err := os.ReadFile(toml); err == nil {
		existing, exists = string(b), true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	fileBody := ""
	if o.configFile != "" {
		b, err := os.ReadFile(o.configFile)
		if err != nil {
			return fmt.Errorf("读 -config 指定的文件: %w", err)
		}
		fileBody = string(b)
	}
	body, changed, s, err := planConfig(existing, exists, fileBody, o)
	if err != nil {
		return err
	}
	generated := systemdUnit(serviceProgram, dataDir)
	unitAct, err := decideUnit(oldUnit, unitExists, generated, dataDir, rec, o.resetUnit)
	if err != nil {
		return err
	}

	// 以上只读不写：参数有错时什么都没动。下面开始改动系统。
	if err := placeProgram(); err != nil {
		return fmt.Errorf("放置程序到 %s: %w", serviceProgram, err)
	}
	userCreated, err := ensureUser()
	if err != nil {
		return fmt.Errorf("建系统用户 %s: %w", serviceUser, err)
	}
	_, statErr := os.Stat(dataDir)
	dirCreated := errors.Is(statErr, os.ErrNotExist)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	backup := ""
	if exists {
		if backup, err = backupConfig(toml, now); err != nil {
			return fmt.Errorf("备份 relay.toml: %w", err)
		}
	}
	if body != existing {
		if err := writeFileAtomic(toml, []byte(body), 0o600); err != nil {
			return err
		}
	}
	if err := writeFileAtomic(toml+".example", []byte(exampleConfig()), 0o600); err != nil {
		return err
	}
	// 目录和里面的东西都交给服务用户；管理套接字是上一次运行留下的话一并交过去。
	if err := sh("chown", "-R", serviceUser+":"+serviceUser, dataDir); err != nil {
		return err
	}
	if err := os.Chmod(dataDir, 0o700); err != nil {
		return err
	}

	unitBackup := ""
	switch unitAct {
	case unitReset:
		unitBackup = serviceUnit + ".bak-" + now.Format("20060102-150405")
		if err := os.WriteFile(unitBackup, unitBytes, 0o644); err != nil {
			return err
		}
		fallthrough
	case unitWrite:
		if err := writeFileAtomic(serviceUnit, []byte(generated), 0o644); err != nil {
			return err
		}
		os.Remove(serviceUnit + ".new")
	case unitSame:
		os.Remove(serviceUnit + ".new")
	case unitKeep:
		// 留着手工改过的那份，把这一版会写的放在旁边供对照。
		if err := writeFileAtomic(serviceUnit+".new", []byte(generated), 0o644); err != nil {
			return err
		}
	}

	// 安装记录在启动服务之前写：服务起不来时，已经做了的改动也有据可查。
	entry := recordEntry{Time: now, Action: actionInstall, To: version, Changed: changed, Backup: backup}
	if rec == nil {
		rec = &installRecord{InstalledAt: now}
		if unitExists {
			// 以前的版本装的，没有留下记录。
			entry.Action, entry.Note = actionReinstall, "这之前的安装没有记录"
		}
	} else {
		entry.From = rec.Version
		switch {
		case rec.Version == version:
			entry.Action = actionReinstall
		case update.Newer(version, rec.Version):
			entry.Action = actionUpgrade
		default:
			entry.Action = actionChange
		}
		if rec.DataDir != "" && rec.DataDir != dataDir {
			entry.Note = "数据目录从 " + rec.DataDir + " 换成 " + dataDir
		}
	}
	// 目录和用户是不是 install 建的，只在第一次知道；之后沿用。换了数据目录则按这一次的算。
	if rec.DataDir != dataDir {
		rec.DataDirCreated = dirCreated
	}
	rec.UserCreated = rec.UserCreated || userCreated
	rec.Version, rec.UpdatedAt = version, now
	rec.DataDir, rec.Program, rec.Unit, rec.User = dataDir, serviceProgram, serviceUnit, serviceUser
	rec.UnitKept = unitAct == unitKeep
	if unitAct != unitKeep {
		rec.UnitSHA256 = sha256Hex(generated)
	}
	if unitAct == unitKeep {
		entry.Note = strings.TrimSpace(entry.Note + " 服务配置被手工改过，没有覆盖")
	} else if unitAct == unitReset {
		entry.Note = strings.TrimSpace(entry.Note + " 服务配置重写，原来的备份为 " + filepath.Base(unitBackup))
	}
	rec.add(entry)
	if err := rec.save(); err != nil {
		return fmt.Errorf("写安装记录 %s: %w", recordPath, err)
	}

	if err := sh("systemctl", "daemon-reload"); err != nil {
		return err
	}
	if err := sh("systemctl", "enable", serviceName); err != nil {
		return err
	}
	if err := sh("systemctl", "restart", serviceName); err != nil {
		return fmt.Errorf("%w\n看日志：journalctl -u %s -n 50", err, serviceName)
	}
	// systemctl 只管把进程拉起来。等它真的在监听了再报成功：端口被占用这类问题在这里就能发现。
	if err := waitHealthy(dataDir, version, startTimeout); err != nil {
		return fmt.Errorf("服务已经启动，但是%v\n配置和程序都已经换好。看日志：journalctl -u %s -n 50", err, serviceName)
	}

	fmt.Printf(`已装成系统服务并启动，开机自动运行。

  版本      %s
  程序      %s
  数据目录  %s
  配置      %s（改动后 systemctl restart %s）
  配置示例  %s（列出全部配置项，每次安装、更新时重写）
  监听      %s
  令牌      %s

把令牌和 Relay 的网址填到任意一台 Agent 的“设置 → 节点与中继”里。
`, version, serviceProgram, dataDir, toml, serviceName, toml+".example", s.Listen, s.Token)
	if len(changed) > 0 {
		fmt.Printf("这次改了的配置项：%s\n", strings.Join(changed, "、"))
	}
	if backup != "" {
		fmt.Printf("原来的 relay.toml 备份为 %s（保留最近 %d 份）\n", filepath.Join(dataDir, backup), keepBackups)
	}
	if missing := missingKeys(body); len(missing) > 0 {
		fmt.Printf("relay.toml 里没有提到这些配置项，用的是默认值，写法见配置示例：%s\n", strings.Join(missing, "、"))
	}
	if len(ignoredEnv) > 0 {
		fmt.Printf("\n注意：环境变量 %s 在安装时不算数（服务运行时没有它们）。要改配置用参数或 -config。\n", strings.Join(ignoredEnv, "、"))
	}
	switch unitAct {
	case unitKeep:
		fmt.Printf("\n注意：%s 被手工改过，这次没有覆盖。这一版会写的内容放在 %s，可以对照：\n  diff %s %s\n要让 install 重写，加 -reset-unit（会先备份）。以后要加自己的设置，建议写到 %s.d/ 里，install 不碰那里。\n",
			serviceUnit, serviceUnit+".new", serviceUnit, serviceUnit+".new", serviceUnit)
	case unitReset:
		fmt.Printf("\n%s 已重写，原来的备份为 %s\n", serviceUnit, unitBackup)
	}
	if prevDir != "" && prevDir != dataDir {
		fmt.Printf("\n注意：数据目录从 %s 换成了 %s，原来目录里的配置和令牌没有带过来。\n", prevDir, dataDir)
	}
	if host, _, _ := splitListen(s.Listen); host == "127.0.0.1" || host == "localhost" || host == "::1" {
		fmt.Println("\n现在只有本机能连。前面接 cloudflared 或反向代理；要让别的机器直接连，重新运行 install -listen 0.0.0.0:8080。")
	}
	fmt.Printf(`
  sudo webssh-relay status          在线节点和连接数
  sudo webssh-relay token rotate    更换令牌
  sudo webssh-relay update          更新到最新版本
  webssh-relay install-info         这台机器上的安装记录
  journalctl -u %s -f     看日志
`, serviceName)
	return nil
}

// missingKeys 列出模板里有、body 里没有提到（注释里也没有）的配置项。
func missingKeys(body string) []string {
	have := mentionedKeys(body)
	var out []string
	for _, k := range settingKeys {
		if !have[k] {
			out = append(out, k)
		}
	}
	return out
}

func uninstall(purge bool) error {
	rec, _ := loadRecord()
	unitBytes, unitErr := os.ReadFile(serviceUnit)
	if errors.Is(unitErr, os.ErrNotExist) && !purge {
		return errors.New("没有装过（找不到 " + serviceUnit + "）。要清掉留下的数据目录和安装记录，用 uninstall -purge")
	}
	dataDir := serviceDataDir
	if rec != nil && rec.DataDir != "" {
		dataDir = rec.DataDir
	} else if d := unitDataDir(string(unitBytes)); d != "" {
		dataDir = d
	}
	if unitErr == nil {
		// 没在运行、没启用时这两条会报错，不算失败。
		exec.Command("systemctl", "disable", "--now", serviceName).Run()
		if err := os.Remove(serviceUnit); err != nil {
			return err
		}
		os.Remove(serviceUnit + ".new")
		if err := sh("systemctl", "daemon-reload"); err != nil {
			return err
		}
	}
	// 正在运行的就是它也没关系：删掉的只是目录项。
	os.Remove(serviceProgram)
	os.Remove(serviceProgram + ".previous")
	if !purge {
		if rec != nil {
			rec.add(recordEntry{Time: time.Now(), Action: actionUninstall, From: rec.Version})
			rec.save()
		}
		fmt.Printf("已停止并移除服务和 %s。\n数据目录 %s（里面有令牌）、安装记录和系统用户 %s 留着没动，再装一次会接着用。\n都不要了：sudo webssh-relay uninstall -purge（程序已经删了的话，用下载的那份运行）\n",
			serviceProgram, dataDir, serviceUser)
		return nil
	}

	fmt.Printf("已停止并移除服务和 %s。\n", serviceProgram)
	if rec != nil && rec.DataDirCreated && filepath.Clean(dataDir) != "/" {
		if err := os.RemoveAll(dataDir); err != nil {
			return err
		}
		fmt.Printf("已删除数据目录 %s\n", dataDir)
	} else {
		// 目录不是 install 建的（或者不知道是不是）：只删我们放进去的文件，目录空了才删。
		names, _ := filepath.Glob(filepath.Join(dataDir, "relay.toml.bak-*"))
		for _, pat := range []string{".users-*.tmp", ".stats.json-*.tmp"} { // 写这两个文件时崩溃留下的临时文件
			left, _ := filepath.Glob(filepath.Join(dataDir, pat))
			names = append(names, left...)
		}
		for _, n := range []string{"relay.toml", "relay.toml.example", "relay.toml.tmp", "relay.sock", "users.json", "stats.json", "admin-audit.log", "admin-audit.log.1"} {
			names = append(names, filepath.Join(dataDir, n))
		}
		for _, n := range names {
			os.Remove(n)
		}
		if err := os.Remove(dataDir); err == nil || errors.Is(err, os.ErrNotExist) {
			fmt.Printf("已删除数据目录 %s\n", dataDir)
		} else {
			fmt.Printf("数据目录 %s 不是 install 建的，里面还有别的东西：只删了 Relay 的配置，目录留着\n", dataDir)
		}
	}
	if baks, _ := filepath.Glob(serviceUnit + ".bak-*"); len(baks) > 0 {
		for _, b := range baks {
			os.Remove(b)
		}
	}
	if rec != nil && rec.UserCreated {
		if err := sh("userdel", serviceUser); err != nil {
			fmt.Printf("系统用户 %s 没删掉：%v\n", serviceUser, err)
		} else {
			fmt.Printf("已删除系统用户 %s\n", serviceUser)
		}
	} else if exec.Command("id", "-u", serviceUser).Run() == nil {
		fmt.Printf("系统用户 %s 不是 install 建的（或者没有记录），留着没动；不要了：sudo userdel %s\n", serviceUser, serviceUser)
	}
	os.Remove(recordPath)
	os.Remove(filepath.Dir(recordPath))
	return nil
}
