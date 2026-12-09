package main

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// relay.toml 的模板和按行改写。模板是同目录的 relay.toml.example，编进程序：首次生成的
// relay.toml、install 放在数据目录里的 relay.toml.example 都出自它，所以新加的配置项
// 只要写进这一个文件。

//go:embed relay.toml.example
var configTemplate string

const tokenPlaceholder = "@TOKEN@"

// initialConfig 是首次生成的 relay.toml：模板填上令牌。
func initialConfig(token string) string {
	return strings.Replace(configTemplate, tokenPlaceholder, token, 1)
}

// exampleConfig 是放在数据目录里的 relay.toml.example。里面没有真的令牌。
func exampleConfig() string {
	return "# 这是 webssh-relay " + version + " 的配置示例，列出了全部配置项。\n" +
		"# 每次 install、update 都会重写这个文件，改这里没有用：生效的是同目录的 relay.toml。\n#\n" +
		strings.Replace(configTemplate, tokenPlaceholder, "<令牌，至少 16 个字符>", 1)
}

// parseConfig 把 relay.toml 的内容读进 s，src 里记下哪些项来自文件。path 只用在报错里。
func parseConfig(body, path string, s *settings, src map[string]string) error {
	for n, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("%s 第 %d 行不是 “键 = 值”", path, n+1)
		}
		if err := s.apply(k, v); err != nil {
			return fmt.Errorf("%s 第 %d 行: %w", path, n+1, err)
		}
		if src != nil {
			src[strings.ToLower(strings.TrimSpace(k))] = srcFile
		}
	}
	return nil
}

// 值不带引号的配置项：开关和数字。其余的都是字符串。
var (
	boolKeys = map[string]bool{"trusted_proxy": true, "check_update": true, "shared_token": true}
	intKeys  = map[string]bool{"max_connections": true, "max_connections_per_source": true, "idle_minutes": true, "vault_max_connections": true}
)

func isSettingKey(key string) bool {
	for _, k := range settingKeys {
		if k == key {
			return true
		}
	}
	return false
}

// unquote 去掉值两边成对的引号。
func unquote(val string) string {
	val = strings.TrimSpace(val)
	if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
		val = val[1 : len(val)-1]
	}
	return val
}

// formatValue 把一项的值整理成 relay.toml 里等号右边的写法。只管写法，值对不对由
// settings.apply 查。
func formatValue(key, val string) (string, error) {
	val = unquote(val)
	if boolKeys[key] || intKeys[key] {
		return val, nil
	}
	if strings.ContainsAny(val, "\"\n\r") {
		return "", fmt.Errorf("配置项 %s 的值里不能有引号和换行", key)
	}
	return `"` + val + `"`, nil
}

// lineKey 看一行写的是哪个配置项。commented 表示这一行是被注释掉的写法（# 键 = 值）。
func lineKey(line string) (key string, commented, ok bool) {
	t := strings.TrimSpace(line)
	if strings.HasPrefix(t, "#") {
		commented = true
		t = strings.TrimSpace(strings.TrimLeft(t, "#"))
	}
	k, _, found := strings.Cut(t, "=")
	key = strings.ToLower(strings.TrimSpace(k))
	if !found || !isSettingKey(key) {
		return "", false, false
	}
	return key, commented, true
}

// setKeyIn 把内容里的一项换成新值（val 是等号右边原样的写法），其余的行原样保留。
// 没有这一项时：有被注释掉的写法就加在它后面，否则加在最后。
func setKeyIn(body, key, val string) string {
	line := key + " = " + val
	var lines []string
	if body = strings.TrimRight(body, "\n"); body != "" {
		lines = strings.Split(body, "\n")
	}
	done, hint := false, -1
	for i, l := range lines {
		k, commented, ok := lineKey(l)
		if !ok || k != key {
			continue
		}
		if commented {
			hint = i
		} else {
			lines[i], done = line, true
		}
	}
	switch {
	case done:
	case hint >= 0:
		lines = append(lines[:hint+1], append([]string{line}, lines[hint+1:]...)...)
	default:
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n") + "\n"
}

// mentionedKeys 列出内容里出现过的配置项，被注释掉的也算。
func mentionedKeys(body string) map[string]bool {
	out := map[string]bool{}
	for _, l := range strings.Split(body, "\n") {
		if k, _, ok := lineKey(l); ok {
			out[k] = true
		}
	}
	return out
}

// writeFileAtomic 先写临时文件再改名。
func writeFileAtomic(path string, body []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// setKey 把 relay.toml 里的一项换成新值，见 setKeyIn。
func setKey(path, key, val string) error {
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeFileAtomic(path, []byte(setKeyIn(string(b), key, val)), 0o600)
}

// checkListen 检查监听地址是 地址:端口 的形式。
func checkListen(val string) error {
	_, port, err := splitListen(val)
	if err != nil {
		return err
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("端口 %q 不在 1 到 65535 之间", port)
	}
	return nil
}
