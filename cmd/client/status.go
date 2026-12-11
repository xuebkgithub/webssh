package main

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/clientcfg"
)

func init() {
	register("status", command{"显示本机客户端的状态", runStatus})
}

func hasScope(cfg *clientcfg.Config, s string) bool {
	for _, x := range cfg.Scopes {
		if x == s {
			return true
		}
	}
	return false
}

func runStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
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
		_, _ = fmt.Fprintln(stdout, "状态: 还没有加入 Agent，先执行 webssh-client join <令牌>")
		return 0
	}
	_, _ = fmt.Fprintln(stdout, "状态: 已加入")
	_, _ = fmt.Fprintln(stdout, "客户端 ID:", cfg.ClientID)
	_, _ = fmt.Fprintln(stdout, "范围:", strings.Join(cfg.Scopes, ","))
	or := func(s string) string {
		if s == "" {
			return "未配置"
		}
		return s
	}
	_, _ = fmt.Fprintln(stdout, "直连地址:", or(cfg.Agent))
	_, _ = fmt.Fprintln(stdout, "中继:", or(cfg.Relay.URL))
	if cfg.Relay.Token != "" {
		switch {
		case cfg.Relay.Expires.IsZero():
			_, _ = fmt.Fprintln(stdout, "中继令牌: 已设置")
		case !cfg.Relay.Expires.After(time.Now()):
			_, _ = fmt.Fprintln(stdout, "中继令牌: 已过期（执行 sync 经直连换新令牌；直连不可达时需在 Agent 上重新签发并重新 join）")
		default:
			_, _ = fmt.Fprintln(stdout, "中继令牌: 已设置，有效期至", cfg.Relay.Expires.Local().Format("2006-01-02 15:04"))
		}
	}
	sync := "关"
	if cfg.Sync {
		sync = "开"
	}
	if cfg.LastSync.IsZero() {
		_, _ = fmt.Fprintln(stdout, "配置同步:", sync, "，还没有同步过")
	} else {
		_, _ = fmt.Fprintln(stdout, "配置同步:", sync, "，上次", cfg.LastSync.Local().Format("2006-01-02 15:04:05"))
	}
	if cfg.LastSyncErr != "" {
		_, _ = fmt.Fprintln(stdout, "上次同步的问题:", cfg.LastSyncErr)
	}
	switch {
	case cfg.Node.Retired:
		_, _ = fmt.Fprintln(stdout, "出口节点: 已被 Agent 注销")
	case !hasScope(cfg, "node"):
		_, _ = fmt.Fprintln(stdout, "出口节点: 令牌没有授予出口节点范围")
	case cfg.Node.Enrolled:
		_, _ = fmt.Fprintln(stdout, "出口节点: 已登记，节点 ID", cfg.Node.ID)
	default:
		_, _ = fmt.Fprintln(stdout, "出口节点: 等待 Agent 解锁后完成出口节点登记，节点 ID", cfg.Node.ID)
	}
	return 0
}
