package tunnel

import (
	"crypto/tls"
	"errors"
	"net/http"
	"sync"

	"github.com/xuebkgithub/webssh/internal/relaypin"
)

// 连 Relay 时的 TLS：Relay 设置里有证书指纹（Pin）时只认这把公钥，没有时按系统信任的 CA。
// 连 Relay 的每一处（查询节点、控制连接、发起连接、拨入配对、保险库中转、网络诊断）都用
// 这里给出的设置，不直接用 http.DefaultClient；relaytls_static_test.go 检查这一点。

var (
	// ErrCertMismatch 表示 Relay 的证书公钥与设置里固定的指纹不同：证书被换过，或者有人在中间冒充。
	ErrCertMismatch = errors.New("tunnel: Relay 证书的指纹与设置里的不一致")
	// ErrCertUntrusted 表示没有固定指纹，而 Relay 的证书不受系统信任（例如自签证书）。
	ErrCertUntrusted = errors.New("tunnel: Relay 的证书不受系统信任")
)

// CertError 是连 Relay 时的证书问题。Err 是 ErrCertMismatch 或 ErrCertUntrusted；Pin 是 Relay
// 此刻证书的指纹，界面让管理员拿它和 Relay 那边 webssh-relay cert show 的输出核对。
// 它同时也是 ErrRelayUnavailable。
type CertError struct {
	Err error
	Pin string
}

func (e *CertError) Error() string {
	if e.Pin == "" {
		return e.Err.Error()
	}
	return e.Err.Error() + "（Relay 证书的指纹是 " + e.Pin + "）"
}

func (e *CertError) Unwrap() []error { return []error{e.Err, ErrRelayUnavailable} }

// AsCertError 把连 Relay 时的错误里的证书问题转成 *CertError；不是证书问题时返回 nil。
// 给不经本包、自己向 Relay 地址发请求的地方用（例如管理请求）。
func AsCertError(err error) *CertError { return certError(err) }

// certError 把连接失败里的证书问题转成 *CertError；不是证书问题时返回 nil。
func certError(err error) *CertError {
	switch kind, pin := relaypin.Problem(err); kind {
	case relaypin.Mismatch:
		return &CertError{Err: ErrCertMismatch, Pin: pin}
	case relaypin.Untrusted:
		return &CertError{Err: ErrCertUntrusted, Pin: pin}
	}
	return nil
}

// TLSConfig 是连 Relay 用的 TLS 设置。没有指纹时为 nil，即系统默认的校验。
func (c RelayConfig) TLSConfig() *tls.Config { return relaypin.ClientConfig(c.Pin) }

// pinnedTransports 按指纹缓存传输，让连接可以复用。指纹的个数就是用过的 Relay 设置的个数，很少。
// 不读环境变量代理的传输另存一份（键带前缀）。
var pinnedTransports sync.Map // pin -> *http.Transport

// Transport 是连 Relay 用的 HTTP 传输：没有指纹时就是 http.DefaultTransport，有指纹时是它的
// 克隆，换上 TLSConfig。WebSocket 的升级请求由标准库自动只用 HTTP/1.1。
// NoEnvProxy 为真时总是用克隆并把 Proxy 置为 nil，不读 HTTPS_PROXY 等环境变量。
func (c RelayConfig) Transport() *http.Transport {
	if c.Pin == "" && !c.NoEnvProxy {
		return http.DefaultTransport.(*http.Transport)
	}
	key := c.Pin
	if c.NoEnvProxy {
		key = "noproxy|" + key
	}
	if t, ok := pinnedTransports.Load(key); ok {
		return t.(*http.Transport)
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	if c.Pin != "" {
		t.TLSClientConfig = c.TLSConfig()
	}
	if c.NoEnvProxy {
		t.Proxy = nil
	}
	actual, _ := pinnedTransports.LoadOrStore(key, t)
	return actual.(*http.Transport)
}

// HTTPClient 是连 Relay 用的 HTTP 客户端，见 Transport。
func (c RelayConfig) HTTPClient() *http.Client { return &http.Client{Transport: c.Transport()} }
