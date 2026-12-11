package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/clientcfg"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

func init() {
	register("sync", command{"从 Agent 同步配置", runSync})
}

const configRequest = "config@webssh"

// errReply 是 Agent 应答里的错误码。
var errText = map[string]string{
	"SCOPE_DENIED":      "令牌没有配置同步范围",
	"NOT_FOUND":         "Agent 上找不到这个客户端，可能已被吊销，需要重新签发令牌并 join",
	"RELAY_UNAVAILABLE": "Agent 暂时连不上 Relay，换不到新的 Relay 令牌，稍后重试",
}

// parseReply 解析 config@webssh / join@webssh 的应答。应答里有 error 字段时返回对应的错误。
func parseReply(b []byte) (clientcfg.SyncPayload, error) {
	var p clientcfg.SyncPayload
	var e struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(b, &e); err != nil {
		return p, errors.New("应答格式不对（来自 Agent）")
	}
	if e.Error != "" {
		if t, ok := errText[e.Error]; ok {
			return p, fmt.Errorf("%s（%s）", t, e.Error)
		}
		return p, fmt.Errorf("请求被 Agent 拒绝（%s）", e.Error)
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, errors.New("应答格式不对（来自 Agent）")
	}
	return p, nil
}

// doSync 向 Agent 拉一次配置并应用，成功时保存。needRelayToken 为真时只走直连，并请 Agent
// 换一枚新的 Relay 子令牌。被拒绝的下发项（含原因）在 rejected 里，其余项照常应用。
func doSync(ctx context.Context, dir string, cfg *clientcfg.Config, key ssh.Signer, needRelayToken bool) (rejected []string, err error) {
	return doSyncWith(ctx, dir, cfg, key, needRelayToken, saveConfig)
}

// doSyncWith 同 doSync，写盘经 save 进行。服务进程传一个什么都不做的函数，
// 由它自己在持锁时统一写盘（见 server.commit）。
func doSyncWith(ctx context.Context, dir string, cfg *clientcfg.Config, key ssh.Signer, needRelayToken bool, save func(*clientcfg.Config, string) error) (rejected []string, err error) {
	d := newDialer(cfg, key)
	defer d.Close()
	if needRelayToken {
		if cfg.Agent == "" {
			return nil, errors.New("中继令牌已失效，需要经直连向 Agent 换新令牌，但没有配置直连地址：先 config set agent 主机:端口，或在 Agent 上重新签发令牌并重新 join")
		}
		d.Transport = directOnly(cfg)
		d.Fallback = nil // 已知 Relay 令牌失效，不能退回 Relay

	}
	oldRev, oldErr := cfg.Revision, cfg.LastSyncErr
	req, _ := json.Marshal(map[string]any{"needRelayToken": needRelayToken, "revision": cfg.Revision})
	reply, err := d.Request(ctx, gateNode(cfg, "gate"), configRequest, req)
	var p clientcfg.SyncPayload
	if err == nil {
		p, err = parseReply(reply)
	}
	if err != nil {
		// 只在结果变了时写盘：同样的失败重复出现不反复改文件。
		if msg := err.Error(); cfg.LastSyncErr != msg {
			cfg.LastSyncErr = msg
			_ = save(cfg, dir)
		}
		return nil, err
	}
	rejected = cfg.Apply(p)
	// 没变化时不写盘（设计 D7）。
	if p.Revision != oldRev || p.Relay.Token != "" || cfg.LastSyncErr != oldErr {
		if err := save(cfg, dir); err != nil {
			return rejected, err
		}
	}
	return rejected, nil
}

// relayTokenExpired 报告本地记的 Relay 子令牌到期时间是否已过。不碰 Relay：
// 直连能同步时不应该去连中继。
func relayTokenExpired(cfg *clientcfg.Config) bool {
	return cfg.Relay.Token != "" && !cfg.Relay.Expires.IsZero() && !cfg.Relay.Expires.After(time.Now())
}

func runSync(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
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
	cfg, err := clientcfg.Load(dir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
	}
	if cfg.ClientID == "" {
		_, _ = fmt.Fprintln(stderr, "失败: 还没有加入 Agent，先执行 webssh-client join <令牌>")
		return 1
	}
	key, err := clientcfg.LoadIdentity(dir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败: 读不到身份密钥，需要重新 join:", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	need := relayTokenExpired(cfg)
	rejected, err := doSync(ctx, dir, cfg, key, need)
	if err != nil && !need && cfg.Agent != "" && errors.Is(err, tunnel.ErrSubtokenExpired) {
		// 走到了 Relay 并被告知子令牌已失效：直连再试一次，这次请 Agent 换新令牌。
		need = true
		rejected, err = doSync(ctx, dir, cfg, key, true)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
	}
	for _, r := range rejected {
		_, _ = fmt.Fprintln(stderr, "警告: 下发的设置被拒绝，保留原值 -", r)
	}
	if need {
		_, _ = fmt.Fprintln(stdout, "已同步配置，并换取了新的 Relay 令牌")
	} else {
		_, _ = fmt.Fprintln(stdout, "已同步配置")
	}
	return 0
}
