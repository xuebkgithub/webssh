package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xuebkgithub/webssh/internal/clientcfg"
)

// configDir 准备一个已加入的数据目录；sync 决定同步开关。
func configDir(t *testing.T, sync bool) string {
	t.Helper()
	dir := t.TempDir()
	cfg := clientcfg.New()
	cfg.ClientID = clientID
	cfg.Sync = sync
	if err := cfg.Save(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestConfigGetMasksSecrets(t *testing.T) {
	const token = "super-secret-relay-token-xyz"
	const proxyPass = "proxypass123"
	dir := t.TempDir()
	cfg := clientcfg.New()
	cfg.ClientID = clientID
	cfg.Relay.URL = "wss://relay.example.com"
	cfg.Relay.Token = token
	cfg.Update.Proxy = "http://user:" + proxyPass + "@proxy.example.com:8080"
	if err := cfg.Save(dir); err != nil {
		t.Fatal(err)
	}

	code, out, errs := runCmd("config", "get", "-data", dir)
	if code != 0 {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	for _, secret := range []string{token, proxyPass} {
		if strings.Contains(out, secret) {
			t.Fatalf("config get 不应输出密文 %q:\n%s", secret, out)
		}
	}
	for _, want := range []string{"relay-url=wss://relay.example.com", "relay.token=已设置", "sync=on"} {
		if !strings.Contains(out, want) {
			t.Errorf("config get 输出缺少 %q:\n%s", want, out)
		}
	}

	// 单个键也一样。
	code, out, _ = runCmd("config", "get", "relay.token", "-data", dir)
	if code != 0 || strings.TrimSpace(out) != "已设置" {
		t.Fatalf("config get relay.token: code=%d out=%q", code, out)
	}
}

func TestConfigGetSortedAndUnknownKey(t *testing.T) {
	dir := configDir(t, true)
	_, out, _ := runCmd("config", "get", "-data", dir)
	var keys []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		k, _, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("不是 key=value 格式: %q", line)
		}
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		if keys[i-1] >= keys[i] {
			t.Fatalf("键没有按字母序排列: %v", keys)
		}
	}

	if code, _, errs := runCmd("config", "get", "no-such-key", "-data", dir); code != 2 || !strings.Contains(errs, "no-such-key") {
		t.Fatalf("未知键: code=%d err=%q", code, errs)
	}
}

func TestConfigSetPersistsWith0600(t *testing.T) {
	dir := configDir(t, true)
	if code, _, errs := runCmd("config", "set", "sync", "off", "-data", dir); code != 0 {
		t.Fatalf("set sync off: code=%d err=%q", code, errs)
	}
	code, out, errs := runCmd("config", "set", "relay-url", "wss://relay.example.com", "-data", dir)
	if code != 0 {
		t.Fatalf("set relay-url: code=%d err=%q", code, errs)
	}
	if !strings.Contains(out, "已设置 relay-url") {
		t.Fatalf("输出: %q", out)
	}
	cfg, err := clientcfg.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Relay.URL != "wss://relay.example.com" || cfg.Sync {
		t.Fatalf("没有持久化: url=%q sync=%v", cfg.Relay.URL, cfg.Sync)
	}
	fi, err := os.Stat(filepath.Join(dir, "client.json"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("client.json 权限 = %o，应为 600", perm)
	}
}

func TestConfigSetBlockedWhileSyncOn(t *testing.T) {
	dir := configDir(t, true)
	code, _, errs := runCmd("config", "set", "relay-url", "wss://relay.example.com", "-data", dir)
	if code != 1 || !strings.Contains(errs, "config set sync off") {
		t.Fatalf("同步开着时应拒绝: code=%d err=%q", code, errs)
	}
	cfg, _ := clientcfg.Load(dir)
	if cfg.Relay.URL != "" {
		t.Fatalf("被拒绝的设置不应落盘: %q", cfg.Relay.URL)
	}
}

func TestConfigSetRejectsWS(t *testing.T) {
	dir := configDir(t, false)
	code, _, errs := runCmd("config", "set", "relay-url", "ws://relay.example.com", "-data", dir)
	if code != 1 || !strings.Contains(errs, "wss://") {
		t.Fatalf("ws:// 应被拒绝: code=%d err=%q", code, errs)
	}
	if cfg, _ := clientcfg.Load(dir); cfg.Relay.URL != "" {
		t.Fatalf("被拒绝的地址不应落盘: %q", cfg.Relay.URL)
	}
}

func TestConfigSetUnknownKeyAndUsage(t *testing.T) {
	dir := configDir(t, false)
	if code, _, _ := runCmd("config", "set", "bogus", "x", "-data", dir); code != 2 {
		t.Fatalf("未知键: code=%d", code)
	}
	for _, args := range [][]string{
		{"config"},
		{"config", "bogus"},
		{"config", "get", "a", "b"},
		{"config", "set"},
		{"config", "set", "relay-url"},
		{"config", "set", "relay-url", "a", "b"},
	} {
		if code, _, _ := runCmd(args...); code != 2 {
			t.Fatalf("%v: code=%d，应为 2", args, code)
		}
	}
}

func TestConfigNotJoined(t *testing.T) {
	for _, args := range [][]string{
		{"config", "get"},
		{"config", "set", "agent", "10.0.0.1:2222"},
	} {
		full := append(append([]string{}, args...), "-data", t.TempDir())
		code, _, errs := runCmd(full...)
		if code != 1 || !strings.Contains(errs, "join") {
			t.Fatalf("%v 未加入: code=%d err=%q", args, code, errs)
		}
	}
}

func TestConfigSetDoesNotPrintSecret(t *testing.T) {
	const pass = "proxypass123"
	dir := configDir(t, false)
	code, out, errs := runCmd("config", "set", "update-proxy", "http://user:"+pass+"@proxy.example.com:8080", "-data", dir)
	if code != 0 {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	if strings.Contains(out, pass) || strings.Contains(errs, pass) {
		t.Fatalf("set 不应输出代理密码: out=%q err=%q", out, errs)
	}
	if cfg, _ := clientcfg.Load(dir); cfg.Update.Proxy == "" {
		t.Fatal("代理没有保存")
	}
}

func TestConfigSetGoesThroughSaveSeam(t *testing.T) {
	dir := configDir(t, false)
	old := saveConfig
	t.Cleanup(func() { saveConfig = old })
	saveConfig = func(*clientcfg.Config, string) error { return errors.New("磁盘写失败") }
	code, _, errs := runCmd("config", "set", "agent", "10.0.0.1:2222", "-data", dir)
	if code != 1 || !strings.Contains(errs, "磁盘写失败") {
		t.Fatalf("保存失败应退出 1: code=%d err=%q", code, errs)
	}
}

func TestConfigGetSetStyleNamesAndAliases(t *testing.T) {
	dir := t.TempDir()
	cfg := clientcfg.New()
	cfg.ClientID = clientID
	cfg.Relay.URL = "wss://relay.example.com"
	if err := cfg.Save(dir); err != nil {
		t.Fatal(err)
	}
	_, out, _ := runCmd("config", "get", "-data", dir)
	for _, bad := range []string{"relay.url=", "relay.pin=", "update.url=", "update.mirrors=", "update.proxy="} {
		if strings.Contains(out, bad) {
			t.Errorf("get 不应再输出点号键 %q:\n%s", bad, out)
		}
	}
	for _, want := range []string{"relay-pin=", "update-url=", "update-mirrors=", "update-proxy=", "client.id=", "relay.token="} {
		if !strings.Contains(out, want) {
			t.Errorf("get 缺少 %q:\n%s", want, out)
		}
	}
	for _, k := range []string{"relay-url", "relay.url"} {
		code, o, e := runCmd("config", "get", k, "-data", dir)
		if code != 0 || strings.TrimSpace(o) != "wss://relay.example.com" {
			t.Errorf("get %s: code=%d out=%q err=%q", k, code, o, e)
		}
	}
}

func TestConfigGetKeysRoundTripIntoSet(t *testing.T) {
	dir := configDir(t, false)
	_, out, _ := runCmd("config", "get", "-data", dir)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		k, _, _ := strings.Cut(line, "=")
		if k == "client.id" || strings.HasPrefix(k, "gate.") || strings.HasPrefix(k, "node.") ||
			strings.HasPrefix(k, "client.") || k == "relay.token" || k == "relay.headers" {
			continue // 只读键
		}
		if !configSetKeys[k] {
			t.Errorf("get 输出的键 %q 不能用于 set", k)
		}
	}
	code, _, errs := runCmd("config", "set", "relay-pin", "", "-data", dir)
	if code == 2 {
		t.Fatalf("relay-pin 应被 set 识别: %q", errs)
	}
}

func TestConfigSetDottedForm(t *testing.T) {
	dir := configDir(t, false)
	code, out, errs := runCmd("config", "set", "relay.url", "wss://relay.example.com", "-data", dir)
	if code != 0 || !strings.Contains(out, "已设置 relay-url") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	if cfg, _ := clientcfg.Load(dir); cfg.Relay.URL != "wss://relay.example.com" {
		t.Fatalf("没有保存: %q", cfg.Relay.URL)
	}
	if code, _, _ := runCmd("config", "set", "relay.token", "x", "-data", dir); code != 2 {
		t.Fatalf("只读键 relay.token 应退出 2: %d", code)
	}
}

func TestConfigSetErrorsDoNotEchoSecrets(t *testing.T) {
	dir := configDir(t, false)
	cases := [][]string{
		{"update-proxy", "ftp://user:SECRETPW@proxy.example.com:8080"},
		{"update-proxy", "http://user:SECRETPW@"},
		{"update-proxy", "://user:SECRETPW@bad host"},
		{"relay-url", "ws://SECRETTOKEN@relay.example.com/?token=SECRETTOKEN"},
		{"relay-url", "wss://user:SECRETPW@/?token=SECRETTOKEN"},
		{"relay-url", "SECRETTOKEN"},
		{"relay-pin", "SECRETTOKEN"},
	}
	for _, c := range cases {
		code, out, errs := runCmd("config", "set", c[0], c[1], "-data", dir)
		if code == 0 {
			t.Logf("%v 被接受（不检查错误回显）", c)
			continue
		}
		if strings.Contains(out+errs, "SECRET") {
			t.Errorf("set %s 的错误回显了机密: %q", c[0], errs)
		}
	}
}
