// Package tunnel 实现 Agent 之间的端到端隧道：在一条到对端的字节流上再跑一层
// SSH，出口节点是服务端。目标连接是这层 SSH 上的 direct-tcpip 通道。
// 字节流怎么来由传输决定：发起端是 Transport，出口节点是 Exit.Run（Relay）
// 或 Exit.Listen（任意 net.Listener）。
// 约定见 docs/接口与协议.md 第 5、6 节。
package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/relay"
)

// ProtoVersion 是 Agent 间隧道的协议版本，写在 SSH 版本串里交换。
const ProtoVersion = 1

const versionPrefix = "SSH-2.0-WebSSH_"

var (
	// ErrNodeOffline 表示出口节点没有连在 Relay 上。
	ErrNodeOffline = errors.New("tunnel: 出口节点不在线")
	// ErrRelayUnavailable 表示连不上 Relay，或 Relay 拒绝了请求。
	ErrRelayUnavailable = errors.New("tunnel: Relay 不可用")
	// ErrTunnelAuth 表示隧道两端互相认证失败：节点公钥不符，或账号隧道密钥被拒绝。
	ErrTunnelAuth = errors.New("tunnel: 隧道认证失败")
	// ErrProtoMismatch 表示两端的协议版本不兼容。
	ErrProtoMismatch = errors.New("tunnel: 协议版本不兼容")
	// ErrTunnelLost 表示到出口节点的隧道在使用中断开，重建一次后仍然不通。
	ErrTunnelLost = errors.New("tunnel: 到出口节点的隧道中断")
	// ErrNotConfigured 表示还没有配置 Relay。
	ErrNotConfigured = errors.New("tunnel: 尚未配置 Relay")
)

// TargetError 表示隧道是通的，但出口节点连不上目标地址。
type TargetError struct{ Reason string }

func (e *TargetError) Error() string { return "tunnel: 出口节点连不上目标: " + e.Reason }

// RelayConfig 是连接 Relay 需要的信息。
type RelayConfig struct {
	URL     string            `json:"url"`
	Token   string            `json:"token"`
	Headers map[string]string `json:"headers,omitempty"` // 例如 Cloudflare Access 的服务令牌
}

// Configured 报告 Relay 是否已配置。
func (c RelayConfig) Configured() bool { return c.URL != "" && c.Token != "" }

func (c RelayConfig) header(nodeID string) http.Header {
	h := http.Header{}
	for k, v := range c.Headers {
		h.Set(k, v)
	}
	h.Set("Authorization", "Bearer "+c.Token)
	h.Set(relay.HeaderProto, strconv.Itoa(relay.Proto))
	if nodeID != "" {
		h.Set(relay.HeaderNode, nodeID)
	}
	return h
}

func (c RelayConfig) endpoint(path string, query url.Values) (string, error) {
	u, err := url.Parse(strings.TrimRight(c.URL, "/"))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%w: 地址无效", ErrRelayUnavailable)
	}
	u.Path += path
	u.RawQuery = query.Encode()
	return u.String(), nil
}

// relayError 把 Relay 的 HTTP 错误响应转成内部错误。
func relayError(resp *http.Response, err error) error {
	if resp == nil {
		return fmt.Errorf("%w: %v", ErrRelayUnavailable, err)
	}
	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	json.Unmarshal(raw, &body)
	switch body.Code {
	case "NODE_OFFLINE":
		return ErrNodeOffline
	case "PROTO_UNSUPPORTED":
		return fmt.Errorf("%w: %s", ErrProtoMismatch, body.Message)
	case "UNAUTHORIZED":
		return fmt.Errorf("%w: Relay 令牌不正确", ErrRelayUnavailable)
	case "":
		return fmt.Errorf("%w: HTTP %d（这个地址可能不是 Relay）", ErrRelayUnavailable, resp.StatusCode)
	}
	return fmt.Errorf("%w: %s", ErrRelayUnavailable, body.Message)
}

func dialWS(ctx context.Context, c RelayConfig, path string, query url.Values, nodeID string) (*websocket.Conn, error) {
	if !c.Configured() {
		return nil, ErrNotConfigured
	}
	target, err := c.endpoint(path, query)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, target, &websocket.DialOptions{HTTPHeader: c.header(nodeID), CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return nil, relayError(resp, err)
	}
	conn.SetReadLimit(1 << 20)
	return conn, nil
}

// NodeStatus 是 Relay 报告的在线节点。
type NodeStatus struct {
	ID      string    `json:"id"`
	Since   time.Time `json:"since"`
	Version string    `json:"version"`
}

// RelayStatus 是 GET /v1/nodes 的响应。
type RelayStatus struct {
	Version string       `json:"version"`
	Latest  string       `json:"latest"`
	Proto   int          `json:"proto"`
	Nodes   []NodeStatus `json:"nodes"`
}

// QueryRelay 查询 Relay 的版本和在线节点。
func QueryRelay(ctx context.Context, c RelayConfig) (*RelayStatus, error) {
	if !c.Configured() {
		return nil, ErrNotConfigured
	}
	target, err := c.endpoint("/v1/nodes", nil)
	if err != nil {
		return nil, err
	}
	target = strings.Replace(strings.Replace(target, "wss://", "https://", 1), "ws://", "http://", 1)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header = c.header("")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRelayUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, relayError(resp, nil)
	}
	var st RelayStatus
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&st); err != nil {
		return nil, fmt.Errorf("%w: 响应无法解析", ErrRelayUnavailable)
	}
	return &st, nil
}

// peerProto 从 SSH 版本串里取出对端的隧道协议版本。
func peerProto(version []byte) (int, bool) {
	rest, ok := strings.CutPrefix(string(version), versionPrefix)
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(rest))
	return n, err == nil
}

func pipeConns(a, b io.ReadWriteCloser) {
	done := make(chan struct{}, 2)
	go func() { io.Copy(a, b); done <- struct{}{} }()
	go func() { io.Copy(b, a); done <- struct{}{} }()
	<-done
	a.Close()
	b.Close()
	<-done
}

// keepalive 每 30 秒发一次 SSH keepalive，失败就关闭连接。
func keepalive(conn ssh.Conn, stop <-chan struct{}) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if _, _, err := conn.SendRequest("keepalive@webssh", true, nil); err != nil {
				conn.Close()
				return
			}
		}
	}
}

// wsNetConn 把 WebSocket 包成字节流。Close 立即断开，不等对端的关闭握手。
func wsNetConn(c *websocket.Conn) net.Conn {
	ctx, cancel := context.WithCancel(context.Background())
	return &wsConn{Conn: websocket.NetConn(ctx, c, websocket.MessageBinary), ws: c, cancel: cancel}
}

type wsConn struct {
	net.Conn
	ws     *websocket.Conn
	cancel context.CancelFunc
}

func (c *wsConn) Close() error {
	c.cancel()
	return c.ws.CloseNow()
}
