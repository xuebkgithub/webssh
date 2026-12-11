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

// ProtoVersion 是本程序支持的最高隧道协议版本，MinProto 是最低的。版本写在 SSH 版本串里：
// 发起端报自己的最高版本，出口节点回两者中较低的那个，这条隧道就按它工作。
//
//	1  目标连接是 direct-tcpip 通道，由出口节点的主进程直接转发
//	2  增加 proxy@webssh 通道：目标连接由出口端的会话进程持有，隧道断开后可以续传
//	3  增加 shell@webssh 通道（打开对端机器自己的终端）和 caps@webssh 请求（问对端允许什么）
//	4  增加 files@webssh 通道（读写对端机器自己的磁盘），caps@webssh 的应答里多一项 files
//	5  增加 udp@webssh 通道（替对方转发 UDP 数据报），caps@webssh 的应答里多一项 udp
//	6  增加 attach@webssh 通道（接入对端正在运行的终端会话）、sessions@webssh 和
//	   endsession@webssh 请求（列出、结束对端的会话），caps@webssh 的应答里多一项 sessions
//	7  增加 openshell@webssh 请求（让对端新建一个本机终端会话，随后用 attach@webssh 接入它）；
//	   endsession@webssh 的内容多一项 IfUnused
//	8  增加 forwards@webssh 和 forwardctl@webssh 请求（列出、启动、停止对端的端口转发），
//	   caps@webssh 的应答里多一项 forwards
const (
	ProtoVersion = 8
	MinProto     = 1
)

// 版本 2 到 5 的通道类型、请求和拒绝原因。
const (
	udpChannel   = "udp@webssh"
	proxyChannel = "proxy@webssh"
	shellChannel = "shell@webssh"
	filesChannel = "files@webssh"
	capsRequest  = "caps@webssh"
	// retireRequest 告诉出口节点它已经被从账号的节点名单里移除，不用再当出口了。
	// 不随协议版本走：不认识它的旧版本会拒绝这个请求，发起端当作没通知到。
	retireRequest = "retire@webssh"
	resumeGone    = "RESUME_GONE"
	shellDisabled = "SHELL_DISABLED"

	// 版本 6：对端的终端会话。
	attachChannel     = "attach@webssh"
	sessionsRequest   = "sessions@webssh"
	endSessionRequest = "endsession@webssh"
	// 拒绝的原因，和 internal/peerwire 里的同名常量是同一组字符串。
	sessionsDisabled = "PEER_SESSIONS_DISABLED"
	sessionGone      = "SESSION_GONE"
	sessionNotReady  = "SESSION_NOT_READY"

	// 版本 7：让对端新建一个本机终端会话。
	openShellRequest     = "openshell@webssh"
	openShellUnsupported = "OPENSHELL_UNSUPPORTED"
)

// AttachRequest 是接入对端一个终端会话的请求。
type AttachRequest struct {
	// ID 是对端的会话 ID。
	ID string
	// Offset 是从会话输出的哪个绝对偏移开始要：第一次接入是 0，断开后重新接上是已经收到的位置。
	Offset int64
	// Client 标识这一次接入，重新接上时不变：对端据此让它沿用原来的角色。
	Client string
	// From 是发起一方自报的节点 ID，只用来记日志。出口节点认不出对方是哪一台。
	From string
	// ViaGate 为 true 表示接入来自远程客户端（经 Gate），不是本账号的另一台 Agent。
	// 由 Gate 设置，不在线路上传。
	ViaGate bool
}

// attachOpen 是 attach@webssh 通道的开通请求。
type attachOpen struct {
	ID     string
	Offset uint64
	Client string
	From   string
}

// sessionsQuery 是 sessions@webssh 和 endsession@webssh 请求的内容。列出时 ID 为空。
type sessionsQuery struct {
	ID   string
	From string
}

// endQuery 是版本 7 起 endsession@webssh 请求的内容。ssh 的编码不允许多出字段，所以它和
// sessionsQuery 是两种格式，按隧道协商下来的版本选用。
type endQuery struct {
	ID   string
	From string
	// IfUnused 为真时，只在这个会话除请求方之外没有别的连接附着时才结束它。
	IfUnused bool
}

// openShellQuery 是 openshell@webssh 请求的内容。
type openShellQuery struct {
	Cols uint32
	Rows uint32
	From string
}

// openShellReply 是它的应答（JSON）。Error 是 SHELL_DISABLED、OPENSHELL_UNSUPPORTED，
// 或者打不开终端的原因。
type openShellReply struct {
	Error string `json:"error,omitempty"`
	ID    string `json:"id,omitempty"`
}

// sessionsReply 是这两个请求的应答（JSON）。
type sessionsReply struct {
	Error    string          `json:"error,omitempty"`
	Sessions json.RawMessage `json:"sessions,omitempty"`
}

// PeerSessions 是出口节点提供"其他 Agent 列出、接入、结束本机的终端会话"所需的几个钩子。
type PeerSessions struct {
	// Allowed 报告本机现在是否允许。
	Allowed func() bool
	// List 返回本机对其他 Agent 可见的会话，JSON 数组。
	List func(from string) ([]byte, error)
	// End 结束一个会话。会话不存在或不可见时返回 ErrSessionGone。ifUnused 为真时，只在它除
	// 请求方之外没有别的连接附着时才结束，否则什么都不做并返回 nil。
	End func(id, from string, ifUnused bool) error
	// Attach 准备接入一个会话。成功时返回 serve，通道接受之后在上面调用，由它负责到通道关闭。
	// 会话不存在或不可见时返回 ErrSessionGone；其余错误（例如 ErrSessionNotReady）对方会重试。
	Attach func(req AttachRequest) (serve func(net.Conn), err error)
	// Denied 在因为没有允许而拒绝一个请求时调用：what 是 list、end 或 attach。可为 nil。
	Denied func(what, id, from string)
	// Open 新建一个本机终端会话，返回它的 ID（版本 7 的 openshell@webssh）。受 Exit.Shell 限制，
	// 不受 Allowed 限制。为 nil 时对方按不支持处理，退回 shell@webssh。
	Open func(cols, rows int, from string) (id string, err error)
	// Opened 报告会话 id 是不是自报为 from 的那台 Agent 用 Open 打开的。是的话，Allowed 为假时
	// 它对这个会话的接入和结束仍然放行（只要 Exit.Shell 允许）。ready 为假表示现在说不准
	// （主进程刚重启，会话还在接回来；或者正在退出）：这时不能答"没有允许"，对方会当作
	// 不必再试，要让它过一会儿再来。可为 nil。
	Opened func(id, from string) (opened, ready bool)
}

// Caps 是出口节点当前允许的可选功能。
type Caps struct {
	// Shell 表示它允许本账号的其他 Agent 打开它自己的终端。
	Shell bool `json:"shell"`
	// Files 表示它允许本账号的其他 Agent 读写它的磁盘。和 Shell 是同一个开关，
	// 旧版本的节点没有这一项。
	Files bool `json:"files"`
	// UDP 表示它能替对方转发 UDP 数据报（版本 5 起）。
	UDP bool `json:"udp"`
	// Sessions 表示它允许本账号的其他 Agent 列出、接入、结束它的终端会话（版本 6 起）。
	Sessions bool `json:"sessions"`
	// Forwards 表示它允许本账号的其他 Agent 查看和启停它的端口转发（版本 8 起）。
	Forwards bool `json:"forwards"`
}

// filesOpen 是 files@webssh 通道的开通请求。接回用 proxy@webssh 的 Resume。
type filesOpen struct {
	KeepSeconds uint32
}

// shellOpen 是 shell@webssh 通道的开通请求。接回已有的终端用 proxy@webssh 的 Resume。
type shellOpen struct {
	Cols        uint32
	Rows        uint32
	KeepSeconds uint32
}

const versionPrefix = "SSH-2.0-WebSSH_"

// ClientVersionString 是发起端的 SSH 版本串（带本程序支持的最高协议版本）。
// 自己做 SSH 握手的调用方（远程客户端的 join）用它，Gate 靠它协商协议版本。
func ClientVersionString() string { return versionPrefix + strconv.Itoa(ProtoVersion) }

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
	// ErrResumeGone 表示出口端已经没有要续传的那条连接（保留时间已过，或出口机重启过）。
	ErrResumeGone = errors.New("tunnel: 出口端的连接已不存在")
	// ErrShellDisabled 表示对端没有允许其他 Agent 打开它的终端。
	ErrShellDisabled = errors.New("tunnel: 对端没有允许其他 Agent 打开终端")
	// ErrShellUnsupported 表示对端的版本还不支持远程终端。
	ErrShellUnsupported = errors.New("tunnel: 对端的 Agent 版本不支持远程终端")
	// ErrOpenShellUnsupported 表示对端的版本还不支持 openshell@webssh。调用方退回 DialShell。
	ErrOpenShellUnsupported = errors.New("tunnel: 对端的 Agent 版本不支持在它那边新建终端会话")
	// ErrFilesUnsupported 表示对端的版本还不支持访问它的磁盘。
	ErrFilesUnsupported = errors.New("tunnel: 对端的 Agent 版本不支持访问它的文件")
	// ErrSessionsUnsupported 表示对端的版本还不支持查看和接入它的会话。
	ErrSessionsUnsupported = errors.New("tunnel: 对端的 Agent 版本不支持查看和接入它的会话，请先更新它")
	// ErrSessionsDisabled 表示对端没有允许其他 Agent 查看和接入它的会话。
	ErrSessionsDisabled = errors.New("tunnel: 对端没有允许其他 Agent 查看和接入它的会话")
	// ErrSessionGone 表示对端没有这个会话，或者它不对其他 Agent 可见。
	ErrSessionGone = errors.New("tunnel: 对端没有这个会话")
	// ErrSessionNotReady 由出口节点的 Attach 钩子返回：现在还说不准有没有这个会话（主进程刚
	// 重启，上一次运行留下的会话还在陆续接回来）。发起端收到的是可以重试的错误。
	ErrSessionNotReady = errors.New("tunnel: 对端还没准备好")
	// ErrUDPUnsupported 表示对端的版本还不支持 UDP 转发。
	ErrUDPUnsupported = errors.New("tunnel: 出口节点的 Agent 版本不支持 UDP 转发，请先更新它")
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
	// Pin 是固定的 Relay 证书公钥指纹（见 internal/relaypin），空表示按系统信任的 CA 校验。
	// 本机节点文件里写在这里；保险库的配置条目里写在顶层的 relayPin（见 internal/node）。
	Pin string `json:"pin,omitempty"`
	// User 是本机配置的 Vaultwarden 登录邮箱，随每个请求报给 Relay（X-WebSSH-User）。
	// 它不属于 Relay 设置本身，不写进保险库和本机文件：读出设置的地方各自填上。
	User string `json:"-"`
	// NoEnvProxy 为真时不读 HTTPS_PROXY、HTTP_PROXY、ALL_PROXY、NO_PROXY（远程客户端用）。
	// 不属于 Relay 设置本身，不序列化。
	NoEnvProxy bool `json:"-"`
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
	if c.User != "" {
		h.Set(relay.HeaderUser, relay.EncodeUser(c.User))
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

// AdminURL 是 Relay 地址上管理接口的地址（Relay 打开 admin_on_relay_port 时提供）：wss 换成
// https、ws 换成 http，保留地址里的路径前缀，去掉地址里的用户信息。path 是解码后的路径，
// rawPath 是它的编码形式（为空表示与 path 相同）。
func (c RelayConfig) AdminURL(path, rawPath, rawQuery string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(c.URL, "/"))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("%w: 地址无效", ErrRelayUnavailable)
	}
	switch u.Scheme {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	default:
		return nil, fmt.Errorf("%w: 地址应以 wss:// 或 ws:// 开头", ErrRelayUnavailable)
	}
	if rawPath == "" {
		rawPath = path
	}
	prefix := u.EscapedPath()
	u.Path, u.RawPath = u.Path+path, prefix+rawPath
	u.RawQuery, u.Fragment, u.User = rawQuery, "", nil
	return u, nil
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
	case "SUBTOKEN_EXPIRED":
		return ErrSubtokenExpired
	case "SUBTOKEN_FORBIDDEN":
		return ErrSubtokenForbidden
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
	conn, resp, err := websocket.Dial(ctx, target, &websocket.DialOptions{HTTPClient: c.HTTPClient(), HTTPHeader: c.header(nodeID), CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		if ce := certError(err); ce != nil {
			return nil, ce
		}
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

// NodesRequest 构造查询 Relay 版本和在线节点的请求，网络诊断用它来量各阶段的耗时。
func (c RelayConfig) NodesRequest(ctx context.Context) (*http.Request, error) {
	if !c.Configured() {
		return nil, ErrNotConfigured
	}
	target, err := c.endpoint("/v1/nodes", nil)
	if err != nil {
		return nil, err
	}
	target = strings.Replace(strings.Replace(target, "wss://", "https://", 1), "ws://", "http://", 1)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header = c.header("")
	return req, nil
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
	resp, err := c.HTTPClient().Do(req)
	if err != nil {
		if ce := certError(err); ce != nil {
			return nil, ce
		}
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
	// 版本号后面可以跟空格和说明，只取版本号。
	rest, _, _ = strings.Cut(strings.TrimSpace(rest), " ")
	n, err := strconv.Atoi(rest)
	return n, err == nil
}

// halfCloseGrace 是一个方向结束后，另一个方向最多再留多久。
const halfCloseGrace = 30 * time.Second

// pipeConns 在两条连接之间对拷。一个方向读到头时只关掉对面的写方向，让另一个方向把
// 剩下的数据送完（"发完请求就关写、再等应答"的用法靠这个）；过了 halfCloseGrace 还没完，
// 或者对面不支持只关写，就一起关掉。
func pipeConns(a, b io.ReadWriteCloser) {
	done := make(chan struct{}, 2)
	half := func(dst, src io.ReadWriteCloser) {
		io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); !ok || cw.CloseWrite() != nil {
			dst.Close()
		}
		done <- struct{}{}
	}
	go half(a, b)
	go half(b, a)
	<-done
	select {
	case <-done:
		a.Close()
		b.Close()
		return
	case <-time.After(halfCloseGrace):
	}
	a.Close()
	b.Close()
	<-done
}

// keepalive 定时发 SSH keepalive，失败就关闭连接。replyTimeout 大于 0 时，
// 这么久等不到应答也关闭：会话能续传的隧道宁可早点断开重建，也不要卡在一条
// 已经不通的连接上。
//
// every 是间隔；onRTT 非空时，每次收到应答就把往返时间告诉它。
func keepalive(conn ssh.Conn, stop <-chan struct{}, replyTimeout, every time.Duration, onRTT func(time.Duration)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			var timer *time.Timer
			if replyTimeout > 0 {
				timer = time.AfterFunc(replyTimeout, func() { conn.Close() })
			}
			sent := time.Now()
			_, _, err := conn.SendRequest("keepalive@webssh", true, nil)
			if timer != nil {
				timer.Stop()
			}
			if err != nil {
				conn.Close()
				return
			}
			if onRTT != nil {
				onRTT(time.Since(sent))
			}
		}
	}
}

// keepaliveReply 是版本 2 的隧道等保活应答的时间。
const keepaliveReply = 20 * time.Second

// proxyOpen 是 proxy@webssh 通道的开通请求。
type proxyOpen struct {
	// Resume 为空表示新建：让出口端连到 Host:Port。非空表示续传：接回名为 Resume 的那条连接。
	Resume string
	Host   string
	Port   uint32
	// KeepSeconds 是发起端不回来时，出口端保留连接的时长。
	KeepSeconds uint32
}

// chanConn 把 SSH 通道包成 net.Conn。
type chanConn struct {
	ssh.Channel
}

func (chanConn) LocalAddr() net.Addr              { return chanAddr{} }
func (chanConn) RemoteAddr() net.Addr             { return chanAddr{} }
func (chanConn) SetDeadline(time.Time) error      { return nil }
func (chanConn) SetReadDeadline(time.Time) error  { return nil }
func (chanConn) SetWriteDeadline(time.Time) error { return nil }

type chanAddr struct{}

func (chanAddr) Network() string { return "tunnel" }
func (chanAddr) String() string  { return "tunnel" }

// readVersionLine 读出对端的 SSH 版本行，返回其中的隧道协议版本，以及一条把读走的
// 字节放回去的连接。发起端一连上就发版本行，所以出口节点可以先看它再决定回哪个版本。
func readVersionLine(nc net.Conn) (proto int, ok bool, _ net.Conn, err error) {
	line := make([]byte, 0, 64)
	one := make([]byte, 1)
	for len(line) < 255 {
		if _, err := io.ReadFull(nc, one); err != nil {
			return 0, false, nil, err
		}
		line = append(line, one[0])
		if one[0] == '\n' {
			break
		}
	}
	proto, ok = peerProto([]byte(strings.TrimRight(string(line), "\r\n")))
	return proto, ok, &prefixConn{Conn: nc, prefix: line}, nil
}

type prefixConn struct {
	net.Conn
	prefix []byte
}

func (c *prefixConn) Read(p []byte) (int, error) {
	if len(c.prefix) > 0 {
		n := copy(p, c.prefix)
		c.prefix = c.prefix[n:]
		return n, nil
	}
	return c.Conn.Read(p)
}
