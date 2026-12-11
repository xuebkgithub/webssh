package main

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/clientcfg"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

// runRig 是服务进程的测试环境：真 Relay、真 Gate（同步用）、一个 echo 服务，
// 以及用账号隧道密钥充当发起端的 Dialer。
type runRig struct {
	e    *relayEnv
	r    *gateRig
	dir  string
	acct ssh.Signer // 账号隧道密钥
	key  ssh.Signer // 客户端身份密钥（出口节点主机密钥）
	echo string
	sub  tunnel.SubtokenGrant
}

func authLine(k ssh.PublicKey) string { return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))) }

func newRunRig(t *testing.T, ttl time.Duration, enrolled bool) *runRig {
	t.Helper()
	rg := &runRig{e: newRelayEnv(t, false), r: newGateRig(t), dir: t.TempDir(), acct: newSigner(t)}
	rg.r.listen(t)
	rg.r.online(t, rg.e)
	rg.sub = rg.e.subtoken(t, ttl)
	cfg, key := rg.r.joinedClient(t, rg.dir, rg.r.addr, rg.e, &rg.sub)
	rg.key = key
	cfg.Revision = "rev-0"
	cfg.Node.ID, cfg.Node.TunnelPub, cfg.Node.Enrolled = clientNode, authLine(rg.acct.PublicKey()), enrolled
	if err := cfg.Save(rg.dir); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	rg.echo = ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer func() { _ = c.Close() }(); _, _ = io.Copy(c, c) }()
		}
	}()
	return rg
}

func fastSync(t *testing.T, d time.Duration) {
	t.Helper()
	old := syncInterval
	syncInterval = d
	t.Cleanup(func() { syncInterval = old })
}

// start 起服务进程，返回停止函数（等它退出）。
func (rg *runRig) start(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, rg.dir, quietLog) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("serve: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Error("serve 没有退出")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func (rg *runRig) dialer(signer ssh.Signer) *tunnel.Dialer {
	e := rg.e
	d := &tunnel.Dialer{
		Transport: tunnel.RelayTransport(func() tunnel.RelayConfig { return e.acct }),
		TunnelKey: func() (ssh.Signer, error) { return signer, nil },
		NodeKey:   func(string) (ssh.PublicKey, bool) { return rg.key.PublicKey(), true },
	}
	return d
}

// echoVia 经节点拨 echo 服务并来回一次。
func (rg *runRig) echoVia(signer ssh.Signer) error {
	d := rg.dialer(signer)
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := d.Dial(ctx, clientNode, rg.echo)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("ping")); err != nil {
		return err
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil {
		return err
	}
	if string(buf) != "ping" {
		return errors.New("回显不对")
	}
	return nil
}

func (rg *runRig) nodeOnline(t *testing.T) {
	t.Helper()
	waitFor(t, func() bool {
		st, err := tunnel.QueryRelay(context.Background(), rg.e.acct)
		if err != nil {
			return false
		}
		for _, n := range st.Nodes {
			if n.ID == clientNode {
				return true
			}
		}
		return false
	})
}

func (rg *runRig) load(t *testing.T) *clientcfg.Config {
	t.Helper()
	c, err := clientcfg.Load(rg.dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRunServesAsExit(t *testing.T) {
	fastSync(t, time.Hour)
	rg := newRunRig(t, 29*24*time.Hour, true)
	rg.start(t)
	rg.nodeOnline(t)
	if err := rg.echoVia(rg.acct); err != nil {
		t.Fatal(err)
	}
	// 不是账号隧道密钥的发起端认证不过。
	if err := rg.echoVia(newSigner(t)); err == nil {
		t.Fatal("别的密钥不应通过认证")
	}
}

func TestRunRejectsWhenNotEnrolled(t *testing.T) {
	fastSync(t, time.Hour)
	rg := newRunRig(t, 29*24*time.Hour, false)
	rg.r.configFn = func(bool) map[string]any { // 一直没登记
		p := rg.r.reply(false)
		p["node"] = map[string]any{"id": clientNode, "tunnelPub": authLine(rg.acct.PublicKey()), "enrolled": false}
		return p
	}
	rg.start(t)
	rg.nodeOnline(t) // 控制连接在线（令牌轮换靠它），但不接入
	if err := rg.echoVia(rg.acct); err == nil {
		t.Fatal("未登记时不应提供出口服务")
	}
}

// withoutNodeScope 把 rig 改成只有 config 范围的客户端：本地只有加入时的状态，节点编号要靠同步拿到；
// Agent 的应答里 node 只有编号（没有隧道公钥，也没有登记状态）。
func withoutNodeScope(t *testing.T, rg *runRig) {
	t.Helper()
	cfg := rg.load(t)
	cfg.Scopes = []string{"config"}
	cfg.Node.ID, cfg.Node.TunnelPub, cfg.Node.Enrolled = "", "", false
	if err := cfg.Save(rg.dir); err != nil {
		t.Fatal(err)
	}
	rg.r.configFn = func(bool) map[string]any {
		p := rg.r.reply(false)
		p["node"] = map[string]any{"id": clientNode}
		return p
	}
}

func TestRunRejectsWithoutNodeScope(t *testing.T) {
	fastSync(t, time.Hour)
	rg := newRunRig(t, 29*24*time.Hour, true)
	withoutNodeScope(t, rg)
	rg.start(t)
	rg.nodeOnline(t)
	if err := rg.echoVia(rg.acct); err == nil {
		t.Fatal("没有 node 范围时不应提供出口服务")
	}
	if c := rg.load(t); c.Node.ID != clientNode || c.Node.Enrolled || c.Node.TunnelPub != "" {
		t.Fatalf("只应记下节点编号: %+v", c.Node)
	}
}

// 没有 node 范围的客户端也保持控制连接：令牌轮换经它下发，连接进来的请求一律拒绝。
func TestRunWithoutNodeScopeStillRotates(t *testing.T) {
	fastSync(t, time.Hour)
	rg := newRunRig(t, 24*time.Hour, true) // 剩余不足 23 天：连上就会轮换
	withoutNodeScope(t, rg)
	old := rg.sub.Token
	rg.start(t)
	waitFor(t, func() bool {
		c := rg.load(t)
		return c.Relay.Token != "" && c.Relay.Token != old
	})
	rg.nodeOnline(t)
	if err := rg.echoVia(rg.acct); err == nil {
		t.Fatal("没有 node 范围时转发的连接应被拒绝")
	}
}

// 令牌轮换：新令牌先写盘，写盘失败时继续用旧令牌。
func TestRunPersistsTokenBeforeUse(t *testing.T) {
	rg := newRunRig(t, 29*24*time.Hour, true)
	s, err := newServer(rg.dir, quietLog)
	if err != nil {
		t.Fatal(err)
	}
	old := rg.sub.Token
	exp := time.Now().Add(30 * 24 * time.Hour).UTC().Truncate(time.Second)

	oldSave := saveConfig
	t.Cleanup(func() { saveConfig = oldSave })
	var fail atomic.Bool
	fail.Store(true)
	saveConfig = func(c *clientcfg.Config, dir string) error {
		if fail.Load() {
			return errors.New("磁盘已满")
		}
		return oldSave(c, dir)
	}
	s.onToken(rg.sub.ID, "new-token-value", exp)
	if got := s.relay().Token; got != old {
		t.Fatalf("写盘失败后应继续用旧令牌，实际 %q", got)
	}
	if got := rg.load(t).Relay.Token; got != old {
		t.Fatalf("写盘失败不应改文件: %q", got)
	}

	fail.Store(false)
	var seenInSave string
	saveConfig = func(c *clientcfg.Config, dir string) error {
		seenInSave = s.relay().Token // 写盘的那一刻还不能用新令牌
		return oldSave(c, dir)
	}
	s.onToken(rg.sub.ID, "new-token-value", exp)
	if seenInSave != old {
		t.Fatalf("写盘时 RelayFunc 已返回新令牌: %q", seenInSave)
	}
	if got := s.relay().Token; got != "new-token-value" {
		t.Fatalf("写盘成功后应用新令牌: %q", got)
	}
	c := rg.load(t)
	if c.Relay.Token != "new-token-value" || !c.Relay.Expires.Equal(exp) {
		t.Fatalf("client.json 没有新令牌: %+v", c.Relay)
	}
	// 编号对不上的下发被忽略。
	s.onToken("other-id", "evil", exp)
	if s.relay().Token != "new-token-value" {
		t.Fatal("编号不符的令牌不应被采用")
	}
}

// 真 Relay 下发轮换后，client.json 里是新令牌，连接照常可用。
func TestRunRotationPersisted(t *testing.T) {
	fastSync(t, time.Hour)
	rg := newRunRig(t, 24*time.Hour, true) // 剩余不足 23 天：连上就会轮换
	old := rg.sub.Token
	rg.start(t)
	waitFor(t, func() bool {
		c := rg.load(t)
		return c.Relay.Token != "" && c.Relay.Token != old
	})
	rg.nodeOnline(t)
	if err := rg.echoVia(rg.acct); err != nil {
		t.Fatal(err)
	}
}

func TestRunRestartUsesNewToken(t *testing.T) {
	fastSync(t, time.Hour)
	rg := newRunRig(t, 24*time.Hour, true)
	old := rg.sub.Token
	stop := rg.start(t)
	waitFor(t, func() bool { c := rg.load(t); return c.Relay.Token != "" && c.Relay.Token != old })
	newTok := rg.load(t).Relay.Token
	stop()

	rg.start(t)
	rg.nodeOnline(t)
	if err := rg.echoVia(rg.acct); err != nil {
		t.Fatal(err)
	}
	// 用新令牌上线后，旧令牌随即失效（Relay 的重叠期规则）。
	waitFor(t, func() bool {
		rc := rg.e.acct
		rc.Token = old
		_, err := tunnel.QueryRelay(context.Background(), rc)
		return errors.Is(err, tunnel.ErrSubtokenExpired)
	})
	if got := rg.load(t).Relay.Token; got != newTok {
		t.Fatalf("重启后令牌不应变回旧的")
	}
}

func TestRunRetire(t *testing.T) {
	fastSync(t, time.Hour)
	rg := newRunRig(t, 29*24*time.Hour, true)
	rg.start(t)
	rg.nodeOnline(t)
	if err := rg.echoVia(rg.acct); err != nil {
		t.Fatal(err)
	}
	d := rg.dialer(rg.acct)
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.Retire(ctx, clientNode); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return rg.load(t).Node.Retired })
	if err := rg.echoVia(rg.acct); err == nil {
		t.Fatal("被移除后新的转发应被拒绝")
	}
}

func TestRunResyncTunnelPub(t *testing.T) {
	fastSync(t, 150*time.Millisecond)
	rg := newRunRig(t, 29*24*time.Hour, true)
	newAcct := newSigner(t)
	var rotated atomic.Bool
	rg.r.configFn = func(bool) map[string]any {
		p := rg.r.reply(false)
		pub, rev := rg.acct.PublicKey(), "rev-1"
		if rotated.Load() {
			pub, rev = newAcct.PublicKey(), "rev-2"
		}
		p["revision"] = rev
		p["node"] = map[string]any{"id": clientNode, "tunnelPub": authLine(pub), "enrolled": true}
		return p
	}
	rg.start(t)
	waitFor(t, func() bool { return rg.load(t).Revision == "rev-1" })
	rg.nodeOnline(t)
	if err := rg.echoVia(rg.acct); err != nil {
		t.Fatal(err)
	}
	rotated.Store(true)
	waitFor(t, func() bool { return rg.load(t).Revision == "rev-2" })
	waitFor(t, func() bool { return rg.echoVia(newAcct) == nil })
	if err := rg.echoVia(rg.acct); err == nil {
		t.Fatal("隧道公钥换了之后旧密钥应认证失败")
	}
}

// 本地记的 Relay 子令牌已到期：启动时经直连向 Agent 换新令牌，然后上线。
func TestRunRecoversExpiredSubtoken(t *testing.T) {
	fastSync(t, time.Hour)
	rg := newRunRig(t, 29*24*time.Hour, true)
	fresh := rg.e.subtoken(t, 29*24*time.Hour)
	cfg := rg.load(t)
	cfg.Relay.Expires = time.Now().Add(-time.Hour)
	cfg.Relay.Token = "stale-token"
	if err := cfg.Save(rg.dir); err != nil {
		t.Fatal(err)
	}
	rg.r.configFn = func(need bool) map[string]any {
		p := rg.r.reply(false)
		p["revision"] = "rev-1"
		if need {
			p["relay"].(map[string]any)["token"] = fresh.Token
			p["relay"].(map[string]any)["tokenId"] = fresh.ID
			p["relay"].(map[string]any)["expires"] = fresh.Expires.UTC().Format(time.RFC3339)
		}
		return p
	}
	rg.start(t)
	waitFor(t, func() bool { return rg.load(t).Relay.Token == fresh.Token })
	rg.nodeOnline(t)
	if err := rg.echoVia(rg.acct); err != nil {
		t.Fatal(err)
	}
	if rg.r.needTok.Load() == 0 {
		t.Fatal("应请求换新的 Relay 令牌")
	}
}

func TestServeNeedsJoin(t *testing.T) {
	if err := serve(context.Background(), t.TempDir(), quietLog); err == nil {
		t.Fatal("没加入时应报错")
	}
}

// flakyAgent 是一个转发到 target 的 TCP 入口：前 drop 条连接直接断开，之后正常转发。
func flakyAgent(t *testing.T, target string, drop int32) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var n atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if n.Add(1) <= drop {
				_ = c.Close()
				continue
			}
			go func() {
				u, err := net.Dial("tcp", target)
				if err != nil {
					_ = c.Close()
					return
				}
				go func() { _, _ = io.Copy(u, c); _ = u.Close() }()
				_, _ = io.Copy(c, u)
				_ = c.Close()
			}()
		}
	}()
	return ln.Addr().String()
}

// 本地记的到期时间还没到，Relay 却已拒绝存着的子令牌（SUBTOKEN_EXPIRED）：
// 普通同步走到 Relay 被拒后，经直连换新令牌，出口节点立刻用新令牌上线，不等下一轮。
func TestRunRetryOnExpiredAdoptsToken(t *testing.T) {
	rg := newRunRig(t, 29*24*time.Hour, true)
	short := rg.e.subtoken(t, time.Second)
	time.Sleep(1200 * time.Millisecond) // Relay 侧已过期
	fresh := rg.e.subtoken(t, 29*24*time.Hour)

	cfg := rg.load(t)
	cfg.Agent = flakyAgent(t, rg.r.addr, 1) // 第一次直连断开 -> 走 Relay -> SUBTOKEN_EXPIRED；重试直连成功
	cfg.Relay.Token, cfg.Relay.TokenID, cfg.Relay.Expires = short.Token, short.ID, time.Now().Add(time.Hour)
	if err := cfg.Save(rg.dir); err != nil {
		t.Fatal(err)
	}
	rg.r.configFn = func(need bool) map[string]any {
		p := rg.r.reply(false)
		p["revision"] = "rev-1"
		if need {
			rl := p["relay"].(map[string]any)
			rl["token"], rl["tokenId"], rl["expires"] = fresh.Token, fresh.ID, fresh.Expires.UTC().Format(time.RFC3339)
		}
		return p
	}
	oldProbe := probeRelay
	probeRelay = func(context.Context, tunnel.RelayConfig) error { return nil } // 探测不报失效
	t.Cleanup(func() { probeRelay = oldProbe })

	s, err := newServer(rg.dir, quietLog)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	t.Cleanup(func() { cancel(); s.wg.Wait() })
	s.refresh()
	s.maintain(ctx)
	if rg.r.needTok.Load() != 1 {
		t.Fatalf("应有一次 needRelayToken 请求，实际 %d", rg.r.needTok.Load())
	}
	if got := s.relay().Token; got != fresh.Token {
		t.Fatal("出口节点仍在用失效的令牌")
	}
	if rg.load(t).Relay.Token != fresh.Token {
		t.Fatal("新令牌没有写盘")
	}
	rg.nodeOnline(t)
	if err := rg.echoVia(rg.acct); err != nil {
		t.Fatal(err)
	}
}

// 同步里写盘失败：出口节点继续用旧令牌，内存配置也不前进（和磁盘一致）。
func TestRunSyncSaveFailureKeepsOldToken(t *testing.T) {
	rg := newRunRig(t, 29*24*time.Hour, true)
	fresh := rg.e.subtoken(t, 29*24*time.Hour)
	cfg := rg.load(t)
	cfg.Relay.Expires = time.Now().Add(-time.Hour) // 本地已到期 -> 需要换令牌
	if err := cfg.Save(rg.dir); err != nil {
		t.Fatal(err)
	}
	old := cfg.Relay.Token
	rg.r.configFn = func(bool) map[string]any {
		p := rg.r.reply(false)
		p["revision"] = "rev-1"
		rl := p["relay"].(map[string]any)
		rl["token"], rl["tokenId"], rl["expires"] = fresh.Token, fresh.ID, fresh.Expires.UTC().Format(time.RFC3339)
		return p
	}
	oldSave := saveConfig
	t.Cleanup(func() { saveConfig = oldSave })
	var fail atomic.Bool
	fail.Store(true)
	saveConfig = func(c *clientcfg.Config, dir string) error {
		if fail.Load() {
			return errors.New("磁盘已满")
		}
		return oldSave(c, dir)
	}
	s, err := newServer(rg.dir, quietLog)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	t.Cleanup(func() { cancel(); s.wg.Wait() })
	s.maintain(ctx)
	if got := s.relay().Token; got != old {
		t.Fatalf("写盘失败后应继续用旧令牌: %q", got)
	}
	if s.cfg.Relay.Token != old || rg.load(t).Relay.Token != old {
		t.Fatal("写盘失败后内存和磁盘都应保持旧令牌")
	}
	fail.Store(false)
	s.maintain(ctx)
	if s.relay().Token != fresh.Token || rg.load(t).Relay.Token != fresh.Token {
		t.Fatal("写盘恢复后应采用新令牌")
	}
}

// 同步期间 onToken 换来的令牌不会被同步的副本覆盖。
func TestRunCommitKeepsTokenFromOnToken(t *testing.T) {
	rg := newRunRig(t, 29*24*time.Hour, true)
	s, err := newServer(rg.dir, quietLog)
	if err != nil {
		t.Fatal(err)
	}
	base := *s.cfg
	next := base
	next.Revision = "rev-9"
	if err := next.Save(rg.dir); err != nil { // 模拟 doSync 已写盘
		t.Fatal(err)
	}
	s.onToken(rg.sub.ID, "rotated-token", time.Now().Add(24*time.Hour))
	s.commit(base, next)
	if s.relay().Token != "rotated-token" || s.cfg.Relay.Token != "rotated-token" || s.cfg.Revision != "rev-9" {
		t.Fatalf("合并结果不对: %q %q", s.relay().Token, s.cfg.Revision)
	}
	if c := rg.load(t); c.Relay.Token != "rotated-token" || c.Revision != "rev-9" {
		t.Fatalf("磁盘上的合并结果不对: %q %q", c.Relay.Token, c.Revision)
	}
}

// 同步失败期间 onToken 换了令牌、retire 置了标记：失败记录只经持锁的写盘落盘，
// 磁盘上的令牌和 Retired 不被同步用的副本盖掉，且和内存一致。
func TestRunFailedSyncDoesNotClobberDisk(t *testing.T) {
	rg := newRunRig(t, 29*24*time.Hour, true)
	oldProbe := probeRelay
	probeRelay = func(context.Context, tunnel.RelayConfig) error { return nil }
	t.Cleanup(func() { probeRelay = oldProbe })
	s, err := newServer(rg.dir, quietLog)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	t.Cleanup(func() { cancel(); s.wg.Wait() })
	exp := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
	rg.r.configFn = func(bool) map[string]any {
		s.onToken(rg.sub.ID, "rotated-token", exp)
		s.retire()
		return map[string]any{"error": "NOT_FOUND"}
	}
	s.maintain(ctx)
	disk := rg.load(t)
	if disk.Relay.Token != "rotated-token" || !disk.Node.Retired {
		t.Fatalf("磁盘被副本覆盖: token=%q retired=%v", disk.Relay.Token, disk.Node.Retired)
	}
	if disk.LastSyncErr == "" {
		t.Fatal("失败原因应写盘")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.Relay.Token != disk.Relay.Token || s.cfg.Node.Retired != disk.Node.Retired || s.cfg.LastSyncErr != disk.LastSyncErr {
		t.Fatal("内存和磁盘不一致")
	}
	if s.relay().Token != "rotated-token" {
		t.Fatal("出口节点应使用换来的令牌")
	}
}
