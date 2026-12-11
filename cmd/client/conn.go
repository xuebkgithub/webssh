package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/clientcfg"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

const directDialTimeout = 5 * time.Second

var errNoRelay = errors.New("未配置中继")

// routeError 是直连和中继都走不通时的错误，两条路径各自的原因都在里面。
type routeError struct {
	Direct, Relay error
}

func (e *routeError) Error() string {
	var b strings.Builder
	b.WriteString("连不上 Agent。直连：")
	b.WriteString(e.Direct.Error())
	b.WriteString("；中继：")
	b.WriteString(e.Relay.Error())
	if errors.Is(e.Relay, tunnel.ErrSubtokenExpired) {
		b.WriteString("。Relay 令牌已失效：Agent 的直连入口可达时执行 sync 会自动换新令牌；否则请在 Agent 上重新签发令牌并重新 join")
	}
	return b.String()
}

func (e *routeError) Unwrap() []error { return []error{e.Direct, e.Relay} }

// fatalError 标记不应该换一条路径重试的错误（例如 Gate 的主机公钥不符）。
type fatalError struct{ err error }

func (e *fatalError) Error() string { return e.err.Error() }
func (e *fatalError) Unwrap() error { return e.err }

// relayConfig 是连 Relay 用的设置：客户端不读环境变量代理。
func relayConfig(cfg *clientcfg.Config) tunnel.RelayConfig {
	rc := cfg.RelayConfig()
	rc.NoEnvProxy = true
	return rc
}

// gateNode 是 Gate 在 Relay 上的节点 ID；没有同步到时用调用方给的名字。
func gateNode(cfg *clientcfg.Config, fallback string) string {
	if cfg.GateNode != "" {
		return cfg.GateNode
	}
	return fallback
}

func dialDirect(ctx context.Context, addr string) (net.Conn, error) {
	if addr == "" {
		return nil, errors.New("没有配置直连地址（config set agent 主机:端口）")
	}
	d := net.Dialer{Timeout: directDialTimeout}
	return d.DialContext(ctx, "tcp", addr)
}

// connectVia 先直连 cfg.Agent，失败再经 Relay 连 Gate，对每条连到的字节流调用 try
// （try 失败时这里负责关闭连接）。两条都失败时返回 *routeError。direct 为 false 时只走 Relay，
// relay 为 false 时只走直连。
func connectVia[T any](ctx context.Context, cfg *clientcfg.Config, nodeID string, direct, relay bool, try func(net.Conn) (T, error)) (T, error) {
	var zero T
	attempt := func(nc net.Conn) (T, error) {
		v, err := try(nc)
		if err != nil {
			_ = nc.Close()
			return zero, err
		}
		return v, nil
	}
	derr := errors.New("已跳过")
	if direct {
		nc, err := dialDirect(ctx, cfg.Agent)
		if err == nil {
			v, aerr := attempt(nc)
			if aerr == nil {
				return v, nil
			}
			var fe *fatalError
			if errors.As(aerr, &fe) {
				return zero, aerr
			}
			err = aerr
		}
		derr = err
	}
	rerr := errNoRelay
	rc := relayConfig(cfg)
	switch {
	case !relay:
		rerr = errors.New("已跳过")
	case rc.Configured():
		nc, err := tunnel.RelayDial(ctx, rc, gateNode(cfg, nodeID))
		if err == nil {
			return attempt(nc)
		}
		rerr = err
	}
	return zero, &routeError{Direct: derr, Relay: rerr}
}

// transport 先直连 cfg.Agent（5 秒 TCP），失败再经 Relay 连 Gate；两条都失败返回 *routeError。
func transport(cfg *clientcfg.Config) tunnel.Transport {
	return func(ctx context.Context, nodeID string) (net.Conn, error) {
		return connectVia(ctx, cfg, nodeID, true, true, func(nc net.Conn) (net.Conn, error) { return nc, nil })
	}
}

// directOnly 只走直连。Relay 令牌失效时用它向 Agent 换新令牌。
func directOnly(cfg *clientcfg.Config) tunnel.Transport {
	return func(ctx context.Context, nodeID string) (net.Conn, error) {
		nc, err := dialDirect(ctx, cfg.Agent)
		if err != nil {
			return nil, fmt.Errorf("直连 Agent 失败：%w", err)
		}
		return nc, nil
	}
}

// parseHostKey 读 client.json 里存的 Gate 主机公钥（authorized_keys 格式的一行）。
func parseHostKey(line string) (ssh.PublicKey, bool) {
	if line == "" {
		return nil, false
	}
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	return k, err == nil
}

// fallbackConn 是直连失败后的备用路径：经 Relay 连 Gate。cause 是直连的失败原因，
// 两条都失败时一起报出。
func fallbackConn(cfg *clientcfg.Config) func(ctx context.Context, nodeID string, cause error) (net.Conn, error) {
	return func(ctx context.Context, nodeID string, cause error) (net.Conn, error) {
		rc := relayConfig(cfg)
		if !rc.Configured() {
			return nil, &routeError{Direct: cause, Relay: errNoRelay}
		}
		nc, err := tunnel.RelayDial(ctx, rc, gateNode(cfg, nodeID))
		if err != nil {
			return nil, &routeError{Direct: cause, Relay: err}
		}
		return nc, nil
	}
}

// directConn 只拨直连，错误原样返回（由 fallbackConn 并入两条路径的报告）。
func directConn(cfg *clientcfg.Config) tunnel.Transport {
	return func(ctx context.Context, _ string) (net.Conn, error) { return dialDirect(ctx, cfg.Agent) }
}

// newDialer 返回连 Gate 的发起端：登录名是客户端 ID，认证用 key，Gate 的主机公钥必须
// 与 join 时存下的 GateHostKey 一致。
func newDialer(cfg *clientcfg.Config, key ssh.Signer) *tunnel.Dialer {
	return &tunnel.Dialer{
		// 直连的 TCP 连不上或 SSH 握手没完成，都改走 Relay；公钥不符、认证被拒不换路径。
		Transport:        directConn(cfg),
		Fallback:         fallbackConn(cfg),
		HandshakeTimeout: handshakeWait,
		TunnelKey:        func() (ssh.Signer, error) { return key, nil },
		NodeKey: func(string) (ssh.PublicKey, bool) {
			return parseHostKey(cfg.GateHostKey)
		},
		User: cfg.ClientID,
	}
}
