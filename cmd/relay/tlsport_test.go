package main

import (
	"bytes"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/relaypin"
)

// writePair 在 dir 里写一对证书和私钥，返回两个路径和指纹。
func writePair(t *testing.T, dir string, notBefore time.Time, days int) (crt, key, pin string) {
	t.Helper()
	certPEM, keyPEM, c, err := newSelfSigned([]string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")}, notBefore, days)
	if err != nil {
		t.Fatal(err)
	}
	crt, key = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err := os.WriteFile(crt, certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return crt, key, relaypin.OfCert(c)
}

func quietLog(buf *bytes.Buffer) *slog.Logger {
	if buf == nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return slog.New(slog.NewTextHandler(buf, nil))
}

// 『中继端口的 TLS』的"只配了一项时不启动"：读配置就失败，说明要同时配置。
func TestTLSSettingsOnlyOne(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	for _, extra := range []string{"tls_cert = \"/x/tls.crt\"\n", "tls_key = \"/x/tls.key\"\n"} {
		writeConf(t, dir, extra)
		if _, _, _, err := loadFrom(dir, false); err == nil || !strings.Contains(err.Error(), "同时配置") {
			t.Errorf("%q：应报错说明两项要同时配置，实际 %v", extra, err)
		}
	}
	// 环境变量也算。
	writeConf(t, dir, "")
	t.Setenv("WEBSSH_RELAY_TLS_CERT", "/x/tls.crt")
	if _, _, _, err := loadFrom(dir, false); err == nil {
		t.Error("环境变量只给了一项也应报错")
	}
	t.Setenv("WEBSSH_RELAY_TLS_KEY", "/x/tls.key")
	if s, src, _, err := loadFrom(dir, false); err != nil || s.TLSCert != "/x/tls.crt" || src["tls_key"] != srcEnv {
		t.Fatalf("两项都给了: %+v %v", s, err)
	}
}

// 『中继端口的 TLS』的"证书和私钥不配对时不启动"，以及文件读不了。
func TestTLSSetupRejects(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	crtA, _, _ := writePair(t, a, time.Now(), 30)
	_, keyB, _ := writePair(t, b, time.Now(), 30)
	cases := map[string]struct {
		s    settings
		want string
	}{
		"不配对":   {settings{TLSCert: crtA, TLSKey: keyB}, "不配对"},
		"证书不存在": {settings{TLSCert: filepath.Join(a, "nope.crt"), TLSKey: keyB}, "读不了"},
		"私钥不存在": {settings{TLSCert: crtA, TLSKey: filepath.Join(a, "nope.key")}, "读不了"},
	}
	for name, c := range cases {
		cfg, err := tlsSetup(a, c.s, quietLog(nil), time.Now())
		if err == nil || cfg != nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s：应失败并提到 %q，实际 %v", name, c.want, err)
		}
	}
	// 没有配置时不开 TLS，也不报错。
	if cfg, err := tlsSetup(a, settings{}, quietLog(nil), time.Now()); cfg != nil || err != nil {
		t.Fatalf("没有配置: %v %v", cfg, err)
	}
	// 相对路径按数据目录算。
	if cfg, err := tlsSetup(a, settings{TLSCert: "tls.crt", TLSKey: "tls.key"}, quietLog(nil), time.Now()); cfg == nil || err != nil {
		t.Fatalf("相对路径: %v", err)
	}
}

// 『启动时报告证书』：记指纹和到期时间；30 天内到期、已经过期时警告，但照常启动。
func TestTLSSetupReport(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		notBefore time.Time
		days      int
		warn      string
	}{
		"快到期": {now.Add(-20 * 24 * time.Hour), 30, "10 天内到期"},
		"已过期": {now.Add(-31 * 24 * time.Hour), 30, "已经过期"},
		"还早":  {now, 365, ""},
	} {
		dir := t.TempDir()
		crt, key, pin := writePair(t, dir, c.notBefore, c.days)
		var buf bytes.Buffer
		cfg, err := tlsSetup(dir, settings{TLSCert: crt, TLSKey: key}, quietLog(&buf), now)
		if err != nil || cfg == nil {
			t.Fatalf("%s：应照常启动: %v", name, err)
		}
		log := buf.String()
		if !strings.Contains(log, pin) || !strings.Contains(log, "notAfter=") {
			t.Errorf("%s：日志里应有指纹和到期时间:\n%s", name, log)
		}
		if c.warn == "" {
			if strings.Contains(log, "level=WARN") {
				t.Errorf("%s：不该警告:\n%s", name, log)
			}
		} else if !strings.Contains(log, "level=WARN") || !strings.Contains(log, c.warn) {
			t.Errorf("%s：应有一条写明 %q 的警告:\n%s", name, c.warn, log)
		}
	}
}

// serveRelay 用 relayListener 在随机端口上起中继端口，返回地址。
func serveRelay(t *testing.T, cfg *tls.Config) string {
	t.Helper()
	rs := relay.New(relay.Config{Token: "tok-0123456789abcdef"}, quietLog(nil))
	ln, err := relayListener("127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: rs.Handler(), ReadHeaderTimeout: 5 * time.Second, ErrorLog: nil}
	go func() { _ = hs.Serve(ln) }()
	t.Cleanup(func() { _ = hs.Close() })
	return ln.Addr().String()
}

// 『中继端口的 TLS』的"默认不变"。
func TestRelayPortPlainByDefault(t *testing.T) {
	addr := serveRelay(t, nil)
	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("明文的 /healthz 应 200: %v %v", resp, err)
	}
	_ = resp.Body.Close()
}

// 『中继端口的 TLS』的"开启 TLS"和"开启后不接受明文"。
func TestRelayPortTLS(t *testing.T) {
	dir := t.TempDir()
	crt, key, pin := writePair(t, dir, time.Now(), 30)
	cfg, err := tlsSetup(dir, settings{TLSCert: crt, TLSKey: key}, quietLog(nil), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	addr := serveRelay(t, cfg)

	var got string
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			got = relaypin.OfCert(cs.PeerCertificates[0])
			return nil
		},
	}}}
	resp, err := client.Get("https://" + addr + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("TLS 的 /healthz 应 200: %v %v", resp, err)
	}
	_ = resp.Body.Close()
	if got != pin {
		t.Fatalf("客户端拿到的证书不是配置的那张: %q %q", got, pin)
	}

	// 低于 TLS 1.2 不接受。
	old := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MaxVersion: tls.VersionTLS11}}}
	if resp, err := old.Get("https://" + addr + "/healthz"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("TLS 1.1 应被拒绝")
	}

	// 明文带一个有效的令牌请求节点列表：拿不到任何节点信息。
	req, _ := http.NewRequest("GET", "http://"+addr+"/v1/nodes", nil)
	req.Header.Set("Authorization", "Bearer tok-0123456789abcdef")
	req.Header.Set(relay.HeaderProto, "1")
	resp, err = (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err == nil {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK || strings.Contains(string(body), "nodes") {
			t.Fatalf("明文请求不该成功: %d %s", resp.StatusCode, body)
		}
	}
}

// 开了 TLS 之后，容器的健康检查和 update 之后的等待仍然探得通。
func TestHealthcheckTLS(t *testing.T) {
	dir := t.TempDir()
	crt, key, _ := writePair(t, dir, time.Now(), 30)
	cfg, err := tlsSetup(dir, settings{TLSCert: crt, TLSKey: key}, quietLog(nil), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tlsAddr := serveRelay(t, cfg)
	if err := healthcheck(tlsAddr, true); err != nil {
		t.Fatalf("TLS 的中继端口应探得通: %v", err)
	}
	if err := healthcheck(serveRelay(t, nil), false); err != nil {
		t.Fatalf("明文的中继端口应探得通: %v", err)
	}
}

// config check 列出 tls_cert、tls_key 和它们的来源。
func TestConfigCheckTLS(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	writeConf(t, dir, "tls_cert = \"/srv/r/tls.crt\"\ntls_key = \"/srv/r/tls.key\"\n")
	var out bytes.Buffer
	if err := (&relayCLI{dataDir: dir, out: &out, errOut: io.Discard}).configCheck(); err != nil {
		t.Fatal(err)
	}
	var cert, key bool
	for _, line := range strings.Split(out.String(), "\n") {
		f := strings.Fields(line)
		cert = cert || (len(f) == 3 && f[0] == "tls_cert" && f[1] == "/srv/r/tls.crt" && f[2] == srcFile)
		key = key || (len(f) == 3 && f[0] == "tls_key" && f[1] == "/srv/r/tls.key" && f[2] == srcFile)
	}
	if !cert || !key {
		t.Fatalf("config check 应列出两项:\n%s", out.String())
	}
}
