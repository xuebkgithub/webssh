// Package tsnode 把一个 Tailscale 节点嵌进 Agent：入网、登出、在 tailnet 上监听和
// 拨号、查询到对端的路径。其余代码不直接引用 tailscale.com。
// 约定见 docs/Tailscale接入方案.md 第 4 节。
package tsnode

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/envknob"
	"tailscale.com/ipn"
	"tailscale.com/tsnet"
)

const (
	// Port 是出口节点在 tailnet 上监听的 TCP 端口。它只存在于 tailnet 内，不占本机端口。
	Port = 8723
	// Tag 是入网时申请的标签。带标签的设备密钥不过期。
	Tag = "tag:webssh"
)

var (
	// ErrNotJoined 表示本机还没有加入 Tailscale 网络，或还没完成登录。
	ErrNotJoined = errors.New("tsnode: 本机还没有加入 Tailscale 网络")
	// ErrUnreachable 表示在 tailnet 上连不到对端。
	ErrUnreachable = errors.New("tsnode: 在 Tailscale 网络里连不到对端")
)

// State 是内嵌节点的状态。
type State string

const (
	StateOff        State = "off"        // 用户没有加入过，不向 Tailscale 发任何请求
	StateStarting   State = "starting"   // 正在启动或正在连接控制面
	StateNeedsLogin State = "needsLogin" // 等用户在浏览器里登录，LoginURL 有值
	StateRunning    State = "running"    // 已入网
)

// Status 是内嵌节点的对外状态。
type Status struct {
	State    State  `json:"state"`
	LoginURL string `json:"loginUrl,omitempty"`
	Name     string `json:"name,omitempty"` // 在 tailnet 里的名字
	Addr     string `json:"addr,omitempty"` // 在 tailnet 里的 IPv4 地址
	Error    string `json:"error,omitempty"`
}

// Peer 是 tailnet 里的另一台设备。
type Peer struct {
	Online bool
	// Path 是当前到它的路径："p2p"、"derp:<区域>"、"peer-relay"，没有流量时可能为空。
	Path string
}

// Node 是内嵌的 Tailscale 节点。零值不可用，用 Open 创建。
type Node struct {
	dir string
	log *slog.Logger

	mu     sync.Mutex
	srv    *tsnet.Server
	lc     *local.Client
	stop   context.CancelFunc
	err    string // 启动失败或登录被拒的原因
	closed bool
}

// Open 返回使用 dir 保存状态的节点。它不启动任何东西。
func Open(dir string, log *slog.Logger) *Node {
	return &Node{dir: dir, log: log}
}

// Joined 报告用户是否加入过（状态目录存在）。登录没有完成时也算。
func (n *Node) Joined() bool {
	fi, err := os.Stat(n.dir)
	return err == nil && fi.IsDir()
}

// Start 在用户加入过的前提下启动节点；没加入过时什么也不做。
func (n *Node) Start() error {
	if !n.Joined() {
		return nil
	}
	return n.start()
}

// Join 创建状态目录并启动节点。之后 Status 会给出登录链接。
func (n *Node) Join() error {
	if err := os.MkdirAll(n.dir, 0o700); err != nil {
		return err
	}
	return n.start()
}

func (n *Node) start() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return errors.New("tsnode: 已关闭")
	}
	if n.srv != nil {
		return nil
	}
	// Agent 进程里有保险库密钥，不向 Tailscale 上传诊断日志。
	envknob.SetNoLogsNoSupport()
	// Tailscale 的一些包直接写标准库的全局日志，其中会带上代理地址里的用户名和密码。
	// 本项目自己不用全局日志，这里把它接到调试级别并抹掉凭据。
	log.SetFlags(0)
	log.SetOutput(stdLog{n.log})
	srv := &tsnet.Server{
		Dir:           n.dir,
		Hostname:      hostname(),
		AdvertiseTags: []string{Tag},
		UserLogf:      func(format string, a ...any) { n.log.Debug("tailscale: " + redact(fmt.Sprintf(format, a...))) },
	}
	if err := srv.Start(); err != nil {
		srv.Close()
		n.err = "Tailscale 节点启动失败：" + err.Error()
		return errors.New(n.err)
	}
	lc, err := srv.LocalClient()
	if err != nil {
		srv.Close()
		n.err = "Tailscale 节点启动失败：" + err.Error()
		return errors.New(n.err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	n.srv, n.lc, n.stop, n.err = srv, lc, cancel, ""
	go n.watch(ctx, lc)
	n.log.Info("内嵌的 Tailscale 节点已启动", "dir", n.dir)
	return nil
}

// watch 记下控制面报告的错误（例如策略不允许申请的标签），供 Status 显示。
func (n *Node) watch(ctx context.Context, lc *local.Client) {
	for ctx.Err() == nil {
		w, err := lc.WatchIPNBus(ctx, ipn.NotifyInitialState)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		for {
			nt, err := w.Next()
			if err != nil {
				break
			}
			n.mu.Lock()
			if nt.ErrMessage != nil {
				n.err = explain(*nt.ErrMessage)
				n.log.Warn("Tailscale 报告错误", "err", *nt.ErrMessage)
			} else if nt.State != nil && *nt.State == ipn.Running {
				n.err = ""
			}
			n.mu.Unlock()
		}
		w.Close()
	}
}

// explain 给常见的控制面错误加上处理办法。
func explain(msg string) string {
	if strings.Contains(msg, "tag") {
		return msg + "（请先在 Tailscale 后台的访问策略里声明 " + Tag + "，并确认登录的账号是它的所有者）"
	}
	return msg
}

func (n *Node) client() *local.Client {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.lc
}

// Status 返回当前状态。
func (n *Node) Status(ctx context.Context) Status {
	n.mu.Lock()
	lc, errMsg := n.lc, n.err
	n.mu.Unlock()
	if lc == nil {
		return Status{State: StateOff, Error: errMsg}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil {
		return Status{State: StateStarting, Error: errMsg}
	}
	out := Status{State: StateStarting, Error: errMsg}
	switch st.BackendState {
	case ipn.Running.String():
		if len(st.TailscaleIPs) == 0 {
			break
		}
		out.State, out.Error = StateRunning, ""
		out.Addr = firstV4(st.TailscaleIPs).String()
		if st.Self != nil {
			out.Name, _, _ = strings.Cut(st.Self.DNSName, ".")
			if out.Name == "" {
				out.Name = st.Self.HostName
			}
		}
	case ipn.NeedsLogin.String(), ipn.NeedsMachineAuth.String():
		out.State, out.LoginURL = StateNeedsLogin, st.AuthURL
		if st.BackendState == ipn.NeedsMachineAuth.String() && out.Error == "" {
			out.Error = "这台设备在等待 Tailscale 管理员批准"
		}
	}
	return out
}

// Addr 返回本机在 tailnet 里的地址；没入网时返回 ErrNotJoined。
func (n *Node) Addr(ctx context.Context) (string, error) {
	if st := n.Status(ctx); st.State == StateRunning {
		return st.Addr, nil
	}
	return "", ErrNotJoined
}

// Leave 登出、停止节点并删除本机状态。之后 Tailscale 后台里的设备可以删掉。
func (n *Node) Leave(ctx context.Context) error {
	n.mu.Lock()
	srv, lc, stop := n.srv, n.lc, n.stop
	n.srv, n.lc, n.stop, n.err = nil, nil, nil, ""
	n.mu.Unlock()
	if lc != nil {
		lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if err := lc.Logout(lctx); err != nil {
			n.log.Warn("向 Tailscale 登出失败，仍会删除本机状态", "err", err)
		}
		cancel()
	}
	if stop != nil {
		stop()
	}
	if srv != nil {
		srv.Close()
	}
	return os.RemoveAll(n.dir)
}

// Close 停止节点，保留本机状态（程序退出时）。
func (n *Node) Close() {
	n.mu.Lock()
	srv, stop := n.srv, n.stop
	n.srv, n.lc, n.stop, n.closed = nil, nil, nil, true
	n.mu.Unlock()
	if stop != nil {
		stop()
	}
	if srv != nil {
		srv.Close()
	}
}

// Listen 在 tailnet 上监听隧道端口。没入网时返回 ErrNotJoined。
func (n *Node) Listen(ctx context.Context) (net.Listener, error) {
	if st := n.Status(ctx); st.State != StateRunning {
		return nil, ErrNotJoined
	}
	n.mu.Lock()
	srv := n.srv
	n.mu.Unlock()
	if srv == nil {
		return nil, ErrNotJoined
	}
	return srv.Listen("tcp", ":"+strconv.Itoa(Port))
}

// Dial 连到 tailnet 里 addr 这台设备的隧道端口。
func (n *Node) Dial(ctx context.Context, addr string) (net.Conn, error) {
	ip, err := netip.ParseAddr(strings.TrimSpace(addr))
	if err != nil {
		return nil, fmt.Errorf("%w: 登记的地址 %q 无效", ErrUnreachable, addr)
	}
	if st := n.Status(ctx); st.State != StateRunning {
		return nil, ErrNotJoined
	}
	n.mu.Lock()
	srv := n.srv
	n.mu.Unlock()
	if srv == nil {
		return nil, ErrNotJoined
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := srv.Dial(ctx, "tcp", netip.AddrPortFrom(ip, Port).String())
	if err != nil {
		return nil, fmt.Errorf("%w（%v）", ErrUnreachable, err)
	}
	return conn, nil
}

// Peers 返回 tailnet 里的其他设备，按 tailnet 地址索引。没入网时返回 ErrNotJoined。
func (n *Node) Peers(ctx context.Context) (map[string]Peer, error) {
	lc := n.client()
	if lc == nil {
		return nil, ErrNotJoined
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st, err := lc.Status(ctx)
	if err != nil || st.BackendState != ipn.Running.String() {
		return nil, ErrNotJoined
	}
	out := make(map[string]Peer, len(st.Peer))
	for _, p := range st.Peer {
		peer := Peer{Online: p.Online}
		switch {
		case p.CurAddr != "":
			peer.Path = "p2p"
		case p.PeerRelay != "":
			peer.Path = "peer-relay"
		case p.Relay != "":
			peer.Path = "derp:" + p.Relay
		}
		for _, ip := range p.TailscaleIPs {
			out[ip.String()] = peer
		}
	}
	return out, nil
}

var (
	urlUserinfo = regexp.MustCompile(`://[^/@\s"]+@`)
	basicAuth   = regexp.MustCompile(`Basic [A-Za-z0-9+/=.]+`)
)

// redact 抹掉日志里的代理凭据。
func redact(s string) string {
	return basicAuth.ReplaceAllString(urlUserinfo.ReplaceAllString(s, "://***@"), "Basic ***")
}

// stdLog 接收标准库全局日志的输出。
type stdLog struct{ log *slog.Logger }

func (w stdLog) Write(p []byte) (int, error) {
	w.log.Debug("tailscale: " + redact(strings.TrimSpace(string(p))))
	return len(p), nil
}

func firstV4(ips []netip.Addr) netip.Addr {
	for _, ip := range ips {
		if ip.Is4() {
			return ip
		}
	}
	return ips[0]
}

// hostname 生成本机在 tailnet 里的名字：webssh-<本机名>，只留字母、数字和连字符。
func hostname() string {
	h, _ := os.Hostname()
	h, _, _ = strings.Cut(h, ".")
	var b strings.Builder
	for _, r := range strings.ToLower(h) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		return "webssh"
	}
	if len(name) > 40 {
		name = strings.Trim(name[:40], "-")
	}
	return "webssh-" + name
}
