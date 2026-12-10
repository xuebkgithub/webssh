package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/relaypin"
)

var pinRE = regexp.MustCompile(`SHA256:[A-Za-z0-9+/]{43}`)

func runCertCmd(t *testing.T, args ...string) (code int, out, errOut string) {
	t.Helper()
	var o, e bytes.Buffer
	code = runCert(args, &o, &e)
	return code, o.String(), e.String()
}

func readCert(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := pem.Decode(raw)
	if b == nil || b.Type != "CERTIFICATE" {
		t.Fatalf("%s 不是 PEM 证书", path)
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// 『生成自签证书』的"生成"：两个文件、私钥 0600、主机名、指纹和两行配置。
func TestCertGenerate(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	code, out, errOut := runCertCmd(t, "generate", "-data", dir, "-host", "relay.example.com,192.0.2.10")
	if code != exitOK {
		t.Fatalf("退出码 %d: %s", code, errOut)
	}
	crt, key := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	fi, err := os.Stat(key)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("tls.key 的权限应是 0600: %v %v", fi, err)
	}
	if fi, err := os.Stat(crt); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("tls.crt 的权限应是 0644: %v %v", fi, err)
	}
	c := readCert(t, crt)
	if !slices.Contains(c.DNSNames, "relay.example.com") || len(c.IPAddresses) != 1 || !c.IPAddresses[0].Equal(net.ParseIP("192.0.2.10")) {
		t.Fatalf("主机名不对: %v %v", c.DNSNames, c.IPAddresses)
	}
	if c.IsCA || len(c.ExtKeyUsage) != 1 || c.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth || c.KeyUsage != x509.KeyUsageDigitalSignature {
		t.Fatalf("用途不对: CA=%v ext=%v ku=%v", c.IsCA, c.ExtKeyUsage, c.KeyUsage)
	}
	if pub, ok := c.PublicKey.(*ecdsa.PublicKey); !ok || pub.Curve != elliptic.P256() {
		t.Fatalf("应是 ECDSA P-256: %T", c.PublicKey)
	}
	// 不是 CA，所以不能用 CheckSignatureFrom；直接拿它自己的公钥验签名。
	if err := c.CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature); err != nil {
		t.Fatalf("应是自签: %v", err)
	}
	if c.SerialNumber.BitLen() < 64 {
		t.Fatalf("序列号太短: %v", c.SerialNumber)
	}
	// 不写 -days 时 3650 天。
	if d := time.Until(c.NotAfter); d < 3649*24*time.Hour || d > 3651*24*time.Hour {
		t.Fatalf("有效期不对: %v", c.NotAfter)
	}
	pin := relaypin.OfCert(c)
	if !strings.Contains(out, pin) {
		t.Fatalf("输出里应有指纹 %s:\n%s", pin, out)
	}
	if !strings.Contains(out, `tls_cert = "`+crt+`"`) || !strings.Contains(out, `tls_key = "`+key+`"`) {
		t.Fatalf("输出里应有两行配置:\n%s", out)
	}
	// 私钥和证书是一对。
	if _, err := loadKeyPair(crt, key); err != nil {
		t.Fatal(err)
	}
}

func TestCertGenerateDaysAndDefaultHost(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	if code, _, e := runCertCmd(t, "generate", "-data", dir, "-days", "30"); code != exitOK {
		t.Fatal(e)
	}
	c := readCert(t, filepath.Join(dir, "tls.crt"))
	if d := time.Until(c.NotAfter); d < 29*24*time.Hour || d > 31*24*time.Hour {
		t.Fatalf("-days 30 的有效期不对: %v", c.NotAfter)
	}
	host, _ := os.Hostname()
	if !slices.Contains(c.DNSNames, "localhost") || (host != "" && !slices.Contains(c.DNSNames, strings.ToLower(host))) {
		t.Fatalf("不写 -host 时应是本机主机名和 localhost: %v", c.DNSNames)
	}
	for _, bad := range [][]string{{"-days", "0"}, {"-days", "-1"}, {"-host", ","}} {
		if code, _, _ := runCertCmd(t, append([]string{"generate", "-data", t.TempDir()}, bad...)...); code == exitOK {
			t.Errorf("%v 应失败", bad)
		}
	}
}

// 『生成自签证书』的"已有文件时不覆盖"。
func TestCertGenerateRefusesOverwrite(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	key := filepath.Join(dir, "tls.key")
	if err := os.WriteFile(key, []byte("原来的私钥"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runCertCmd(t, "generate", "-data", dir)
	if code == exitOK || !strings.Contains(errOut, "已存在") {
		t.Fatalf("应拒绝覆盖: %d %s", code, errOut)
	}
	if b, _ := os.ReadFile(key); string(b) != "原来的私钥" {
		t.Fatal("tls.key 被改了")
	}
	if _, err := os.Stat(filepath.Join(dir, "tls.crt")); err == nil {
		t.Fatal("不该写出 tls.crt")
	}
}

// 『生成自签证书』的"带 -force 时重新生成"。
func TestCertGenerateForce(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	_, out1, _ := runCertCmd(t, "generate", "-data", dir)
	code, out2, errOut := runCertCmd(t, "generate", "-data", dir, "-force")
	if code != exitOK {
		t.Fatal(errOut)
	}
	p1, p2 := pinRE.FindString(out1), pinRE.FindString(out2)
	if p1 == "" || p2 == "" || p1 == p2 {
		t.Fatalf("-force 应换一个指纹: %q %q", p1, p2)
	}
	if relaypin.OfCert(readCert(t, filepath.Join(dir, "tls.crt"))) != p2 {
		t.Fatal("文件里的证书不是新生成的那张")
	}
	if _, err := os.Stat(filepath.Join(dir, "tls.key.tmp")); err == nil {
		t.Fatal("临时文件没有清掉")
	}
}

// 『查看证书』的"查看"，以及 -json 和 tls_cert 配置优先。
func TestCertShow(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	_, gen, _ := runCertCmd(t, "generate", "-data", dir, "-host", "relay.example.com")
	pin := pinRE.FindString(gen)
	code, out, errOut := runCertCmd(t, "show", "-data", dir)
	if code != exitOK || !strings.Contains(out, pin) || !strings.Contains(out, "relay.example.com") || !strings.Contains(out, "到期") {
		t.Fatalf("%d %s\n%s", code, errOut, out)
	}
	code, out, _ = runCertCmd(t, "show", "-data", dir, "-json")
	var j struct {
		Pin      string    `json:"pin"`
		NotAfter time.Time `json:"notAfter"`
		Hosts    []string  `json:"hosts"`
		Path     string    `json:"path"`
	}
	if code != exitOK || json.Unmarshal([]byte(out), &j) != nil || j.Pin != pin || j.NotAfter.IsZero() || !slices.Contains(j.Hosts, "relay.example.com") {
		t.Fatalf("-json 的输出不对: %s", out)
	}

	// 配置里的 tls_cert 优先于数据目录里的 tls.crt。
	other := t.TempDir()
	_, gen2, _ := runCertCmd(t, "generate", "-data", other)
	mustWrite(t, filepath.Join(dir, "relay.toml"), []byte("token = \"token-0123456789abcdef\"\ntls_cert = \""+filepath.Join(other, "tls.crt")+"\"\ntls_key = \""+filepath.Join(other, "tls.key")+"\"\n"))
	_, out, _ = runCertCmd(t, "show", "-data", dir)
	if p := pinRE.FindString(gen2); !strings.Contains(out, p) {
		t.Fatalf("应显示 tls_cert 指向的证书 %s:\n%s", p, out)
	}
}

// 『查看证书』的"没有证书"。
func TestCertShowMissing(t *testing.T) {
	clearEnv(t)
	code, _, errOut := runCertCmd(t, "show", "-data", t.TempDir())
	if code == exitOK || !strings.Contains(errOut, "没有找到证书") {
		t.Fatalf("%d %s", code, errOut)
	}
	if code, _, _ := runCertCmd(t, "bogus", "-data", t.TempDir()); code == exitOK {
		t.Fatal("不认识的子命令应失败")
	}
}

func mustWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
