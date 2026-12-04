package webapi

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/sshx/sshtest"
	"github.com/xuebkgithub/webssh/internal/tsnode"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// fakeNet 是一个假的 tailnet：成员之间用本机回环上的 TCP 互连。
type fakeNet struct {
	mu      sync.Mutex
	joined  map[string]bool
	listens map[string]*trackingListener
}

func newFakeNet() *fakeNet {
	return &fakeNet{joined: map[string]bool{}, listens: map[string]*trackingListener{}}
}

// fakeTailnet 是 fakeNet 里的一个成员，实现接口层用到的 tailnet。
type fakeTailnet struct {
	net   *fakeNet
	addr  string
	dials int
}

// self 返回本成员的地址和是否已加入。
func (f *fakeTailnet) self() (addr string, joined bool) {
	f.net.mu.Lock()
	defer f.net.mu.Unlock()
	return f.addr, f.net.joined[f.addr]
}

func (f *fakeTailnet) isJoined() bool {
	_, ok := f.self()
	return ok
}

// move 模拟重新入网后拿到新地址。调用前应已 Leave。
func (f *fakeTailnet) move(addr string) {
	f.net.mu.Lock()
	defer f.net.mu.Unlock()
	f.addr = addr
}

func (f *fakeTailnet) dialCount() int {
	f.net.mu.Lock()
	defer f.net.mu.Unlock()
	return f.dials
}

func (f *fakeTailnet) Start() error { return nil }

func (f *fakeTailnet) Diag(context.Context) (*tsnode.Diag, error) {
	if !f.isJoined() {
		return nil, tsnode.ErrNotJoined
	}
	return &tsnode.Diag{Checked: time.Now(), UDP: true, IPv4: true, NAT: "hard", PortMap: []string{}, DERP: "tok",
		Regions: []tsnode.Region{{Code: "tok", Name: "Tokyo", LatencyMs: 80}}}, nil
}

func (f *fakeTailnet) Ping(_ context.Context, addr string) (*tsnode.PingResult, error) {
	peers, err := f.Peers(context.Background())
	if err != nil {
		return nil, err
	}
	if !peers[addr].Online {
		return nil, tsnode.ErrUnreachable
	}
	return &tsnode.PingResult{Path: "derp:tok", LatencyMs: 80}, nil
}
func (f *fakeTailnet) Close() { f.Leave(context.Background()) }

func (f *fakeTailnet) Join() error {
	f.net.mu.Lock()
	defer f.net.mu.Unlock()
	f.net.joined[f.addr] = true
	return nil
}

func (f *fakeTailnet) Leave(context.Context) error {
	f.net.mu.Lock()
	defer f.net.mu.Unlock()
	delete(f.net.joined, f.addr)
	if ln := f.net.listens[f.addr]; ln != nil {
		// 真实节点停止后，它上面的连接全部中断。
		ln.Close()
		ln.killAll()
		delete(f.net.listens, f.addr)
	}
	return nil
}

func (f *fakeTailnet) Status(context.Context) tsnode.Status {
	addr, ok := f.self()
	if !ok {
		return tsnode.Status{State: tsnode.StateOff}
	}
	return tsnode.Status{State: tsnode.StateRunning, Name: "fake", Addr: addr}
}

func (f *fakeTailnet) Addr(context.Context) (string, error) {
	addr, ok := f.self()
	if !ok {
		return "", tsnode.ErrNotJoined
	}
	return addr, nil
}

func (f *fakeTailnet) Listen(context.Context) (net.Listener, error) {
	if !f.isJoined() {
		return nil, tsnode.ErrNotJoined
	}
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ln := &trackingListener{Listener: inner}
	f.net.mu.Lock()
	defer f.net.mu.Unlock()
	if !f.net.joined[f.addr] {
		ln.Close()
		return nil, tsnode.ErrNotJoined
	}
	f.net.listens[f.addr] = ln
	return ln, nil
}

func (f *fakeTailnet) Dial(ctx context.Context, addr string) (net.Conn, error) {
	if !f.isJoined() {
		return nil, tsnode.ErrNotJoined
	}
	f.net.mu.Lock()
	ln := f.net.listens[addr]
	f.dials++
	f.net.mu.Unlock()
	if ln == nil {
		return nil, fmt.Errorf("%w（没有应答）", tsnode.ErrUnreachable)
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", ln.Addr().String())
}

func (f *fakeTailnet) Peers(context.Context) (map[string]tsnode.Peer, error) {
	if !f.isJoined() {
		return nil, tsnode.ErrNotJoined
	}
	f.net.mu.Lock()
	defer f.net.mu.Unlock()
	out := map[string]tsnode.Peer{}
	for addr := range f.net.joined {
		if addr != f.addr {
			out[addr] = tsnode.Peer{Online: true, Path: "derp:tok"}
		}
	}
	return out, nil
}

func tailnetHarness(t *testing.T, dir string, f *fakeTailnet) *harness {
	t.Helper()
	h := harnessBuild(t, dir, func(s *Server) { s.setTailnet(f) })
	return h
}

// 两台 Agent 用同一个账号，都加入了 tailnet：home 登记为出口节点，away 经它连到只有
// home 能到的主机。全程没有配置 Relay。
func TestTailnetEndToEnd(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 尾网"
	email := vaulttest.Register(t, base, password)
	sshd := sshtest.Start(t, "host-pw", nil)
	host, portStr, _ := strings.Cut(sshd.Addr, ":")
	var port int
	fmt.Sscan(portStr, &port)
	fp := ssh.FingerprintSHA256(sshd.HostKey.PublicKey())

	fnet := newFakeNet()
	homeNet, awayNet := &fakeTailnet{net: fnet, addr: "100.64.0.1"}, &fakeTailnet{net: fnet, addr: "100.64.0.2"}
	homeDir := t.TempDir()
	home, away := tailnetHarness(t, homeDir, homeNet), tailnetHarness(t, t.TempDir(), awayNet)
	for _, h := range []*harness{home, away} {
		h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
		h.must("POST", "/login", map[string]any{"password": password})
	}

	// T08：没点过"加入"时状态是 off；此时不能登记出口节点。
	if st := home.must("GET", "/tailnet", nil); st["state"] != "off" {
		t.Fatalf("未加入时的状态: %v", st)
	}
	home.expect("POST", "/nodes/enroll", map[string]any{"name": "家里"}, 409, "TAILNET_NOT_JOINED")

	// 加入后登记：tailnet 地址写进保险库的节点条目，出口开始监听。
	if st := home.must("POST", "/tailnet/join", nil); st["state"] != "running" || st["addr"] != "100.64.0.1" {
		t.Fatalf("加入后的状态: %v", st)
	}
	nodeID := home.must("POST", "/nodes/enroll", map[string]any{"name": "家里"})["node"].(map[string]any)["id"].(string)
	eventually(t, "出口节点开始监听", func() bool {
		n := home.must("GET", "/nodes", nil)["nodes"].([]any)[0].(map[string]any)
		return n["self"] == true && n["online"] == true && n["tailnetAddr"] == "100.64.0.1"
	})
	if st := home.must("GET", "/status", nil)["relay"].(map[string]any); st["transport"] != "tailscale" || st["configured"] != false {
		t.Fatalf("状态: %v", st)
	}

	away.must("POST", "/sync", nil)
	away.api.dialDirect = unreachable
	mk := func(name, route string) string {
		return away.must("POST", "/assets", map[string]any{"name": name, "host": host, "port": port,
			"username": "u", "password": "host-pw", "route": route})["id"].(string)
	}
	only := mk("只走出口", "relay")

	// 发起端没入网：明确报错，不去找 Relay。
	away.expect("POST", "/sessions", map[string]any{"assetId": only}, 409, "TAILNET_NOT_JOINED")
	away.must("POST", "/tailnet/join", nil)
	eventually(t, "away 看到节点在线", func() bool {
		n := away.must("GET", "/nodes", nil)["nodes"].([]any)[0].(map[string]any)
		return n["online"] == true && n["self"] == false && n["via"] == "derp:tok"
	})

	// T02：自动路由，直连不通，经出口节点；首次连接确认指纹。
	id := mk("内网主机", "auto")
	unknown := away.expect("POST", "/sessions", map[string]any{"assetId": id}, 409, "HOST_KEY_UNKNOWN")
	if unknown["fingerprint"] != fp || unknown["path"] != nodeID || unknown["pathName"] != "经 家里" {
		t.Fatalf("%v", unknown)
	}
	if choices := fmt.Sprint(unknown["paths"]); !strings.Contains(choices, nodeID) {
		t.Fatalf("可选路径里应有出口节点: %v", choices)
	}
	if sshd.AuthAttempts.Load() != 0 {
		t.Fatal("确认指纹前不应发送凭据")
	}
	res := away.must("POST", "/sessions", map[string]any{"assetId": id, "cols": 80, "rows": 24, "acceptHostKey": fp})
	sess := res["session"].(map[string]any)
	if sess["path"] != nodeID || sess["pathName"] != "家里" || sess["transport"] != "tailscale" {
		t.Fatalf("会话路径: %v", sess)
	}
	ws := away.stream(sess["id"].(string))
	send(t, ws, "via tailnet\n")
	readUntil(t, ws, "echo:via tailnet")
	if away.api.ActiveTunnels() != 1 || home.api.ActiveTunnels() != 1 {
		t.Fatalf("隧道数: away=%d home=%d", away.api.ActiveTunnels(), home.api.ActiveTunnels())
	}
	// 会话列表带上此刻的实际路径。
	listed := away.must("GET", "/sessions", nil)["sessions"].([]any)[0].(map[string]any)
	if listed["via"] != "derp:tok" || listed["id"] != sess["id"] {
		t.Fatalf("会话列表: %v", listed)
	}
	// 自动探测到的节点写回条目；第二条会话复用隧道。
	if a := assetByID(away, id); a["exitNode"] != nodeID {
		t.Fatalf("出口节点应写回条目: %v", a)
	}
	away.must("POST", "/sessions", map[string]any{"assetId": id})
	if n := awayNet.dialCount(); n != 1 {
		t.Fatalf("应复用隧道，实际拨了 %d 次", n)
	}

	// T04：出口节点重启后不输入主密码自动上线。
	home.ts.Close()
	home.api.Close()
	homeNet.Join() // 真实节点的登录状态存在数据目录里，重启后仍然有效
	home2 := tailnetHarness(t, homeDir, homeNet)
	if home2.must("GET", "/status", nil)["unlocked"] != false {
		t.Fatal("重启后的出口节点应处于未解锁状态")
	}
	eventually(t, "出口节点重新监听", func() bool { return home2.api.node.Status().Connected })
	eventually(t, "旧隧道已清理", func() bool { return away.api.ActiveTunnels() == 0 })
	res = away.must("POST", "/sessions", map[string]any{"assetId": only, "acceptHostKey": fp, "path": nodeID})
	ws2 := away.stream(res["session"].(map[string]any)["id"].(string))
	send(t, ws2, "after restart\n")
	readUntil(t, ws2, "echo:after restart")

	// 重新入网后地址变了：解锁（这里是同步）时自动写回保险库，发起端同步后按新地址连。
	home2.must("POST", "/login", map[string]any{"password": password})
	home2.must("POST", "/tailnet/leave", nil)
	homeNet.move("100.64.0.9")
	home2.must("POST", "/tailnet/join", nil)
	home2.must("GET", "/tailnet", nil)
	eventually(t, "新地址写回保险库", func() bool {
		away.must("POST", "/sync", nil)
		n := away.must("GET", "/nodes", nil)["nodes"].([]any)[0].(map[string]any)
		return n["tailnetAddr"] == "100.64.0.9" && n["online"] == true
	})
	eventually(t, "出口节点在新地址上监听", func() bool { return home2.api.node.Status().Connected })
	eventually(t, "旧隧道已清理", func() bool { return away.api.ActiveTunnels() == 0 })
	away.must("POST", "/sessions", map[string]any{"assetId": only})

	// T06：出口节点离线时报错，不退回 Relay。
	home2.must("POST", "/tailnet/leave", nil)
	eventually(t, "旧隧道已清理", func() bool { return away.api.ActiveTunnels() == 0 })
	offline := away.expect("POST", "/sessions", map[string]any{"assetId": only, "path": nodeID}, 502, "NODE_OFFLINE")
	if offline["steps"] == nil {
		t.Fatalf("失败时应带诊断步骤: %v", offline)
	}
}
