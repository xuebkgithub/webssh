package tunnel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const tunnelIdle = 5 * time.Minute

// Transport 取得一条到出口节点的字节流，隧道的 SSH 层跑在它上面。
// ctx 只管建立连接这一步；返回的连接一直有效，直到被关闭。
type Transport func(ctx context.Context, nodeID string) (net.Conn, error)

// RelayTransport 经 Relay 配对出到出口节点的连接。cfg 在每次建立时读取。
func RelayTransport(cfg func() RelayConfig) Transport {
	return func(ctx context.Context, nodeID string) (net.Conn, error) {
		ws, err := dialWS(ctx, cfg(), "/v1/connect", url.Values{"node": {nodeID}}, "")
		if err != nil {
			return nil, err
		}
		return wsNetConn(ws), nil
	}
}

// Dialer 是发起端：经 Transport 连到出口节点，在隧道里拨目标地址。
// 一对 Agent 之间只保持一条隧道，所有目标连接共用，空闲 5 分钟后关闭。
type Dialer struct {
	Transport Transport
	// 下面两项在每次建立隧道时读取，来自解锁后的保险库。
	TunnelKey func() (ssh.Signer, error)
	NodeKey   func(nodeID string) (ssh.PublicKey, bool)
	// Log 记录隧道的建立与关闭，可为 nil。
	Log *slog.Logger

	mu      sync.Mutex
	tunnels map[string]*clientTunnel
}

type clientTunnel struct {
	client   *ssh.Client
	stop     chan struct{}
	open     int
	lastUsed time.Time
}

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

func (d *Dialer) log() *slog.Logger {
	if d.Log == nil {
		return discard
	}
	return d.Log
}

// Dial 经指定的出口节点连到 addr（host:port）。
func (d *Dialer) Dial(ctx context.Context, nodeID, addr string) (net.Conn, error) {
	for attempt := 0; ; attempt++ {
		t, err := d.tunnel(ctx, nodeID)
		if err != nil {
			return nil, err
		}
		conn, err := t.client.DialContext(ctx, "tcp", addr)
		if err == nil {
			return &trackedConn{Conn: conn, release: func() { d.release(t) }}, nil
		}
		d.release(t)
		var oce *ssh.OpenChannelError
		if errors.As(err, &oce) {
			return nil, &TargetError{Reason: oce.Message}
		}
		// 隧道本身断了（Relay 重启、网络切换等）：丢掉重建一次。
		d.log().Warn("隧道在使用中断开", "node", nodeID, "err", err, "retry", attempt == 0)
		d.drop(nodeID, t)
		if attempt > 0 || ctx.Err() != nil {
			return nil, ErrTunnelLost
		}
	}
}

// tunnel 返回到某个节点的隧道，没有就建立。返回前已把使用计数加一。
func (d *Dialer) tunnel(ctx context.Context, nodeID string) (*clientTunnel, error) {
	// 每次都核对节点还在名单里：被移除的节点，已有的隧道也不再使用。
	hostKey, ok := d.NodeKey(nodeID)
	d.mu.Lock()
	if t := d.tunnels[nodeID]; t != nil {
		if !ok {
			delete(d.tunnels, nodeID)
			d.mu.Unlock()
			t.close()
			return nil, fmt.Errorf("%w: 配置里没有这个出口节点", ErrNodeOffline)
		}
		t.open++
		t.lastUsed = time.Now()
		d.mu.Unlock()
		return t, nil
	}
	d.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: 配置里没有这个出口节点", ErrNodeOffline)
	}
	signer, err := d.TunnelKey()
	if err != nil {
		return nil, err
	}
	if d.Transport == nil {
		return nil, ErrNotConfigured
	}
	// 隧道的生命周期独立于发起这次连接的请求。
	started := time.Now()
	nc, err := d.Transport(ctx, nodeID)
	if err != nil {
		d.log().Warn("连不到出口节点", "node", nodeID, "err", err, "took", time.Since(started))
		return nil, err
	}
	transportTook := time.Since(started)
	want := hostKey.Marshal()
	keyOK := true
	cfg := &ssh.ClientConfig{
		User:          "webssh",
		Auth:          []ssh.AuthMethod{ssh.PublicKeys(signer)},
		ClientVersion: versionPrefix + strconv.Itoa(ProtoVersion),
		// 只要节点登记时的那一种公钥，并严格比对。
		HostKeyAlgorithms: []string{hostKey.Type()},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if !bytes.Equal(key.Marshal(), want) {
				keyOK = false
				return errors.New("节点公钥与保险库里登记的不一致")
			}
			return nil
		},
		Timeout: 20 * time.Second,
	}
	// 请求在握手期间被取消时，关掉连接让握手立即返回。
	stopHandshake := context.AfterFunc(ctx, func() { nc.Close() })
	nc.SetDeadline(time.Now().Add(20 * time.Second))
	conn, chans, reqs, err := ssh.NewClientConn(nc, nodeID, cfg)
	stopHandshake()
	if err != nil {
		nc.Close()
		d.log().Warn("隧道握手失败", "node", nodeID, "err", err, "nodeKeyMatched", keyOK)
		switch {
		case !keyOK:
			return nil, fmt.Errorf("%w: 节点公钥与保险库里登记的不一致", ErrTunnelAuth)
		case strings.Contains(err.Error(), "unable to authenticate"):
			return nil, fmt.Errorf("%w: 出口节点拒绝了账号隧道密钥，它可能需要重新登记", ErrTunnelAuth)
		case ctx.Err() != nil:
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: 出口节点没有应答（%v）", ErrNodeOffline, err)
	}
	nc.SetDeadline(time.Time{})
	if p, ok := peerProto(conn.ServerVersion()); !ok || p != ProtoVersion {
		conn.Close()
		who := "出口节点"
		if ok && p > ProtoVersion {
			who = "本机"
		}
		return nil, fmt.Errorf("%w: 请先更新%s的 Agent", ErrProtoMismatch, who)
	}
	t := &clientTunnel{client: ssh.NewClient(conn, chans, reqs), stop: make(chan struct{}), open: 1, lastUsed: time.Now()}
	go keepalive(conn, t.stop)

	d.mu.Lock()
	if d.tunnels == nil {
		d.tunnels = map[string]*clientTunnel{}
	}
	if existing := d.tunnels[nodeID]; existing != nil {
		// 并发建立了两条，留先来的那条。
		existing.open++
		existing.lastUsed = time.Now()
		d.mu.Unlock()
		t.close()
		return existing, nil
	}
	d.tunnels[nodeID] = t
	d.mu.Unlock()
	d.log().Info("到出口节点的隧道已建立", "node", nodeID, "transport", transportTook, "total", time.Since(started))
	go d.watch(nodeID, t)
	return t, nil
}

func (t *clientTunnel) close() {
	select {
	case <-t.stop:
	default:
		close(t.stop)
	}
	t.client.Close()
}

func (d *Dialer) release(t *clientTunnel) {
	d.mu.Lock()
	t.open--
	t.lastUsed = time.Now()
	d.mu.Unlock()
}

func (d *Dialer) drop(nodeID string, t *clientTunnel) {
	d.mu.Lock()
	if d.tunnels[nodeID] == t {
		delete(d.tunnels, nodeID)
	}
	d.mu.Unlock()
	t.close()
}

// watch 在隧道断开或空闲超时后清理。
func (d *Dialer) watch(nodeID string, t *clientTunnel) {
	dead := make(chan struct{})
	go func() { t.client.Wait(); close(dead) }()
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-dead:
			d.log().Info("到出口节点的隧道已断开", "node", nodeID)
			d.drop(nodeID, t)
			return
		case <-tick.C:
			d.mu.Lock()
			idle := t.open <= 0 && time.Since(t.lastUsed) > tunnelIdle
			d.mu.Unlock()
			if idle {
				d.log().Info("到出口节点的隧道空闲，已关闭", "node", nodeID)
				d.drop(nodeID, t)
				return
			}
		}
	}
}

// Active 返回正在使用的隧道数量。
func (d *Dialer) Active() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.tunnels)
}

// Close 关闭所有隧道（保险库锁定或程序退出时）。
func (d *Dialer) Close() {
	d.mu.Lock()
	all := d.tunnels
	d.tunnels = nil
	d.mu.Unlock()
	for _, t := range all {
		t.close()
	}
}

type trackedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *trackedConn) Close() error {
	c.once.Do(c.release)
	return c.Conn.Close()
}
