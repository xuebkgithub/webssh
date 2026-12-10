package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/clitable"
	"github.com/xuebkgithub/webssh/internal/relaypin"
)

// 中继端口的 TLS 证书：webssh-relay cert generate 生成自签证书，cert show 显示它的指纹。
// Relay 启动时只读 tls_cert、tls_key 指向的文件，不管证书从哪来（见 tlsSetup）。

const (
	certFile    = "tls.crt"
	keyFile     = "tls.key"
	defaultDays = 3650
	// 证书在这么久之内到期时，启动日志和 cert show 提醒。
	certWarnBefore = 30 * 24 * time.Hour
)

// certInfo 是一张证书里给人看的部分。
type certInfo struct {
	Path      string    `json:"path"`
	Hosts     []string  `json:"hosts"`
	NotBefore time.Time `json:"notBefore"`
	NotAfter  time.Time `json:"notAfter"`
	Pin       string    `json:"pin"`
}

func infoOf(path string, c *x509.Certificate) certInfo {
	hosts := append([]string{}, c.DNSNames...)
	for _, ip := range c.IPAddresses {
		hosts = append(hosts, ip.String())
	}
	return certInfo{Path: path, Hosts: hosts, NotBefore: c.NotBefore, NotAfter: c.NotAfter, Pin: relaypin.OfCert(c)}
}

// runCert 是 cert 子命令。
func runCert(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("webssh-relay cert", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() { printHelp(errOut) }
	dataDir := fs.String("data", defaultDataDir(), "数据目录")
	asJSON := fs.Bool("json", false, "输出 JSON")
	host := fs.String("host", "", "证书里的主机名和 IP，逗号分隔；不写时用本机的主机名和 localhost")
	days := fs.Int("days", defaultDays, "有效天数")
	force := fs.Bool("force", false, "已有 tls.crt 或 tls.key 时覆盖")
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
	if len(pos) != 1 || (pos[0] != "generate" && pos[0] != "show") {
		printHelp(errOut)
		return exitFailed
	}
	// 和别的管理命令一样：root 管理别的用户运行的 Relay 时换成那个用户，生成的文件它才读得了。
	if err := becomeOwner(*dataDir); err != nil {
		_, _ = fmt.Fprintln(errOut, "失败:", err)
		return exitFailed
	}
	var err error
	if pos[0] == "generate" {
		err = certGenerate(out, *dataDir, *host, *days, *force, *asJSON)
	} else {
		err = certShow(out, errOut, *dataDir, *asJSON)
	}
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "失败:", err)
		return exitFailed
	}
	return exitOK
}

// splitHosts 把 -host 拆成主机名和 IP。空的时候用本机的主机名和 localhost。
func splitHosts(spec string) (dns []string, ips []net.IP, err error) {
	var items []string
	if strings.TrimSpace(spec) == "" {
		if h, err := os.Hostname(); err == nil && h != "" {
			items = append(items, h)
		}
		items = append(items, "localhost")
	} else {
		for _, h := range strings.Split(spec, ",") {
			if h = strings.TrimSpace(h); h != "" {
				items = append(items, h)
			}
		}
		if len(items) == 0 {
			return nil, nil, errors.New("-host 里没有主机名或 IP")
		}
	}
	for _, h := range items {
		if ip := net.ParseIP(h); ip != nil {
			ips = append(ips, ip)
			continue
		}
		h = strings.ToLower(h)
		if strings.ContainsAny(h, " /:") {
			return nil, nil, fmt.Errorf("-host 里的 %q 不是主机名或 IP", h)
		}
		if !contains(dns, h) {
			dns = append(dns, h)
		}
	}
	return dns, ips, nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// newSelfSigned 生成一把 ECDSA P-256 私钥和用它自签的服务端证书。
func newSelfSigned(dns []string, ips []net.IP, notBefore time.Time, days int) (certPEM, keyPEM []byte, cert *x509.Certificate, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, nil, err
	}
	cn := "webssh-relay"
	if len(dns) > 0 {
		cn = dns[0]
	} else if len(ips) > 0 {
		cn = ips[0].String()
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             notBefore.Add(-5 * time.Minute), // 容忍两边的钟差一点
		NotAfter:              notBefore.Add(time.Duration(days) * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		DNSNames:              dns,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, nil, err
	}
	cert, err = x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, nil, err
	}
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}), cert, nil
}

func certGenerate(out io.Writer, dataDir, hostSpec string, days int, force, asJSON bool) error {
	if days < 1 {
		return errors.New("-days 至少是 1")
	}
	dns, ips, err := splitHosts(hostSpec)
	if err != nil {
		return err
	}
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	crt, key := filepath.Join(dir, certFile), filepath.Join(dir, keyFile)
	if !force {
		for _, p := range []string{crt, key} {
			if _, err := os.Lstat(p); err == nil {
				return fmt.Errorf("%s 已存在。要换一张证书（指纹会变，所有 Agent 要重新确认）就加 -force", p)
			}
		}
	}
	certPEM, keyPEM, cert, err := newSelfSigned(dns, ips, time.Now(), days)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// 先写私钥再写证书：中途失败时留下的是一把用不上的私钥，不是一张没有私钥的证书。
	if err := writeFileAtomic(key, keyPEM, 0o600); err != nil {
		return err
	}
	if err := writeFileAtomic(crt, certPEM, 0o644); err != nil {
		return err
	}
	info := infoOf(crt, cert)
	if asJSON {
		return writeJSONTo(out, map[string]any{"cert": info, "tls_cert": crt, "tls_key": key})
	}
	_, _ = fmt.Fprintf(out, "已生成自签证书，%s 到期。\n\n", info.NotAfter.Local().Format("2006-01-02"))
	_, _ = fmt.Fprintf(out, "证书公钥的指纹（Agent 保存 Relay 设置时要核对它）:\n  %s\n\n", info.Pin)
	_, _ = fmt.Fprintf(out, "把下面两行写进 relay.toml（Docker 用环境变量 WEBSSH_RELAY_TLS_CERT、WEBSSH_RELAY_TLS_KEY），重启 Relay:\n")
	_, _ = fmt.Fprintf(out, "tls_cert = %q\ntls_key = %q\n", crt, key)
	return nil
}

// certPath 是 cert show 要读的证书：配置里有 tls_cert 就用它，否则是数据目录里的 tls.crt。
func certPath(dataDir string) string {
	if s, _, _, err := loadFrom(dataDir, false); err == nil && s.TLSCert != "" {
		return resolvePath(dataDir, s.TLSCert)
	}
	return filepath.Join(dataDir, certFile)
}

// resolvePath 把相对路径当作相对数据目录。
func resolvePath(dataDir, p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(dataDir, p)
}

// readCertFile 读一个 PEM 文件里的第一张证书。
func readCertFile(path string) (*x509.Certificate, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	for {
		var b *pem.Block
		b, raw = pem.Decode(raw)
		if b == nil {
			return nil, fmt.Errorf("%s 里没有 PEM 格式的证书", path)
		}
		if b.Type == "CERTIFICATE" {
			return x509.ParseCertificate(b.Bytes)
		}
	}
}

func certShow(out, errOut io.Writer, dataDir string, asJSON bool) error {
	path := certPath(dataDir)
	c, err := readCertFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("没有找到证书 %s。用 webssh-relay cert generate 生成一张，或者在 relay.toml 里用 tls_cert 指定", path)
	}
	if err != nil {
		return fmt.Errorf("证书 %s 读不了: %w", path, err)
	}
	info := infoOf(path, c)
	if asJSON {
		return writeJSONTo(out, info)
	}
	tw := clitable.New(out)
	_, _ = fmt.Fprintf(tw, "文件\t%s\n", info.Path)
	_, _ = fmt.Fprintf(tw, "主机名\t%s\n", strings.Join(info.Hosts, ", "))
	_, _ = fmt.Fprintf(tw, "生效\t%s\n", info.NotBefore.Local().Format("2006-01-02 15:04:05"))
	_, _ = fmt.Fprintf(tw, "到期\t%s\n", info.NotAfter.Local().Format("2006-01-02 15:04:05"))
	_, _ = fmt.Fprintf(tw, "指纹\t%s\n", info.Pin)
	_ = tw.Flush()
	if left := time.Until(info.NotAfter); left < 0 {
		_, _ = fmt.Fprintln(errOut, "注意：这张证书已经过期。固定了指纹的 Agent 仍然能连；用公开 CA 证书的话要换一张新的")
	} else if left < certWarnBefore {
		_, _ = fmt.Fprintf(errOut, "注意：这张证书 %d 天内到期\n", int(left.Hours()/24)+1)
	}
	return nil
}

func writeJSONTo(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// loadKeyPair 读证书和私钥，检查两者配对。
func loadKeyPair(certPath, keyPath string) (tls.Certificate, error) {
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		if strings.Contains(err.Error(), "does not match") {
			return pair, fmt.Errorf("证书 %s 和私钥 %s 不配对（可能来自两次不同的生成）", certPath, keyPath)
		}
		return pair, fmt.Errorf("读不了证书 %s 或私钥 %s: %w", certPath, keyPath, err)
	}
	return pair, nil
}
