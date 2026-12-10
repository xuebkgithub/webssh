package main

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/xuebkgithub/webssh/internal/relaypin"
)

// tlsSetup 读中继端口的证书和私钥（tls_cert、tls_key），在日志里记下指纹和到期时间。
// 没有配置时返回 nil，中继端口照旧是明文。文件读不了或者两者不配对时返回错误，Relay 不启动。
// 证书快到期或已经过期只警告：Agent 固定的是公钥，过期的自签证书照样能用。
func tlsSetup(dataDir string, s settings, log *slog.Logger, now time.Time) (*tls.Config, error) {
	if s.TLSCert == "" && s.TLSKey == "" {
		return nil, nil
	}
	certPath, keyPath := resolvePath(dataDir, s.TLSCert), resolvePath(dataDir, s.TLSKey)
	pair, err := loadKeyPair(certPath, keyPath)
	if err != nil {
		return nil, err
	}
	leaf := pair.Leaf
	if leaf == nil {
		if leaf, err = x509.ParseCertificate(pair.Certificate[0]); err != nil {
			return nil, fmt.Errorf("证书 %s 解析不了: %w", certPath, err)
		}
	}
	pin := relaypin.OfCert(leaf)
	log.Info("中继端口已开启 TLS", "cert", certPath, "pin", pin, "notAfter", leaf.NotAfter.Format(time.RFC3339))
	switch left := leaf.NotAfter.Sub(now); {
	case left <= 0:
		log.Warn("中继端口的证书已经过期，照常启动。固定了指纹的 Agent 仍然能连；用公开 CA 证书的 Agent 会连不上，请换一张新的",
			"cert", certPath, "notAfter", leaf.NotAfter.Format(time.RFC3339))
	case left < certWarnBefore:
		log.Warn(fmt.Sprintf("中继端口的证书 %d 天内到期", int(left.Hours()/24)+1), "cert", certPath, "notAfter", leaf.NotAfter.Format(time.RFC3339))
	}
	return &tls.Config{
		Certificates: []tls.Certificate{pair},
		MinVersion:   tls.VersionTLS12,
		// 只用 HTTP/1.1：隧道和保险库中转都是 WebSocket，要 HTTP/1.1 的升级。
		NextProtos: []string{"http/1.1"},
	}, nil
}

// relayListener 监听中继端口。cfg 不为 nil 时只接受 TLS。
func relayListener(addr string, cfg *tls.Config) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	if cfg != nil {
		ln = tls.NewListener(ln, cfg)
	}
	return ln, nil
}
