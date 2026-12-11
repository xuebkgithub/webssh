package tunnel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/logx"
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
	// NodeName 返回出口节点的名称，日志里用；可为 nil，查不到时返回空。
	NodeName func(nodeID string) string
	// OnRelayClose 在 Relay 的管理员要求断开一条通道、这边照做之前调用，可为 nil。见 report.go。
	OnRelayClose func(nodeID string, ch ChannelInfo)
	// Locked 报告保险库现在是不是锁着。锁着的时候查不到节点名单，已经建好的隧道照常使用
	// （建的时候核对过对端的身份），只是不能新建。可为 nil。
	Locked func() bool
	// User 是 SSH 登录名，为空时用 "webssh"。客户端连 Gate 时可以填自己的客户端 ID。
	User string
	// Fallback 是可选的备用路径：Transport 返回错误，或者经 Transport 连上后 SSH 握手没完成
	// （不是公钥不符、也不是认证被拒）时调用一次，cause 是前一条路径的失败原因。可为 nil。
	Fallback func(ctx context.Context, nodeID string, cause error) (net.Conn, error)
	// HandshakeTimeout 是 SSH 握手的时限，为 0 时是 20 秒。
	HandshakeTimeout time.Duration

	mu      sync.Mutex
	tunnels map[string]*clientTunnel
}

type clientTunnel struct {
	client *ssh.Client
	// proto 是这条隧道协商出的协议版本。
	proto int
	// probe 表示这条隧道是为了查询对端的功能才建的，还没有别的用途。
	probe    bool
	stop     chan struct{}
	open     int
	lastUsed time.Time
	// rtt 是最近一次保活或探测的往返时间（纳秒），没有量过为 0。
	rtt atomic.Int64
	// chans 是这条隧道里的通道和向 Relay 的上报，见 report.go。
	chans *channels
}

// clientKeepalive 是发起端隧道的保活间隔。
var clientKeepalive = 10 * time.Second

// RTT 返回到指定节点的隧道最近一次量到的往返时间：本机到出口节点，含途经的 Relay 或
// Tailscale。没有隧道或还没量过时返回 0。
func (d *Dialer) RTT(nodeID string) time.Duration {
	d.mu.Lock()
	t := d.tunnels[nodeID]
	d.mu.Unlock()
	if t == nil {
		return 0
	}
	return time.Duration(t.rtt.Load())
}

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

func (d *Dialer) log() *slog.Logger {
	if d.Log == nil {
		return discard
	}
	return d.Log
}

// nodeLog 返回记着是哪个出口节点的日志，供按机器筛选。
func (d *Dialer) nodeLog(nodeID string) *slog.Logger {
	name := nodeID
	if d.NodeName != nil {
		if n := d.NodeName(nodeID); n != "" {
			name = n
		}
	}
	return logx.Machine(d.log(), nodeID, name)
}

// Dial 经指定的出口节点连到 addr（host:port）。连接由出口节点的主进程直接转发，
// 隧道断开它就断开。
func (d *Dialer) Dial(ctx context.Context, nodeID, addr string) (net.Conn, error) {
	conn, _, err := d.open(ctx, nodeID, Label{Kind: "tcp", Target: addr}, func(t *clientTunnel) (net.Conn, bool, error) {
		conn, err := t.client.DialContext(ctx, "tcp", addr)
		return conn, false, err
	})
	return conn, err
}

// DialProxy 经指定的出口节点连到 addr。出口节点支持时，目标连接由它那边的会话进程持有，
// 返回的是到那个会话进程的一条载体，resumable 为 true：上面要跑续传协议，隧道断开后
// 用 Resume 重新取一条载体。出口节点是旧版本时和 Dial 一样，resumable 为 false。
// keep 是发起端不回来时出口端保留连接的时长。
func (d *Dialer) DialProxy(ctx context.Context, nodeID, addr string, keep time.Duration) (conn net.Conn, resumable bool, err error) {
	host, portStr, err := net.SplitHostPort(addr)
	port, perr := strconv.Atoi(portStr)
	if err != nil || perr != nil || port < 1 || port > 65535 {
		return nil, false, &TargetError{Reason: "目标地址无效"}
	}
	return d.open(ctx, nodeID, Label{Kind: "ssh", Target: addr}, func(t *clientTunnel) (net.Conn, bool, error) {
		if t.proto < 2 {
			conn, err := t.client.DialContext(ctx, "tcp", addr)
			return conn, false, err
		}
		conn, err := openProxy(ctx, t.client, proxyOpen{Host: host, Port: uint32(port), KeepSeconds: uint32(keep / time.Second)})
		return conn, true, err
	})
}

// DialUDP 让指定的出口节点替本机往 addr 收发 UDP 数据报。出口节点是旧版本时返回
// ErrUDPUnsupported。
func (d *Dialer) DialUDP(ctx context.Context, nodeID, addr string) (*DatagramConn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	port, perr := strconv.Atoi(portStr)
	if err != nil || perr != nil || port < 1 || port > 65535 {
		return nil, &TargetError{Reason: "目标地址无效"}
	}
	conn, _, err := d.open(ctx, nodeID, Label{Kind: "udp", Target: addr}, func(t *clientTunnel) (net.Conn, bool, error) {
		if t.proto < 5 {
			return nil, false, ErrUDPUnsupported
		}
		conn, err := openChannel(ctx, t.client, udpChannel, ssh.Marshal(&udpOpen{Host: host, Port: uint32(port)}))
		return conn, false, err
	})
	if err != nil {
		return nil, err
	}
	return NewDatagramConn(conn), nil
}

// DialShell 让指定的节点打开它自己机器上的终端。返回的是到那边会话进程的载体，
// 上面跑续传协议，断开后同样用 Resume 重新取。
func (d *Dialer) DialShell(ctx context.Context, nodeID string, cols, rows int, keep time.Duration) (net.Conn, error) {
	conn, _, err := d.open(ctx, nodeID, Label{Kind: "shell"}, func(t *clientTunnel) (net.Conn, bool, error) {
		if t.proto < 3 {
			return nil, false, ErrShellUnsupported
		}
		ch, reqs, err := t.client.OpenChannel(shellChannel, ssh.Marshal(&shellOpen{Cols: uint32(cols), Rows: uint32(rows), KeepSeconds: uint32(keep / time.Second)}))
		if err != nil {
			return nil, false, err
		}
		go ssh.DiscardRequests(reqs)
		return chanConn{ch}, true, nil
	})
	var te *TargetError
	if errors.As(err, &te) && te.Reason == shellDisabled {
		return nil, ErrShellDisabled
	}
	return conn, err
}

// DialFiles 让指定的节点在一条续传流上提供它自己磁盘的 SFTP 服务。返回的载体和
// DialShell 的一样用。对端没有允许时返回 ErrShellDisabled。
func (d *Dialer) DialFiles(ctx context.Context, nodeID string, keep time.Duration) (net.Conn, error) {
	conn, _, err := d.open(ctx, nodeID, Label{Kind: "files"}, func(t *clientTunnel) (net.Conn, bool, error) {
		if t.proto < 4 {
			return nil, false, ErrFilesUnsupported
		}
		ch, reqs, err := t.client.OpenChannel(filesChannel, ssh.Marshal(&filesOpen{KeepSeconds: uint32(keep / time.Second)}))
		if err != nil {
			return nil, false, err
		}
		go ssh.DiscardRequests(reqs)
		return chanConn{ch}, true, nil
	})
	var te *TargetError
	if errors.As(err, &te) && te.Reason == shellDisabled {
		return nil, ErrShellDisabled
	}
	return conn, err
}

// DialAttach 接入指定节点上一个正在运行的终端会话，返回的流上跑 internal/peerwire 的帧。
// 对端版本太旧返回 ErrSessionsUnsupported，没有允许返回 ErrSessionsDisabled，
// 没有这个会话返回 ErrSessionGone。
func (d *Dialer) DialAttach(ctx context.Context, nodeID string, req AttachRequest) (net.Conn, error) {
	conn, _, err := d.open(ctx, nodeID, Label{Kind: "attach"}, func(t *clientTunnel) (net.Conn, bool, error) {
		if t.proto < 6 {
			return nil, false, ErrSessionsUnsupported
		}
		ch, reqs, err := t.client.OpenChannel(attachChannel, ssh.Marshal(&attachOpen{ID: req.ID, Offset: uint64(max(req.Offset, 0)), Client: req.Client, From: req.From}))
		if err != nil {
			return nil, false, err
		}
		go ssh.DiscardRequests(reqs)
		return chanConn{ch}, true, nil
	})
	var te *TargetError
	if errors.As(err, &te) {
		switch te.Reason {
		case sessionsDisabled:
			return nil, ErrSessionsDisabled
		case sessionGone:
			return nil, ErrSessionGone
		}
	}
	return conn, err
}

// Sessions 列出指定节点上对其他 Agent 可见的终端会话，返回 JSON 数组。from 是本机自报的节点 ID。
func (d *Dialer) Sessions(ctx context.Context, nodeID, from string) ([]byte, error) {
	r, err := d.sessionsRequest(ctx, nodeID, sessionsRequest, sessionsQuery{From: from})
	if err != nil {
		return nil, err
	}
	if len(r.Sessions) == 0 {
		return []byte("[]"), nil
	}
	return r.Sessions, nil
}

// EndSession 结束指定节点上的一个终端会话。
func (d *Dialer) EndSession(ctx context.Context, nodeID, id, from string) error {
	return d.endSession(ctx, nodeID, id, from, false)
}

// EndSessionIfUnused 让指定的节点在会话除本机之外没有别的连接附着时结束它，否则不动。
// 只用于本机用 OpenShell 打开的会话，所以对端版本不够时返回的也是那一组错误：低于 6 是
// ErrSessionsUnsupported，6 是 ErrOpenShellUnsupported，都不发请求。
func (d *Dialer) EndSessionIfUnused(ctx context.Context, nodeID, id, from string) error {
	return d.endSession(ctx, nodeID, id, from, true)
}

func (d *Dialer) endSession(ctx context.Context, nodeID, id, from string, ifUnused bool) error {
	var reply sessionsReply
	err := d.request(ctx, nodeID, 6, ErrSessionsUnsupported, endSessionRequest, func(proto int) ([]byte, error) {
		if proto >= 7 {
			return ssh.Marshal(&endQuery{ID: id, From: from, IfUnused: ifUnused}), nil
		}
		if ifUnused {
			return nil, ErrOpenShellUnsupported
		}
		return ssh.Marshal(&sessionsQuery{ID: id, From: from}), nil
	}, nil, &reply)
	if err != nil {
		return err
	}
	return sessionsError(reply.Error)
}

// OpenShell 让指定的节点在它那边新建一个本机终端会话，返回会话 ID；随后用 DialAttach 接入它。
// from 是本机自报的节点 ID，对端把它记为会话的打开者。对端没有允许时返回 ErrShellDisabled，
// 版本低于 7 或没有这项功能时返回 ErrOpenShellUnsupported（调用方退回 DialShell），
// 打不开终端时返回 *TargetError。
func (d *Dialer) OpenShell(ctx context.Context, nodeID string, cols, rows int, from string) (string, error) {
	var reply openShellReply
	err := d.request(ctx, nodeID, 7, ErrOpenShellUnsupported, openShellRequest, func(int) ([]byte, error) {
		return ssh.Marshal(&openShellQuery{Cols: uint32(max(cols, 0)), Rows: uint32(max(rows, 0)), From: from}), nil
	}, func(payload []byte) {
		// 本机已经不等了，对端才答复说建好了：这个会话没人会用，让对端收掉。
		var late openShellReply
		if json.Unmarshal(payload, &late) != nil || late.ID == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := d.endSession(ctx, nodeID, late.ID, from, true); err != nil {
			d.nodeLog(nodeID).Warn("没能让对端收掉没人用的终端，它会按保留时长回收", "session", late.ID, "err", err)
		}
	}, &reply)
	if err != nil {
		return "", err
	}
	switch {
	case reply.Error == shellDisabled:
		return "", ErrShellDisabled
	case reply.Error == openShellUnsupported:
		return "", ErrOpenShellUnsupported
	case reply.Error != "":
		return "", &TargetError{Reason: reply.Error}
	case reply.ID == "":
		return "", ErrOpenShellUnsupported
	}
	return reply.ID, nil
}

// sessionsRequest 向节点发 sessions@webssh 请求。
func (d *Dialer) sessionsRequest(ctx context.Context, nodeID, typ string, q sessionsQuery) (sessionsReply, error) {
	var reply sessionsReply
	err := d.request(ctx, nodeID, 6, ErrSessionsUnsupported, typ, func(int) ([]byte, error) { return ssh.Marshal(&q), nil }, nil, &reply)
	if err != nil {
		return reply, err
	}
	return reply, sessionsError(reply.Error)
}

// sessionsError 把会话请求应答里的错误码变成错误。
func sessionsError(code string) error {
	switch code {
	case "":
		return nil
	case sessionsDisabled:
		return ErrSessionsDisabled
	case sessionGone:
		return ErrSessionGone
	}
	return fmt.Errorf("tunnel: 对端拒绝了请求（%s）", code)
}

// request 向节点发一个要应答的全局请求，应答（JSON）解到 out 里。隧道协商下来的版本低于
// minProto、对端不认识这个请求或应答看不懂时返回 unsupported。payload 按协商的版本给出内容。
// 只为这一问而建的隧道，问完就关掉。late 不为 nil 时，本机因为 ctx 结束不再等之后对端才到的
// 肯定应答交给它处理（在另一个 goroutine 里）。
func (d *Dialer) request(ctx context.Context, nodeID string, minProto int, unsupported error, typ string, payload func(proto int) ([]byte, error), late func(payload []byte), out any) error {
	d.mu.Lock()
	existed := d.tunnels[nodeID] != nil
	d.mu.Unlock()
	t, err := d.tunnel(ctx, nodeID)
	if err != nil {
		return err
	}
	d.mu.Lock()
	if !existed {
		t.probe = true
	}
	d.mu.Unlock()
	defer func() {
		d.release(t)
		d.mu.Lock()
		idleProbe := t.probe && t.open <= 0
		d.mu.Unlock()
		if idleProbe {
			d.drop(nodeID, t)
		}
	}()
	if t.proto < minProto {
		return unsupported
	}
	body, err := payload(t.proto)
	if err != nil {
		return err
	}
	type result struct {
		ok      bool
		payload []byte
		err     error
	}
	done := make(chan result, 1)
	go func() {
		ok, payload, err := t.client.SendRequest(typ, true, body)
		done <- result{ok, payload, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return r.err
		}
		if !r.ok || json.Unmarshal(r.payload, out) != nil {
			return unsupported
		}
	case <-ctx.Done():
		if late != nil {
			go func() {
				if r := <-done; r.err == nil && r.ok {
					late(r.payload)
				}
			}()
		}
		return ctx.Err()
	}
	return nil
}

func (d *Dialer) sshUser() string {
	if d.User != "" {
		return d.User
	}
	return "webssh"
}

// ErrRequestUnsupported 表示对端不认识这个请求，或者它的应答不是 JSON。
var ErrRequestUnsupported = errors.New("tunnel: 对端不支持这个请求，请先更新它")

// Request 向节点发一个要应答的全局请求（例如客户端向 Gate 发 config@webssh），返回应答的内容，
// 它必须是 JSON。对端不认识这个请求时返回 ErrRequestUnsupported。
func (d *Dialer) Request(ctx context.Context, nodeID, typ string, payload []byte) ([]byte, error) {
	var out json.RawMessage
	err := d.request(ctx, nodeID, MinProto, ErrRequestUnsupported, typ, func(int) ([]byte, error) { return payload, nil }, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Caps 问指定的节点现在允许哪些可选功能。旧版本的节点什么都不允许。
// 只为了问这一句而建的隧道，问完就关掉。
func (d *Dialer) Caps(ctx context.Context, nodeID string) (Caps, error) {
	d.mu.Lock()
	existed := d.tunnels[nodeID] != nil
	d.mu.Unlock()
	t, err := d.tunnel(ctx, nodeID)
	if err != nil {
		return Caps{}, err
	}
	d.mu.Lock()
	if !existed {
		t.probe = true
	}
	d.mu.Unlock()
	defer func() {
		d.release(t)
		d.mu.Lock()
		idleProbe := t.probe && t.open <= 0
		d.mu.Unlock()
		if idleProbe {
			d.drop(nodeID, t)
		}
	}()
	var caps Caps
	if t.proto < 3 {
		return caps, nil
	}
	type result struct {
		payload []byte
		err     error
	}
	done := make(chan result, 1)
	go func() {
		_, payload, err := t.client.SendRequest(capsRequest, true, nil)
		done <- result{payload, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return caps, r.err
		}
		json.Unmarshal(r.payload, &caps)
		return caps, nil
	case <-ctx.Done():
		return caps, ctx.Err()
	}
}

// PingResult 是经隧道探测一个节点的结果。
type PingResult struct {
	// RTT 是隧道里一次保活请求的往返时间：本机到出口节点，含途经的 Relay 或 Tailscale。
	RTT time.Duration
	// Reused 表示用的是已有的隧道；否则是为这次探测新建的，Setup 是建立它用的时间。
	Reused bool
	Setup  time.Duration
}

// Ping 经隧道向指定的节点发一次保活请求，量往返时间。只为探测而建的隧道，探测完就关掉。
func (d *Dialer) Ping(ctx context.Context, nodeID string) (PingResult, error) {
	d.mu.Lock()
	existed := d.tunnels[nodeID] != nil
	d.mu.Unlock()
	res := PingResult{Reused: existed}
	started := time.Now()
	t, err := d.tunnel(ctx, nodeID)
	if err != nil {
		return res, err
	}
	if !existed {
		res.Setup = time.Since(started)
	}
	d.mu.Lock()
	if !existed {
		t.probe = true
	}
	d.mu.Unlock()
	defer func() {
		d.release(t)
		d.mu.Lock()
		idleProbe := t.probe && t.open <= 0
		d.mu.Unlock()
		if idleProbe {
			d.drop(nodeID, t)
		}
	}()
	done := make(chan error, 1)
	sent := time.Now()
	go func() {
		_, _, err := t.client.SendRequest("keepalive@webssh", true, nil)
		done <- err
	}()
	select {
	case err := <-done:
		res.RTT = time.Since(sent)
		if err == nil {
			t.rtt.Store(int64(res.RTT))
		}
		return res, err
	case <-ctx.Done():
		return res, ctx.Err()
	}
}

// Retire 通知一个出口节点它已被移除，让它停止充当出口。节点不在线、是旧版本或没有
// 应答时返回错误，调用方当作没通知到：那个节点要等自己下次解锁才知道。
func (d *Dialer) Retire(ctx context.Context, nodeID string) error {
	t, err := d.tunnel(ctx, nodeID)
	if err != nil {
		return err
	}
	defer d.drop(nodeID, t)
	done := make(chan error, 1)
	go func() {
		ok, _, err := t.client.SendRequest(retireRequest, true, nil)
		if err == nil && !ok {
			err = errors.New("出口节点的版本不支持这个通知")
		}
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Resume 重新取一条到出口端某条连接的载体。id 是续传协议握手时对方给出的名字。
// 出口端已经没有这条连接时返回 ErrResumeGone。
func (d *Dialer) Resume(ctx context.Context, nodeID, id string) (net.Conn, error) {
	// 续传没有地址：是哪个会话的载体，要调用的人经 WithLabel 说明。
	conn, _, err := d.open(ctx, nodeID, Label{Kind: "tcp"}, func(t *clientTunnel) (net.Conn, bool, error) {
		if t.proto < 2 {
			return nil, false, ErrResumeGone
		}
		conn, err := openProxy(ctx, t.client, proxyOpen{Resume: id})
		return conn, true, err
	})
	var te *TargetError
	if errors.As(err, &te) && te.Reason == resumeGone {
		return nil, ErrResumeGone
	}
	return conn, err
}

func openProxy(ctx context.Context, client *ssh.Client, req proxyOpen) (net.Conn, error) {
	return openChannel(ctx, client, proxyChannel, ssh.Marshal(&req))
}

func openChannel(ctx context.Context, client *ssh.Client, typ string, payload []byte) (net.Conn, error) {
	type result struct {
		ch  ssh.Channel
		err error
	}
	done := make(chan result, 1)
	go func() {
		ch, reqs, err := client.OpenChannel(typ, payload)
		if err == nil {
			go ssh.DiscardRequests(reqs)
		}
		done <- result{ch, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return nil, r.err
		}
		return chanConn{r.ch}, nil
	case <-ctx.Done():
		go func() {
			if r := <-done; r.err == nil {
				r.ch.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

// open 在到某个节点的隧道里开一条连接。隧道本身断了就重建一次再试。
// def 是这条通道默认的种类和目标，调用的人经 WithLabel 给的优先。
func (d *Dialer) open(ctx context.Context, nodeID string, def Label, dial func(*clientTunnel) (net.Conn, bool, error)) (net.Conn, bool, error) {
	for attempt := 0; ; attempt++ {
		t, err := d.tunnel(ctx, nodeID)
		if err != nil {
			return nil, false, err
		}
		d.mu.Lock()
		t.probe = false
		d.mu.Unlock()
		conn, flag, err := dial(t)
		if err == nil {
			tc := &trackedConn{Conn: conn}
			t.chans.add(labelFrom(ctx, def), func(id uint32) interface{ Close() error } {
				tc.release = func() { t.chans.remove(id); d.release(t) }
				return tc
			})
			return tc, flag, nil
		}
		d.release(t)
		var oce *ssh.OpenChannelError
		if errors.As(err, &oce) {
			return nil, false, &TargetError{Reason: oce.Message}
		}
		if errors.Is(err, ErrResumeGone) || errors.Is(err, ErrShellUnsupported) || errors.Is(err, ErrFilesUnsupported) || errors.Is(err, ErrUDPUnsupported) || errors.Is(err, ErrSessionsUnsupported) || ctx.Err() != nil {
			return nil, false, err
		}
		// 隧道本身断了（Relay 重启、网络切换等）：丢掉重建一次。
		d.nodeLog(nodeID).Warn("隧道在使用中断开", "err", err, "retry", attempt == 0)
		d.drop(nodeID, t)
		if attempt > 0 || ctx.Err() != nil {
			return nil, false, ErrTunnelLost
		}
	}
}

// tunnel 返回到某个节点的隧道，没有就建立。返回前已把使用计数加一。
func (d *Dialer) tunnel(ctx context.Context, nodeID string) (*clientTunnel, error) {
	// 每次都核对节点还在名单里：被移除的节点，已有的隧道也不再使用。
	hostKey, ok := d.NodeKey(nodeID)
	d.mu.Lock()
	if t := d.tunnels[nodeID]; t != nil {
		if !ok && d.Locked != nil && d.Locked() {
			t.open++
			t.lastUsed = time.Now()
			d.mu.Unlock()
			return t, nil
		}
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
	fellBack := false
	if err != nil && d.Fallback != nil {
		nc, err = d.Fallback(ctx, nodeID, err)
		fellBack = true
	}
	if err != nil {
		d.nodeLog(nodeID).Warn("连不到出口节点", "err", err, "took", time.Since(started))
		return nil, err
	}
	transportTook := time.Since(started)
	want := hostKey.Marshal()
	keyOK := true
	hsTimeout := d.HandshakeTimeout
	if hsTimeout <= 0 {
		hsTimeout = 20 * time.Second
	}
	handshake := func(nc net.Conn) (ssh.Conn, <-chan ssh.NewChannel, <-chan *ssh.Request, error) {
		keyOK = true
		cfg := &ssh.ClientConfig{
			User:          d.sshUser(),
			Auth:          []ssh.AuthMethod{ssh.PublicKeys(signer)},
			ClientVersion: ClientVersionString(),
			// 只要节点登记时的那一种公钥，并严格比对。
			HostKeyAlgorithms: []string{hostKey.Type()},
			HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
				if !bytes.Equal(key.Marshal(), want) {
					keyOK = false
					return errors.New("节点公钥与保险库里登记的不一致")
				}
				return nil
			},
			Timeout: hsTimeout,
		}
		// 请求在握手期间被取消时，关掉连接让握手立即返回。
		stopHandshake := context.AfterFunc(ctx, func() { _ = nc.Close() })
		_ = nc.SetDeadline(time.Now().Add(hsTimeout))
		conn, chans, reqs, err := ssh.NewClientConn(nc, nodeID, cfg)
		stopHandshake()
		return conn, chans, reqs, err
	}
	conn, chans, reqs, err := handshake(nc)
	if err != nil && keyOK && !fellBack && d.Fallback != nil && ctx.Err() == nil && !strings.Contains(err.Error(), "unable to authenticate") {
		// 握手没完成（对端不说 SSH、卡住、连接被掐断）：换备用路径再试一次。
		// 公钥不符和认证被拒不换路径。
		_ = nc.Close()
		d.nodeLog(nodeID).Warn("隧道握手失败，改用备用路径", "err", err)
		var ferr error
		if nc, ferr = d.Fallback(ctx, nodeID, err); ferr != nil {
			return nil, ferr
		}
		conn, chans, reqs, err = handshake(nc)
	}
	if err != nil {
		nc.Close()
		d.nodeLog(nodeID).Warn("隧道握手失败", "err", err, "nodeKeyMatched", keyOK)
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
	// 出口节点回的是双方都支持的最高版本；落在本机支持的范围里就能用。
	proto, ok := peerProto(conn.ServerVersion())
	if !ok || proto < MinProto || proto > ProtoVersion {
		conn.Close()
		who := "出口节点"
		if ok && proto > ProtoVersion {
			who = "本机"
		}
		return nil, fmt.Errorf("%w: 请先更新%s的 Agent", ErrProtoMismatch, who)
	}
	t := &clientTunnel{client: ssh.NewClient(conn, chans, reqs), proto: proto, stop: make(chan struct{}), open: 1, lastUsed: time.Now(),
		chans: newChannels()}
	var replyTimeout time.Duration
	if proto >= 2 {
		replyTimeout = keepaliveReply
	}
	// 发起端的保活比单纯探活要密：它量到的往返时间是界面上"本机到出口节点"的延迟。
	go keepalive(conn, t.stop, replyTimeout, clientKeepalive, func(d time.Duration) { t.rtt.Store(int64(d)) })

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
	// 经 Relay 的隧道：向它上报这条隧道里的通道，并听它的断开请求。
	if tc, ok := nc.(textConn); ok {
		t.chans.text = tc
		tc.OnText(t.chans.onText)
		go t.chans.reportLoop(t.stop)
		go d.closeLoop(nodeID, t.chans, t.stop)
	}
	d.mu.Unlock()
	d.nodeLog(nodeID).Info("到出口节点的隧道已建立", "proto", proto, "transport", transportTook, "total", time.Since(started))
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
			d.nodeLog(nodeID).Info("到出口节点的隧道已断开")
			d.drop(nodeID, t)
			return
		case <-tick.C:
			d.mu.Lock()
			idle := t.open <= 0 && time.Since(t.lastUsed) > tunnelIdle
			d.mu.Unlock()
			if idle {
				d.nodeLog(nodeID).Info("到出口节点的隧道空闲，已关闭")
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

// CloseWrite 只关写方向，底下的连接不支持时返回错误。
func (c *trackedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.New("tunnel: 这条连接不支持只关写方向")
}

func (c *trackedConn) Close() error {
	c.once.Do(c.release)
	return c.Conn.Close()
}
