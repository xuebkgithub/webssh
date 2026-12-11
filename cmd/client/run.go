package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/clientcfg"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

func init() {
	register("run", command{"运行服务进程（自启服务调用，一般不手动执行）", runService})
}

var (
	// syncInterval 是服务进程定时向 Agent 同步配置的间隔，测试里调短。
	syncInterval = 10 * time.Minute
	// saveConfig 写 client.json，测试里可替换成会失败的版本。
	saveConfig = func(c *clientcfg.Config, dir string) error { return c.Save(dir) }
)

// syncTimeout 是一轮同步（含换新令牌）的总时限。
const syncTimeout = 90 * time.Second

func runService(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	dir, err := resolveDataDir(*dataDir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(stderr, nil))
	if err := serve(ctx, dir, log); err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
	}
	_ = stdout
	return 0
}

// server 是服务进程的状态：配置、当前使用的 Relay 设置和出口节点。
type server struct {
	dir string
	log *slog.Logger
	key ssh.Signer

	mu  sync.Mutex // 保护 cfg；同步和令牌写盘都在持有它时进行，避免互相覆盖
	cfg *clientcfg.Config

	rmu sync.Mutex
	rc  tunnel.RelayConfig // 出口节点实际使用的 Relay 设置，令牌写盘成功后才更新

	ready   atomic.Bool // 已登记、有 node 范围、没被移除
	exitMu  sync.Mutex
	exit    *tunnel.Exit
	stopEx  context.CancelFunc
	exitKey string
	wg      sync.WaitGroup
	ctx     context.Context
}

func newServer(dir string, log *slog.Logger) (*server, error) {
	cfg, err := clientcfg.Load(dir)
	if err != nil {
		return nil, err
	}
	if cfg.ClientID == "" {
		return nil, errors.New("还没有加入 Agent，先执行 webssh-client join <令牌>")
	}
	key, err := clientcfg.LoadIdentity(dir)
	if err != nil {
		return nil, fmt.Errorf("读不到身份密钥，需要重新 join: %w", err)
	}
	s := &server{dir: dir, log: log, key: key, cfg: cfg, ctx: context.Background()}
	s.rc = relayConfig(cfg)
	s.ready.Store(nodeReady(cfg))
	return s, nil
}

// nodeReady 报告本机现在能不能充当出口节点。
func nodeReady(cfg *clientcfg.Config) bool {
	if !cfg.Node.Enrolled || cfg.Node.Retired || cfg.Node.ID == "" || !slices.Contains(cfg.Scopes, "node") {
		return false
	}
	_, ok := parseHostKey(cfg.Node.TunnelPub)
	return ok
}

// relay 是出口节点每次建立连接时读取的 Relay 设置。
func (s *server) relay() tunnel.RelayConfig {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	return s.rc
}

// onToken 处理 Relay 轮换下发的新令牌：先写盘，成功后才让 relay() 返回新令牌。
// 写盘失败时继续用旧令牌（Relay 有 24 小时的重叠期，下次连接会再发）。
func (s *server) onToken(id, token string, expires time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.Relay.TokenID != "" && id != s.cfg.Relay.TokenID {
		s.log.Warn("收到的令牌编号和本机记录的不一致，已忽略")
		return
	}
	next := *s.cfg
	next.Relay.Token, next.Relay.TokenID, next.Relay.Expires = token, id, expires
	if err := saveConfig(&next, s.dir); err != nil {
		s.log.Error("保存新的 Relay 令牌失败，继续使用旧令牌", "err", err)
		return
	}
	*s.cfg = next
	s.rmu.Lock()
	s.rc.Token = token
	s.rmu.Unlock()
	s.log.Info("Relay 令牌已轮换", "expires", expires.Format(time.RFC3339))
}

// retire 在 Agent 通知本机已被移除时调用：记下并存盘，停止出口服务。
func (s *server) retire() {
	s.mu.Lock()
	s.cfg.Node.Retired = true
	if err := saveConfig(s.cfg, s.dir); err != nil {
		s.log.Error("保存“已被移除”的状态失败", "err", err)
	}
	s.ready.Store(false)
	s.mu.Unlock()
	s.log.Warn("本机已被 Agent 从出口节点名单里移除，停止提供出口服务")
	s.refresh()
}

// refresh 按当前配置更新就绪状态，并在 revision、节点或隧道公钥变化时重建出口节点。
func (s *server) refresh() {
	s.mu.Lock()
	cfg := *s.cfg
	s.mu.Unlock()
	s.ready.Store(nodeReady(&cfg))

	want := ""
	if cfg.Node.ID != "" && !cfg.Node.Retired && relayConfig(&cfg).Configured() {
		want = strings.Join([]string{cfg.Revision, cfg.Node.ID, cfg.Node.TunnelPub, cfg.Relay.URL, cfg.Relay.Pin}, "\x00")
	}
	s.exitMu.Lock()
	defer s.exitMu.Unlock()
	if want == s.exitKey && (want == "") == (s.exit == nil) {
		return
	}
	if s.stopEx != nil {
		s.stopEx()
		s.stopEx, s.exit = nil, nil
	}
	s.exitKey = want
	if want == "" || s.ctx.Err() != nil {
		return
	}
	// 登记前的 Exit 也要保持控制连接（令牌轮换靠它）；此时 Busy 恒真，不会有人接入。
	pub, ok := parseHostKey(cfg.Node.TunnelPub)
	if !ok {
		pub = placeholderKey()
	}
	var deny []*net.IPNet
	for _, c := range cfg.Node.Deny {
		if _, n, err := net.ParseCIDR(strings.TrimSpace(c)); err == nil {
			deny = append(deny, n)
		}
	}
	rc := relayConfig(&cfg)
	s.setRelayKeepToken(rc)
	e := &tunnel.Exit{
		NodeID:    cfg.Node.ID,
		RelayFunc: s.relay,
		OnToken:   s.onToken,
		HostKey:   s.key,
		TunnelPub: pub,
		Deny:      deny,
		Version:   version,
		Log:       s.log.With("component", "exit"),
		Busy:      func() bool { return !s.ready.Load() },
		Retire:    s.retire,
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.exit, s.stopEx = e, cancel
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		e.Run(ctx)
	}()
}

// setRelayKeepToken 采用配置里的 Relay 地址等设置，令牌保持内存里正在用的那一枚
// （它可能比配置里新，也可能因写盘失败而比配置里旧）：两者以已写盘的为准，所以只在内存里
// 的令牌为空时才取配置里的。
func (s *server) setRelayKeepToken(rc tunnel.RelayConfig) {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	if s.rc.Token != "" {
		rc.Token = s.rc.Token
	}
	s.rc = rc
}

// placeholderKey 是登记前占位的公钥：谁都不持有对应私钥，没人能通过认证。
func placeholderKey() ssh.PublicKey {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	k, _ := ssh.NewPublicKey(pub)
	return k
}

func (s *server) exitConnected() bool {
	s.exitMu.Lock()
	e := s.exit
	s.exitMu.Unlock()
	return e != nil && e.Status().Connected
}

// maintain 做一轮同步。Relay 令牌已失效（本地到期，或 Relay 拒绝）时，经直连向 Agent 换新令牌。
// 网络部分在一份配置副本上进行、不持锁，成功后在锁内合并：同步期间 onToken 换来的令牌和
// retire 置的标记不会被副本覆盖。出口节点用的令牌始终等于已写盘的那一枚。
func (s *server) maintain(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	s.mu.Lock()
	base := *s.cfg
	s.mu.Unlock()
	need := relayTokenExpired(&base)
	if !need && !s.exitConnected() {
		if rc := s.relay(); rc.Configured() {
			need = errors.Is(probeRelay(ctx, rc), tunnel.ErrSubtokenExpired)
		}
	}
	// 同步本身不写盘：只有 commit 在持锁时写，免得副本把 onToken、retire 刚写的内容盖掉。
	noSave := func(*clientcfg.Config, string) error { return nil }
	next := base
	_, err := doSyncWith(ctx, s.dir, &next, s.key, need, noSave)
	if err != nil && !need && next.Agent != "" && errors.Is(err, tunnel.ErrSubtokenExpired) {
		// 走到了 Relay 并被告知子令牌已失效：直连再试一次，这次请 Agent 换新令牌。
		next = base
		_, err = doSyncWith(ctx, s.dir, &next, s.key, true, noSave)
	}
	if err != nil {
		s.log.Warn("同步配置失败", "err", err)
		s.commitFailure(next.LastSyncErr)
		s.refresh()
		return
	}
	s.commit(base, next)
	s.refresh()
}

// commitFailure 在持锁时把同步失败的原因记到当前配置并写盘（只在内容变了时写）。
func (s *server) commitFailure(msg string) {
	if msg == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.LastSyncErr == msg {
		return
	}
	next := *s.cfg
	next.LastSyncErr = msg
	if err := saveConfig(&next, s.dir); err != nil {
		s.log.Error("保存同步失败原因时写盘失败", "err", err)
		return
	}
	*s.cfg = next
}

// commit 把同步结果（next，尚未写盘）并入当前配置，并在持锁时写盘。
// 没有实质变化（只有同步时间）时不写盘（设计 D7）；写盘失败则整体放弃，内存和磁盘都不前进。
func (s *server) commit(base, next clientcfg.Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.cfg
	merged := next
	dirty := false
	if next.Relay.Token == base.Relay.Token && cur.Relay.Token != base.Relay.Token {
		// 同步期间 onToken 换了令牌，而这次同步没带新令牌：保留换来的那枚。
		merged.Relay.Token, merged.Relay.TokenID, merged.Relay.Expires = cur.Relay.Token, cur.Relay.TokenID, cur.Relay.Expires
		dirty = true
	}
	if cur.Node.Retired && !merged.Node.Retired {
		merged.Node.Retired = true
		dirty = true
	}
	if dirty || next.Revision != base.Revision || next.Relay.Token != base.Relay.Token || next.LastSyncErr != base.LastSyncErr {
		if err := saveConfig(&merged, s.dir); err != nil {
			s.log.Error("同步结果写盘失败，继续沿用原配置和令牌", "err", err)
			return
		}
	}
	*s.cfg = merged
	s.rmu.Lock()
	s.rc.Token = merged.Relay.Token
	s.rmu.Unlock()
}

// probeRelay 用当前令牌问一次 Relay，测试里可替换。
var probeRelay = func(ctx context.Context, rc tunnel.RelayConfig) error {
	_, err := tunnel.QueryRelay(ctx, rc)
	return err
}

// serve 是服务进程：配了 Relay 时以出口节点的身份保持在线（接收令牌轮换），
// 并定时向 Agent 同步配置，直到 ctx 结束。
func serve(ctx context.Context, dir string, log *slog.Logger) error {
	s, err := newServer(dir, log)
	if err != nil {
		return err
	}
	s.ctx = ctx
	s.refresh()
	defer s.wg.Wait()
	defer func() {
		s.exitMu.Lock()
		if s.stopEx != nil {
			s.stopEx()
		}
		s.exitMu.Unlock()
	}()

	s.mu.Lock()
	// 没有 node 范围的客户端不会登记，只要已经知道节点编号（控制连接要用）就不必先同步。
	first := relayTokenExpired(s.cfg) || s.cfg.Node.ID == "" || (slices.Contains(s.cfg.Scopes, "node") && !s.cfg.Node.Enrolled)
	s.mu.Unlock()
	if first {
		s.maintain(ctx)
	}
	t := time.NewTicker(syncInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			s.maintain(ctx)
		}
	}
}
