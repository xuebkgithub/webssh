// Package relaypin 是 Relay 证书公钥的指纹：Relay 的 cert 命令显示它，Agent 用它固定
// Relay 的证书。Relay 和 Agent 两边都引用这里，保证写法一致。
//
// 指纹是证书公钥（SubjectPublicKeyInfo）的 SHA-256，写作 "SHA256:" 加不带填充的
// 标准 base64，共 50 个字符，与 ssh.FingerprintSHA256 的写法相同。只取公钥，不取整张
// 证书：同一把私钥续期、改主机名之后指纹不变。
package relaypin

import (
	"crypto"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"strings"
)

const prefix = "SHA256:"

var enc = base64.RawStdEncoding.Strict()

// OfPublicKey 返回公钥的指纹。
func OfPublicKey(pub crypto.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", err
	}
	return ofSPKI(der), nil
}

// OfCert 返回证书公钥的指纹。
func OfCert(cert *x509.Certificate) string { return ofSPKI(cert.RawSubjectPublicKeyInfo) }

func ofSPKI(der []byte) string {
	sum := sha256.Sum256(der)
	return prefix + enc.EncodeToString(sum[:])
}

// Valid 报告 s 是不是一个写法正确的指纹：前缀 "SHA256:"，后面 43 个字符能解出 32 字节。
func Valid(s string) bool {
	rest, ok := strings.CutPrefix(s, prefix)
	if !ok || len(rest) != 43 {
		return false
	}
	b, err := enc.DecodeString(rest)
	return err == nil && len(b) == sha256.Size
}

// MismatchError 表示 Relay 出示的证书公钥与固定的指纹不同。Got 是对方证书实际的指纹，
// 对方没有出示证书时为空。
type MismatchError struct {
	Want, Got string
}

func (e *MismatchError) Error() string {
	return "Relay 证书的指纹 " + e.Got + " 与设置里的 " + e.Want + " 不一致"
}

// ClientConfig 是连 Relay 时用的 TLS 设置。pin 为空时返回 nil，即系统默认的校验（系统信任的
// CA 加主机名）。pin 不为空时只认公钥指纹等于 pin 的叶子证书，不看签发者、主机名和有效期：
// 自签证书没有链，地址常常是 IP，过期也不该让连接中断（到期由 Relay 的启动日志提醒）。
//
// InsecureSkipVerify 只是关掉标准库的链和主机名校验，校验由 VerifyConnection 接手；它在握手
// 完成之前执行，不通过时握手失败，HTTP 请求（和里面的令牌）一个字节都不会发出。握手本身
// 仍然要求对方用这把公钥对应的私钥签名，所以只拿到证书文件的人冒充不了。
func ClientConfig(pin string) *tls.Config {
	if pin == "" {
		return nil
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, //nolint:gosec // 校验在 VerifyConnection 里，见上面的说明
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return &MismatchError{Want: pin}
			}
			got := OfCert(cs.PeerCertificates[0])
			if subtle.ConstantTimeCompare([]byte(got), []byte(pin)) != 1 {
				return &MismatchError{Want: pin, Got: got}
			}
			return nil
		},
	}
}

// DynamicConfig 和 ClientConfig 一样校验，但指纹在每次握手时由 pin 取得，用于一个连着 Relay、
// 设置会在运行中改变、又不能每次换一个 *tls.Config 的传输（例如 http.Transport 经代理时自己握手，
// 只用它的 TLSClientConfig）。pin 返回空串时做和系统默认一样的校验：roots（为 nil 时是系统的
// CA）加主机名；失败时返回 *tls.CertificateVerificationError，Problem 认得出。
func DynamicConfig(pin func() string, roots *x509.CertPool) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, //nolint:gosec // 校验在 VerifyConnection 里，见 ClientConfig 的说明
		VerifyConnection: func(cs tls.ConnectionState) error {
			if p := pin(); p != "" {
				return ClientConfig(p).VerifyConnection(cs)
			}
			if len(cs.PeerCertificates) == 0 {
				return &tls.CertificateVerificationError{Err: errors.New("对方没有出示证书")}
			}
			opts := x509.VerifyOptions{Roots: roots, DNSName: cs.ServerName, Intermediates: x509.NewCertPool()}
			for _, c := range cs.PeerCertificates[1:] {
				opts.Intermediates.AddCert(c)
			}
			if _, err := cs.PeerCertificates[0].Verify(opts); err != nil {
				return &tls.CertificateVerificationError{UnverifiedCertificates: cs.PeerCertificates, Err: err}
			}
			return nil
		},
	}
}

// 证书问题的种类，见 Problem。
const (
	Mismatch  = "mismatch"  // 固定了指纹，对方的证书公钥与它不同
	Untrusted = "untrusted" // 没有固定指纹，对方的证书不受系统信任（例如自签证书）
)

// Problem 认出连接 Relay 失败里的证书问题，返回种类（Mismatch、Untrusted，不是证书问题时为
// 空串）和对方证书的指纹（拿不到时为空串）。
func Problem(err error) (kind, pin string) {
	var me *MismatchError
	var ve *tls.CertificateVerificationError
	switch {
	case errors.As(err, &me):
		return Mismatch, me.Got
	case errors.As(err, &ve):
		if len(ve.UnverifiedCertificates) > 0 {
			pin = OfCert(ve.UnverifiedCertificates[0])
		}
		return Untrusted, pin
	}
	return "", ""
}
