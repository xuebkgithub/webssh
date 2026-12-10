// Package netprobe 发一次 HTTP 请求，记下各个阶段花了多久。网络诊断和更新源的测试都用它。
package netprobe

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/relaypin"
)

// 请求走到的阶段，从前到后。
const (
	StageDNS      = "dns"
	StageConnect  = "connect"
	StageTLS      = "tls"
	StageResponse = "response"
	StageBody     = "body"
)

// Result 是一次探测的结果。耗时都是毫秒；没有走到的阶段为 0。
type Result struct {
	URL     string    `json:"url"`
	Checked time.Time `json:"checked"`
	// OK 表示收到了响应（不管状态码）。
	OK     bool `json:"ok"`
	Status int  `json:"status,omitempty"`
	// Stage 是失败时停在的阶段，成功时为空。
	Stage string `json:"stage,omitempty"`
	Error string `json:"error,omitempty"`

	DNSMs       float64 `json:"dnsMs"`
	ConnectMs   float64 `json:"connectMs"`
	TLSMs       float64 `json:"tlsMs"`
	FirstByteMs float64 `json:"firstByteMs"` // 从发出请求到收到第一个字节
	TotalMs     float64 `json:"totalMs"`

	// Addr 是实际连上的地址；经代理时是代理的地址。
	Addr string `json:"addr,omitempty"`
	// Proxied 表示这次请求经过了 HTTP 代理（环境变量或显式配置）。
	Proxied bool `json:"proxied,omitempty"`
	// CertExpires 是服务器证书的到期时间。
	CertExpires *time.Time `json:"certExpires,omitempty"`
	// CertIssue 是连 Relay 时的证书问题："mismatch"（固定的指纹不一致）、"untrusted"（证书不受
	// 系统信任），没有时为空；CertPin 是对方证书的指纹。见 internal/relaypin。
	CertIssue string `json:"certIssue,omitempty"`
	CertPin   string `json:"certPin,omitempty"`

	// Body 是响应体（最多 limit 字节），不进 JSON。
	Body []byte `json:"-"`
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// Do 发出 req 并返回各阶段的耗时。每次都新建连接，量到的是完整的握手过程。
// base 可以为 nil；非 nil 时沿用它的代理和 TLS 设置。limit 是响应体最多读多少字节。
func Do(req *http.Request, base *http.Transport, limit int64) Result {
	res := Result{URL: req.URL.String(), Checked: time.Now(), Stage: StageDNS}
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if base != nil {
		tr = base.Clone()
	}
	tr.DisableKeepAlives = true
	tr.TLSHandshakeTimeout = 10 * time.Second
	defer tr.CloseIdleConnections()

	var start, dnsStart, connStart, tlsStart, wrote time.Time
	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) { dnsStart = time.Now() },
		DNSDone: func(httptrace.DNSDoneInfo) {
			res.DNSMs = ms(time.Since(dnsStart))
			res.Stage = StageConnect
		},
		ConnectStart: func(_, _ string) {
			if connStart.IsZero() {
				connStart = time.Now()
			}
			res.Stage = StageConnect
		},
		ConnectDone: func(_, addr string, err error) {
			if err == nil {
				res.ConnectMs = ms(time.Since(connStart))
				res.Addr = addr
			}
		},
		TLSHandshakeStart: func() { tlsStart = time.Now(); res.Stage = StageTLS },
		TLSHandshakeDone: func(cs tls.ConnectionState, err error) {
			if err == nil {
				res.TLSMs = ms(time.Since(tlsStart))
				if len(cs.PeerCertificates) > 0 {
					t := cs.PeerCertificates[0].NotAfter
					res.CertExpires = &t
				}
			}
		},
		WroteRequest:         func(httptrace.WroteRequestInfo) { wrote = time.Now(); res.Stage = StageResponse },
		GotFirstResponseByte: func() { res.FirstByteMs = ms(time.Since(wrote)); res.Stage = StageBody },
	}
	if tr.Proxy != nil {
		if u, _ := tr.Proxy(req); u != nil {
			res.Proxied = true
		}
	}
	start = time.Now()
	resp, err := tr.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if err == nil {
		res.Status = resp.StatusCode
		res.Body, err = io.ReadAll(io.LimitReader(resp.Body, limit))
		resp.Body.Close()
	}
	res.TotalMs = ms(time.Since(start))
	if err != nil {
		res.Error = Explain(err)
		res.CertIssue, res.CertPin = relaypin.Problem(err)
		return res
	}
	res.OK, res.Stage = true, ""
	return res
}

// Explain 把网络错误写成给人看的一句话。
func Explain(err error) string {
	var dns *net.DNSError
	var certErr *tls.CertificateVerificationError
	var pinErr *relaypin.MismatchError
	switch {
	case errors.As(err, &pinErr):
		return "证书公钥的指纹与设置里的不一致：对方是 " + pinErr.Got
	case errors.As(err, &dns) && dns.IsNotFound:
		return "域名不存在"
	case errors.As(err, &dns):
		return "域名解析失败：" + dns.Err
	case errors.As(err, &certErr):
		return "证书校验失败：" + certErr.Err.Error()
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(err.Error(), "handshake timeout"):
		return "超时"
	case errors.Is(err, context.Canceled):
		return "已取消"
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		return op.Err.Error()
	}
	return err.Error()
}
