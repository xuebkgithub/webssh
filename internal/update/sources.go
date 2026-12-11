package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// 下载方式：加速前缀、代理、重试和续传。约定见 docs/网络诊断与连接状态方案.md 第 6 节。
//
// 加速站和代理都不需要被信任：清单验签，程序文件按清单里的 SHA-256 和大小校验，新版本号
// 必须高于当前版本。它们返回别的内容，结果只是更新失败。

// Net 是下载时用的网络设置。
type Net struct {
	// Mirrors 是加速前缀，例如 "https://gh-proxy.com/"：实际请求的地址是前缀加上完整的
	// GitHub 地址。按顺序尝试，都不行再直连。只在更新源是 github.com 时使用。
	Mirrors []string
	// Proxy 是 HTTP 或 SOCKS5 代理的地址；为空时沿用环境变量（HTTPS_PROXY 等）。
	Proxy string
	// NoEnvProxy 为真时，Proxy 为空就不经任何代理，不读环境变量（HTTPS_PROXY 等）。
	// 默认 false，Agent 和 Relay 的行为不变；远程客户端只从自己的配置取代理，要设成 true。
	NoEnvProxy bool
}

var (
	// 这么久收不到任何数据算中断。
	stallTimeout = 30 * time.Second
	// 同一个源上，一次下载中断后再试几次（带着已经下到的部分接着下）。
	fileRetries = 2
	// 重试之前等多久。
	retryPause = time.Second
)

// NormalizeMirror 检查并整理一个加速前缀：必须是 https，末尾补上斜杠。
func NormalizeMirror(s string) (string, error) {
	s = strings.TrimSpace(s)
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", fmt.Errorf("加速前缀 %q 无效：要写成 https://域名/ 的形式", s)
	}
	if !strings.HasSuffix(s, "/") {
		s += "/"
	}
	return s, nil
}

// NormalizeProxy 检查代理地址：http、https 或 socks5，可以带用户名和密码。空串表示不用。
func NormalizeProxy(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", errors.New("代理地址无效：要写成 http://主机:端口 或 socks5://主机:端口 的形式")
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
		return s, nil
	}
	return "", errors.New("代理只支持 http、https 和 socks5")
}

// RedactProxy 把代理地址里的密码换成 ***，日志和接口里显示用。
func RedactProxy(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.User == nil {
		return s
	}
	if _, has := u.User.Password(); !has {
		return s
	}
	return strings.Replace(s, u.User.String()+"@", u.User.Username()+":***@", 1)
}

// source 是一个下载的来源：直连，或者经某个加速前缀。
type source struct {
	label string // 日志里的叫法
	base  string // 清单所在的地址
}

func isGitHub(base string) bool {
	u, err := url.Parse(base)
	return err == nil && u.Scheme == "https" && u.Host == "github.com"
}

// sourcesFor 排出要试的来源：各个加速前缀按顺序，最后是直连。
func sourcesFor(base string, mirrors []string) []source {
	base = strings.TrimRight(base, "/")
	var out []source
	if isGitHub(base) {
		for _, m := range mirrors {
			if m, err := NormalizeMirror(m); err == nil {
				host := m
				if u, err := url.Parse(m); err == nil {
					host = u.Host
				}
				out = append(out, source{label: "经 " + host, base: m + base})
			}
		}
	}
	label := "直连"
	if len(out) == 0 {
		label = ""
	}
	return append(out, source{label: label, base: base})
}

const latestSuffix = "/releases/latest/download"

// fileBase 返回程序文件所在的地址。更新源是 GitHub 的"最新版本"时改用带版本号的地址：
// 清单和程序文件分两次取，发版的瞬间或加速站有缓存时，"最新"可能已经不是清单说的那一版。
func fileBase(base, version string) string {
	if i := strings.Index(base, "https://github.com/"); i >= 0 && strings.HasSuffix(base, latestSuffix) && isGitHub(base[i:]) {
		return strings.TrimSuffix(base, latestSuffix) + "/releases/download/v" + strings.TrimPrefix(version, "v")
	}
	return base
}

// newClient 按代理设置建一个 HTTP 客户端。没有总超时：读取时由 stallTimeout 把关。
func newClient(proxy string) (*http.Client, error) { return newClientNet(Net{Proxy: proxy}) }

// newClientNet 同 newClient，另外认 Net.NoEnvProxy。
func newClientNet(n Net) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = stallTimeout
	if n.NoEnvProxy {
		tr.Proxy = nil // 显式不用代理，不沿用克隆来的 ProxyFromEnvironment
	}
	if n.Proxy != "" {
		p, err := NormalizeProxy(n.Proxy)
		if err != nil {
			return nil, err
		}
		u, _ := url.Parse(p)
		tr.Proxy = http.ProxyURL(u)
	}
	return &http.Client{Transport: tr}, nil
}

// stallBody 包着响应体：隔了 stallTimeout 还没有读到数据就取消请求。
type stallBody struct {
	io.ReadCloser
	timer  *time.Timer
	cancel context.CancelFunc
	mu     sync.Mutex
	hit    bool
}

func (b *stallBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.timer.Reset(stallTimeout)
	}
	b.mu.Lock()
	stalled := b.hit
	b.mu.Unlock()
	if err != nil && stalled {
		err = fmt.Errorf("%v 没有收到数据", stallTimeout)
	}
	return n, err
}

func (b *stallBody) Close() error {
	b.timer.Stop()
	b.cancel()
	return b.ReadCloser.Close()
}

// get 发一个 GET 请求。from 大于 0 时带 Range，从这个偏移接着取。
func get(ctx context.Context, client *http.Client, target, userAgent string, from int64) (*http.Response, error) {
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	if from > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", from))
	}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		return nil, cleanErr(err)
	}
	b := &stallBody{ReadCloser: resp.Body, cancel: cancel}
	b.timer = time.AfterFunc(stallTimeout, func() {
		b.mu.Lock()
		b.hit = true
		b.mu.Unlock()
		cancel()
	})
	resp.Body = b
	return resp, nil
}

// cleanErr 去掉错误里的完整地址（太长，而且代理地址可能带密码），只留原因。
func cleanErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Timeout() {
			return errors.New("超时")
		}
		return ue.Err
	}
	return err
}

// fetchSmall 从一个地址取一个小文件。
func fetchSmall(ctx context.Context, client *http.Client, target, userAgent string, limit int64) ([]byte, error) {
	resp, err := get(ctx, client, target, userAgent, 0)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("超过大小上限")
	}
	return b, nil
}

// TestResult 是经某个来源读一次清单的结果。
type TestResult struct {
	OK      bool    `json:"ok"`
	Source  string  `json:"source"`
	Version string  `json:"version,omitempty"`
	Ms      float64 `json:"ms"`
	Error   string  `json:"error,omitempty"`
}

// TestSource 经指定的加速前缀（空是直连）和代理读一次清单并验签，量用了多久。
// 用来在保存设置之前试一试这个来源能不能用。
func TestSource(ctx context.Context, base, mirror, proxy, userAgent string) TestResult {
	if base == "" {
		base = DefaultBaseURL
	}
	res := TestResult{Source: "直连"}
	fail := func(err error) TestResult { res.Error = strings.TrimPrefix(err.Error(), "update: "); return res }
	srcs := sourcesFor(base, nil)
	if mirror != "" {
		if !isGitHub(strings.TrimRight(base, "/")) {
			return fail(errors.New("更新源不是 GitHub，加速前缀不起作用"))
		}
		m, err := NormalizeMirror(mirror)
		if err != nil {
			return fail(err)
		}
		srcs = sourcesFor(base, []string{m})
		res.Source = strings.TrimPrefix(srcs[0].label, "经 ")
	}
	pub, err := ParsePublicKey(PublicKey)
	if err != nil {
		return fail(err)
	}
	client, err := newClient(proxy)
	if err != nil {
		return fail(err)
	}
	defer client.CloseIdleConnections()
	start := time.Now()
	data, err := fetchSmall(ctx, client, srcs[0].base+"/manifest.json", userAgent, 1<<20)
	if err != nil {
		return fail(fmt.Errorf("读取版本清单失败：%w", err))
	}
	sig, err := fetchSmall(ctx, client, srcs[0].base+"/manifest.json.sig", userAgent, 4096)
	if err != nil {
		return fail(fmt.Errorf("读取清单签名失败：%w", err))
	}
	res.Ms = float64(time.Since(start).Microseconds()) / 1000
	m, err := VerifyManifest(pub, data, sig)
	if err != nil {
		return fail(err)
	}
	res.OK, res.Version = true, m.Version
	return res
}
