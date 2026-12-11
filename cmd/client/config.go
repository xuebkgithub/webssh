package main

import (
	"flag"
	"fmt"
	"io"
	"sort"

	"github.com/xuebkgithub/webssh/internal/clientcfg"
)

func init() {
	register("config", command{"查看或修改本机配置（config get|set）", runConfig})
}

const configUsage = "用法: webssh-client config get [键]\n" +
	"      webssh-client config set <键> <值>\n" +
	"可设置的键: agent、sync、exit-deny、relay-url、relay-pin、update-url、update-mirrors、update-proxy\n" +
	"（也接受 relay.url、update.proxy 这类点号写法；get 输出的键可直接用于 set，其余为只读）"

// configAlias 把 Get 的点号键名对应到 set 的键名；有对应的键在 get 里按 set 的写法输出。
var configAlias = map[string]string{
	"relay.url": "relay-url", "relay.pin": "relay-pin",
	"update.url": "update-url", "update.mirrors": "update-mirrors", "update.proxy": "update-proxy",
}

// configSetKeys 是 config set 接受的键（agent、sync、exit-deny 的名字两边相同）。
var configSetKeys = func() map[string]bool {
	m := map[string]bool{"agent": true, "sync": true, "exit-deny": true}
	for _, v := range configAlias {
		m[v] = true
	}
	return m
}()

// normalizeConfigKey 把点号写法（relay.url）统一成 set 的写法（relay-url）；其余原样返回。
func normalizeConfigKey(k string) string {
	if v, ok := configAlias[k]; ok {
		return v
	}
	return k
}

func runConfig(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, configUsage)
		return 2
	}
	switch args[0] {
	case "get":
		return runConfigGet(args[1:], stdout, stderr)
	case "set":
		return runConfigSet(args[1:], stdout, stderr)
	}
	_, _ = fmt.Fprintln(stderr, configUsage)
	return 2
}

// parseConfigArgs 解析 -data 并收集位置参数，允许选项写在位置参数之后
// （如 config set relay-url wss://... -data 目录）。
func parseConfigArgs(name string, args []string, stderr io.Writer) (dataDir string, pos []string, ok bool) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	d := dataFlag(fs)
	for {
		if err := fs.Parse(args); err != nil {
			return "", nil, false
		}
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
	return *d, pos, true
}

// loadJoinedConfig 读本机配置；没有加入时报错并返回 false。
func loadJoinedConfig(dataDir string, stderr io.Writer) (string, *clientcfg.Config, bool) {
	dir, err := resolveDataDir(dataDir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return "", nil, false
	}
	cfg, err := clientcfg.Load(dir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return "", nil, false
	}
	if cfg.ClientID == "" {
		_, _ = fmt.Fprintln(stderr, "失败: 还没有加入 Agent，先执行 webssh-client join <令牌>")
		return "", nil, false
	}
	return dir, cfg, true
}

func runConfigGet(args []string, stdout, stderr io.Writer) int {
	dataDir, pos, ok := parseConfigArgs("config get", args, stderr)
	if !ok || len(pos) > 1 {
		_, _ = fmt.Fprintln(stderr, configUsage)
		return 2
	}
	_, cfg, ok := loadJoinedConfig(dataDir, stderr)
	if !ok {
		return 1
	}
	raw := cfg.Get() // 令牌、代理密码等已在这里打码
	m := make(map[string]string, len(raw))
	for k, v := range raw {
		if n, ok := configAlias[k]; ok {
			k = n
		}
		m[k] = v
	}
	if len(pos) == 1 {
		v, found := m[normalizeConfigKey(pos[0])]
		if !found {
			_, _ = fmt.Fprintf(stderr, "未知的配置项 %q\n", pos[0])
			return 2
		}
		_, _ = fmt.Fprintln(stdout, v)
		return 0
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		_, _ = fmt.Fprintf(stdout, "%s=%s\n", k, m[k])
	}
	return 0
}

func runConfigSet(args []string, stdout, stderr io.Writer) int {
	dataDir, pos, ok := parseConfigArgs("config set", args, stderr)
	if !ok || len(pos) != 2 {
		_, _ = fmt.Fprintln(stderr, configUsage)
		return 2
	}
	key, value := normalizeConfigKey(pos[0]), pos[1]
	if !configSetKeys[key] {
		_, _ = fmt.Fprintf(stderr, "未知的配置项 %q\n", key)
		return 2
	}
	dir, cfg, ok := loadJoinedConfig(dataDir, stderr)
	if !ok {
		return 1
	}
	// 错误信息来自 clientcfg，不回显值；输出也只提键名，不提值。
	if err := cfg.Set(key, value); err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
	}
	if err := saveConfig(cfg, dir); err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "已设置", key)
	return 0
}
