package main

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testAdminToken = "admin-0123456789abcdef-0123456789" // 33 个字符

func writeConf(t *testing.T, dir, extra string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "relay.toml"), []byte("token = \"tok-0123456789abcdef\"\n"+extra), 0o600); err != nil {
		t.Fatal(err)
	}
}

// 『管理端口与管理令牌』的配置：默认不开；令牌太短或和共享令牌相同时读配置就失败。
func TestAdminSettings(t *testing.T) {
	clearEnv(t)
	if d := defaults(); d.AdminListen != "" || d.AdminToken != "" {
		t.Fatalf("管理端口默认应不开: %+v", d)
	}
	dir := t.TempDir()
	writeConf(t, dir, "")
	if s, _, _, err := loadFrom(dir, false); err != nil || s.AdminListen != "" {
		t.Fatalf("不写时: %+v %v", s, err)
	}
	// 只写了令牌、没写监听地址：不开，不报错。
	writeConf(t, dir, "admin_token = \"short\"\n")
	if s, _, _, err := loadFrom(dir, false); err != nil || s.AdminListen != "" {
		t.Fatalf("只写令牌: %+v %v", s, err)
	}
	for name, c := range map[string][2]string{
		"没有令牌":     {"admin_listen = \"127.0.0.1:8081\"\n", "16"},
		"令牌太短":     {"admin_listen = \"127.0.0.1:8081\"\nadmin_token = \"12345678\"\n", "16"},
		"和共享令牌相同":  {"admin_listen = \"127.0.0.1:8081\"\nadmin_token = \"tok-0123456789abcdef\"\n", "不能相同"},
		"监听地址写法不对": {"admin_listen = \"8081\"\nadmin_token = \"" + testAdminToken + "\"\n", "admin_listen"},
	} {
		writeConf(t, dir, c[0])
		if _, _, _, err := loadFrom(dir, false); err == nil || !strings.Contains(err.Error(), c[1]) {
			t.Errorf("%s：应报错并提到 %q，实际 %v", name, c[1], err)
		}
	}
	writeConf(t, dir, "admin_listen = \"127.0.0.1:8081\"\nadmin_token = \""+testAdminToken+"\"\n")
	s, src, _, err := loadFrom(dir, false)
	if err != nil || s.AdminListen != "127.0.0.1:8081" || s.AdminToken != testAdminToken || src["admin_listen"] != srcFile || src["admin_token"] != srcFile {
		t.Fatalf("合格的配置: %+v %v %v", s, src, err)
	}
	// 环境变量优先。
	t.Setenv("WEBSSH_RELAY_ADMIN_LISTEN", "127.0.0.1:9999")
	if s, src, _, err := loadFrom(dir, false); err != nil || s.AdminListen != "127.0.0.1:9999" || src["admin_listen"] != srcEnv {
		t.Fatalf("环境变量: %+v %v %v", s, src, err)
	}
	t.Setenv("WEBSSH_RELAY_ADMIN_LISTEN", "")

	// config check 只显示管理令牌的前 4 个字符和长度。
	var out bytes.Buffer
	c := &relayCLI{dataDir: dir, out: &out}
	if err := c.configCheck(); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	if strings.Contains(text, testAdminToken) || strings.Contains(text, testAdminToken[4:12]) {
		t.Fatalf("config check 显示了管理令牌:\n%s", text)
	}
	var tokenLine, listenLine bool
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "admin_token") && strings.Contains(line, testAdminToken[:4]) && strings.Contains(line, "共 33 个字符") {
			tokenLine = true
		}
		if f := strings.Fields(line); len(f) == 3 && f[0] == "admin_listen" && f[1] == "127.0.0.1:8081" {
			listenLine = true
		}
	}
	if !tokenLine || !listenLine {
		t.Fatalf("config check 没有列出管理端口的两项:\n%s", text)
	}

	// install 的参数。
	body, changed, ps, err := planConfig("", false, "", installOpts{values: map[string]string{"admin_listen": "127.0.0.1:8081", "admin_token": testAdminToken}})
	if err != nil || ps.AdminListen != "127.0.0.1:8081" || ps.AdminToken != testAdminToken || len(changed) != 2 ||
		!strings.Contains(body, "\nadmin_listen = \"127.0.0.1:8081\"\n") {
		t.Fatalf("install 的参数: %v %v %+v", err, changed, ps)
	}
	if _, _, _, err := planConfig("", false, "", installOpts{values: map[string]string{"admin_listen": "127.0.0.1:8081"}}); err == nil {
		t.Fatal("install 只给监听地址、不给令牌应报错")
	}
}

func adminGetCode(t *testing.T, url, token string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// 配置后监听；默认不监听；端口被占用时记错误并照常中继；数据目录里出现统计和审计文件。
func TestAdminPort(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	s := defaults()
	s.Token = "tok-0123456789abcdef"

	// 默认：不监听，中继端口上的 /admin/ 是 404。
	srv, err := newServer(dir, s, log)
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler())
	defer hs.Close()
	if addr, stop := startAdminPort(s, srv, log); addr != "" {
		stop()
		t.Fatalf("没有配置时不该监听: %s", addr)
	}
	if code := adminGetCode(t, hs.URL+"/admin/v1/overview", testAdminToken); code != 404 {
		t.Fatalf("中继端口上的管理路径: %d", code)
	}

	// 配置后监听。
	s.AdminListen, s.AdminToken = "127.0.0.1:0", testAdminToken
	srv, err = newServer(dir, s, log)
	if err != nil {
		t.Fatal(err)
	}
	addr, stop := startAdminPort(s, srv, log)
	if addr == "" {
		t.Fatalf("管理端口没有起来:\n%s", buf.String())
	}
	if code := adminGetCode(t, "http://"+addr+"/admin/v1/overview", testAdminToken); code != 200 {
		t.Fatalf("管理端口上的概览: %d", code)
	}
	if code := adminGetCode(t, "http://"+addr+"/admin/v1/overview", s.Token); code != 401 {
		t.Fatalf("共享令牌用在管理端口上: %d", code)
	}
	// 管理端口上没有中继的接口。
	if code := adminGetCode(t, "http://"+addr+"/healthz", testAdminToken); code != 404 {
		t.Fatalf("管理端口上的 /healthz: %d", code)
	}
	// 做一次操作：审计文件出现在数据目录里，0600。
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/admin/v1/users/shared/kick", nil)
	req.Header.Set("Authorization", "Bearer "+testAdminToken)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatalf("kick: %v %v", resp, err)
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	if fi, err := os.Stat(filepath.Join(dir, "admin-audit.log")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("admin-audit.log: %v %v", fi, err)
	}
	stop()
	if _, err := net.Dial("tcp", addr); err == nil {
		t.Fatal("stop 之后管理端口还在监听")
	}

	// 端口被占用：记一条错误，返回空，中继照常。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	s.AdminListen = ln.Addr().String()
	buf.Reset()
	if addr, stop := startAdminPort(s, srv, log); addr != "" {
		stop()
		t.Fatal("端口被占用时不该起来")
	}
	if !strings.Contains(buf.String(), "level=ERROR") || !strings.Contains(buf.String(), "管理端口") {
		t.Fatalf("端口被占用时应记一条错误:\n%s", buf.String())
	}
	hs2 := httptest.NewServer(srv.Handler())
	defer hs2.Close()
	if code := nodesCode(t, hs2.URL, s.Token); code != 200 {
		t.Fatalf("管理端口起不来时中继应照常: %d", code)
	}

	// 监听地址不是回环地址时警告。
	for addr, want := range map[string]bool{"127.0.0.1:8081": true, "[::1]:8081": true, "localhost:8081": true, "0.0.0.0:8081": false, ":8081": false, "192.168.1.5:8081": false} {
		if got := loopbackListen(addr); got != want {
			t.Errorf("loopbackListen(%q) = %v", addr, got)
		}
	}
}

// config check：不合格的管理令牌一个字符也不显示；管理端口不是回环地址时提醒。
func TestConfigCheckAdminHints(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	writeConf(t, dir, "admin_listen = \"127.0.0.1:8081\"\nadmin_token = \"abcd1234\"\n")
	var out, hint bytes.Buffer
	c := &relayCLI{dataDir: dir, out: &out, errOut: &hint}
	if err := c.configCheck(); err == nil {
		t.Fatal("不合格的配置 config check 应报错")
	}
	if strings.Contains(out.String(), "abcd") || !strings.Contains(out.String(), "共 8 个字符，太短") {
		t.Fatalf("不合格的管理令牌不该显示任何字符:\n%s", out.String())
	}
	writeConf(t, dir, "admin_listen = \"0.0.0.0:8081\"\nadmin_token = \""+testAdminToken+"\"\n")
	out.Reset()
	if err := c.configCheck(); err != nil || !strings.Contains(hint.String(), "不是本机回环地址") {
		t.Fatalf("非回环的管理端口应提醒: %v %q", err, hint.String())
	}
	writeConf(t, dir, "admin_listen = \"127.0.0.1:8081\"\nadmin_token = \""+testAdminToken+"\"\n")
	hint.Reset()
	if err := c.configCheck(); err != nil || hint.Len() != 0 {
		t.Fatalf("回环地址不该提醒: %v %q", err, hint.String())
	}
}
