package main

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
)

// 『中继端口上的管理接口』的配置：默认关；打开时令牌至少 32 个字符、不能和共享令牌相同，
// 不依赖 admin_listen；环境变量、install 参数和 config check 都认这一项。
func TestAdminOnRelayPortSettings(t *testing.T) {
	clearEnv(t)
	if defaults().AdminOnRelayPort {
		t.Fatal("admin_on_relay_port 默认应关")
	}
	dir := t.TempDir()
	long := strings.Repeat("a", 40)
	for name, c := range map[string][2]string{
		"没有令牌":     {"admin_on_relay_port = true\n", "32"},
		"令牌 20 个字": {"admin_on_relay_port = true\nadmin_token = \"" + strings.Repeat("b", 20) + "\"\n", "32"},
		"令牌 31 个字": {"admin_on_relay_port = true\nadmin_token = \"" + strings.Repeat("b", 31) + "\"\n", "32"},
		"和共享令牌相同":  {"admin_on_relay_port = true\nadmin_token = \"" + long + "\"\n", "不能相同"},
		"写法不对":     {"admin_on_relay_port = maybe\n", "admin_on_relay_port"},
	} {
		body := c[0]
		if name == "和共享令牌相同" {
			body = "token = \"" + long + "\"\n" + body
		}
		writeConf(t, dir, body)
		if _, _, _, err := loadFrom(dir, false); err == nil || !strings.Contains(err.Error(), c[1]) {
			t.Errorf("%s：应报错并提到 %q，实际 %v", name, c[1], err)
		}
	}
	// 32 个字符、没有 admin_listen：可以。
	writeConf(t, dir, "admin_on_relay_port = true\nadmin_token = \""+strings.Repeat("c", 32)+"\"\n")
	s, src, _, err := loadFrom(dir, false)
	if err != nil || !s.AdminOnRelayPort || s.AdminListen != "" || src["admin_on_relay_port"] != srcFile {
		t.Fatalf("合格的配置: %+v %v %v", s, src, err)
	}
	// 管理端口 16 个字符的规则不受影响：只开 admin_listen 时 16 个字符仍然可以。
	writeConf(t, dir, "admin_listen = \"127.0.0.1:8081\"\nadmin_token = \""+strings.Repeat("d", 16)+"\"\n")
	if _, _, _, err := loadFrom(dir, false); err != nil {
		t.Fatalf("只开管理端口时 16 个字符: %v", err)
	}
	// 环境变量。
	writeConf(t, dir, "admin_token = \""+strings.Repeat("c", 32)+"\"\n")
	t.Setenv("WEBSSH_RELAY_ADMIN_ON_RELAY_PORT", "true")
	if s, src, _, err := loadFrom(dir, false); err != nil || !s.AdminOnRelayPort || src["admin_on_relay_port"] != srcEnv {
		t.Fatalf("环境变量: %+v %v %v", s, src, err)
	}
	// config check 列出这一项。
	var out bytes.Buffer
	if err := (&relayCLI{dataDir: dir, out: &out}).configCheck(); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(out.String(), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "admin_on_relay_port" && f[1] == "true" {
			found = true
		}
	}
	if !found {
		t.Fatalf("config check 没有列出 admin_on_relay_port:\n%s", out.String())
	}
	t.Setenv("WEBSSH_RELAY_ADMIN_ON_RELAY_PORT", "")
	// install 的参数。
	_, changed, ps, err := planConfig("", false, "", installOpts{values: map[string]string{"admin_on_relay_port": "true", "admin_token": long}})
	if err != nil || !ps.AdminOnRelayPort || len(changed) != 2 {
		t.Fatalf("install 的参数: %v %v %+v", err, changed, ps)
	}
	if _, _, _, err := planConfig("", false, "", installOpts{values: map[string]string{"admin_on_relay_port": "true", "admin_token": testAdminToken[:20]}}); err == nil {
		t.Fatal("install 给了太短的令牌应报错")
	}
}

// 打开之后 newServer 建的 Relay 在中继端口上提供管理接口；没打开时 404（『管理端口与管理令牌』的"默认不监听"见 TestAdminPort）。
func TestAdminOnRelayPortServer(t *testing.T) {
	dir := t.TempDir()
	s := defaults()
	s.Token, s.AdminToken, s.AdminOnRelayPort = "tok-0123456789abcdef", testAdminToken, true
	srv, err := newServer(dir, s, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler())
	defer hs.Close()
	if code := adminGetCode(t, hs.URL+"/admin/v1/overview", testAdminToken); code != 200 {
		t.Fatalf("中继端口上的概览: %d", code)
	}
	if code := nodesCode(t, hs.URL, s.Token); code != 200 {
		t.Fatalf("中继照常: %d", code)
	}
}

// 『中继端口上的管理接口』的"没有加密时警告"。
func TestAdminOnRelayPortWarning(t *testing.T) {
	for _, c := range []struct {
		name           string
		on, tls, proxy bool
		want           bool
	}{
		{"没打开", false, false, false, false},
		{"明文", true, false, false, true},
		{"有 TLS", true, true, false, false},
		{"trusted_proxy", true, false, true, false},
	} {
		var buf bytes.Buffer
		s := defaults()
		s.AdminOnRelayPort, s.TrustedProxy = c.on, c.proxy
		if c.tls {
			s.TLSCert, s.TLSKey = "tls.crt", "tls.key"
		}
		warnRelayPortAdmin(s, slog.New(slog.NewTextHandler(&buf, nil)))
		got := strings.Contains(buf.String(), "level=WARN") && strings.Contains(buf.String(), "明文")
		if got != c.want {
			t.Errorf("%s: 警告 %v，期望 %v\n%s", c.name, got, c.want, buf.String())
		}
	}
}
