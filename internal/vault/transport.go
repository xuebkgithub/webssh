package vault

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Tuning 是访问服务器时可以调整的几个参数。零值的字段用默认值。
type Tuning struct {
	// Connect 是建立连接加 TLS 握手的超时，每个地址单独计。
	Connect time.Duration
	// Request 是单次请求的超时，含读响应体。
	Request time.Duration
	// Retries 是同步遇到"连不上"时再试的次数；负数表示不重试。
	Retries int
}

// DefaultTuning 是默认的参数。
var DefaultTuning = Tuning{Connect: 8 * time.Second, Request: 30 * time.Second, Retries: 2}

func (t Tuning) withDefaults() Tuning {
	if t.Connect <= 0 {
		t.Connect = DefaultTuning.Connect
	}
	if t.Request <= 0 {
		t.Request = DefaultTuning.Request
	}
	if t.Retries == 0 {
		t.Retries = DefaultTuning.Retries
	} else if t.Retries < 0 {
		t.Retries = 0
	}
	return t
}

// 拨号的几个阶段，从前到后。
const (
	StageDNS      = "dns"
	StageConnect  = "connect"
	StageTLS      = "tls"
	StageResponse = "response"
	StageBody     = "body"
)

// DialError 表示服务器的所有地址都没有连上。
type DialError struct {
	Host string
	// Stage 是走得最远的那次尝试停在的阶段。
	Stage string
	// Tried 是试过的地址，按尝试的顺序。
	Tried []string
	Err   error
}

func (e *DialError) Error() string {
	what := map[string]string{StageDNS: "域名解析失败", StageConnect: "连接失败", StageTLS: "TLS 握手失败"}[e.Stage]
	if len(e.Tried) == 0 {
		return fmt.Sprintf("vault: %s %s: %v", e.Host, what, e.Err)
	}
	return fmt.Sprintf("vault: %s %s（试过 %s）: %v", e.Host, what, strings.Join(e.Tried, "、"), e.Err)
}

func (e *DialError) Unwrap() error { return e.Err }

// Timeout 让 url.Error 能认出这是超时。
func (e *DialError) Timeout() bool {
	var t interface{ Timeout() bool }
	return errors.Is(e.Err, context.DeadlineExceeded) || (errors.As(e.Err, &t) && t.Timeout())
}

// BodyError 表示响应头已经收到，响应体没有收完。
type BodyError struct {
	Got int64 // 已收到的字节数
	Err error
}

func (e *BodyError) Error() string {
	return fmt.Sprintf("vault: 响应没有收完（已收到 %d 字节）: %v", e.Got, e.Err)
}

func (e *BodyError) Unwrap() error { return e.Err }

// Stage 返回请求失败在哪个阶段；不是网络层面的失败时返回空串。
func Stage(err error) string {
	var de *DialError
	var be *BodyError
	var ue *url.Error
	switch {
	case errors.As(err, &de):
		return de.Stage
	case errors.As(err, &be):
		return StageBody
	case errors.As(err, &ue):
		return StageResponse
	}
	return ""
}

// Tried 返回连接失败时试过的地址。
func Tried(err error) []string {
	var de *DialError
	if errors.As(err, &de) {
		return de.Tried
	}
	return nil
}

var (
	// 一个地址迟迟没有结果时，隔这么久并行试下一个。
	dialStagger = 2 * time.Second
	// 失败过的地址在这段时间里排到最后。
	badAddrFor = 10 * time.Minute
	// 空闲连接保留多久。要比同步间隔长，下一次同步才能接着用，不必重新握手。
	idleConnKeep = 30 * time.Minute
)

// dialer 逐个地址地连服务器。标准库只在 TCP 连不上时才换地址；这里把 TLS 握手也算进去：
// 握手卡住的地址同样放弃，换下一个。
type dialer struct {
	connect func() time.Duration
	tls     *tls.Config // 为空用默认设置；测试里用它信任自签证书
	// tlsFor 不为空时每次握手前调用，它给的设置优先于 tls（为 nil 时用 tls）。连 Relay 的
	// 传输用它带上 Relay 证书的指纹：Relay 设置会在运行中改变。
	tlsFor func() *tls.Config
	lookup func(ctx context.Context, host string) ([]net.IPAddr, error)

	mu  sync.Mutex
	bad map[string]time.Time
}

func newTransport(connect func() time.Duration) (*http.Transport, *dialer) {
	d := &dialer{connect: connect, lookup: net.DefaultResolver.LookupIPAddr, bad: map[string]time.Time{}}
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return d.dial(ctx, addr, false)
		},
		// 经代理时标准库不走这里，由它自己握手。
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return d.dial(ctx, addr, true)
		},
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       idleConnKeep,
		ExpectContinueTimeout: time.Second,
	}, d
}

// order 排出尝试的顺序：IPv4 和 IPv6 交替，最近失败过的排到最后。
func (d *dialer) order(ips []net.IPAddr) []net.IPAddr {
	var v4, v6, mixed []net.IPAddr
	for _, ip := range ips {
		if ip.IP.To4() != nil {
			v4 = append(v4, ip)
		} else {
			v6 = append(v6, ip)
		}
	}
	// 解析结果里排在前面的那一族先试，和系统的偏好一致。
	first, second := v4, v6
	if len(ips) > 0 && ips[0].IP.To4() == nil {
		first, second = v6, v4
	}
	for i := 0; i < len(first) || i < len(second); i++ {
		if i < len(first) {
			mixed = append(mixed, first[i])
		}
		if i < len(second) {
			mixed = append(mixed, second[i])
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	var good, bad []net.IPAddr
	for _, ip := range mixed {
		if until, ok := d.bad[ip.String()]; ok && now.Before(until) {
			bad = append(bad, ip)
			continue
		}
		delete(d.bad, ip.String())
		good = append(good, ip)
	}
	return append(good, bad...)
}

func (d *dialer) mark(ip string, failed bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if failed {
		d.bad[ip] = time.Now().Add(badAddrFor)
	} else {
		delete(d.bad, ip)
	}
}

type dialResult struct {
	conn  net.Conn
	ip    string
	stage string
	err   error
}

func (d *dialer) dial(ctx context.Context, addr string, useTLS bool) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var ips []net.IPAddr
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IPAddr{{IP: ip}}
	} else {
		lctx, cancel := context.WithTimeout(ctx, d.connect())
		ips, err = d.lookup(lctx, host)
		cancel()
		if err != nil || len(ips) == 0 {
			if err == nil {
				err = errors.New("没有解析到地址")
			}
			return nil, &DialError{Host: host, Stage: StageDNS, Err: err}
		}
	}
	ips = d.order(ips)

	// 逐个开始，前一个 dialStagger 内没有结果就并行开下一个；谁先握手完成用谁的。
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan dialResult, len(ips))
	var tried []string
	waiting := map[string]bool{} // 已经开始、还没有结果的地址
	start := func(ip net.IPAddr) {
		tried = append(tried, ip.String())
		waiting[ip.String()] = true
		go func() { results <- d.dialOne(ctx, host, ip, port, useTLS) }()
	}
	next, pending := 0, 0
	launch := func() {
		start(ips[next])
		next++
		pending++
	}
	launch()
	timer := time.NewTimer(dialStagger)
	defer timer.Stop()
	fail := dialResult{stage: StageConnect}
	for pending > 0 {
		select {
		case <-timer.C:
			if next < len(ips) {
				launch()
				timer.Reset(dialStagger)
			}
		case r := <-results:
			pending--
			delete(waiting, r.ip)
			if r.err == nil {
				d.mark(r.ip, false)
				// 比它先开始却还没有结果的地址，下次排到后面：不然每次新建连接都要先等它 dialStagger。
				for ip := range waiting {
					d.mark(ip, true)
				}
				cancel()
				// 其余还在路上的，连上了也不要。
				go func(n int) {
					for ; n > 0; n-- {
						if r := <-results; r.conn != nil {
							r.conn.Close()
						}
					}
				}(pending)
				return r.conn, nil
			}
			if ctx.Err() == nil {
				d.mark(r.ip, true)
			}
			if fail.err == nil || r.stage == StageTLS {
				fail = r
			}
			if next < len(ips) && ctx.Err() == nil {
				launch()
				timer.Reset(dialStagger)
			}
		}
	}
	return nil, &DialError{Host: host, Stage: fail.stage, Tried: tried, Err: fail.err}
}

func (d *dialer) dialOne(ctx context.Context, host string, ip net.IPAddr, port string, useTLS bool) dialResult {
	r := dialResult{ip: ip.String(), stage: StageConnect}
	ctx, cancel := context.WithTimeout(ctx, d.connect())
	defer cancel()
	nd := net.Dialer{KeepAlive: 30 * time.Second}
	conn, err := nd.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
	if err != nil {
		r.err = err
		return r
	}
	if !useTLS {
		r.conn = conn
		return r
	}
	r.stage = StageTLS
	cfg := &tls.Config{}
	base := d.tls
	if d.tlsFor != nil {
		if c := d.tlsFor(); c != nil {
			base = c
		}
	}
	if base != nil {
		cfg = base.Clone()
	}
	if cfg.ServerName == "" {
		cfg.ServerName = host
	}
	tc := tls.Client(conn, cfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		conn.Close()
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("握手超时: %w", err)
		}
		r.err = err
		return r
	}
	r.conn = tc
	return r
}
