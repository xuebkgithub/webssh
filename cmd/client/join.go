package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/clientcfg"
	"github.com/xuebkgithub/webssh/internal/clienttoken"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

func init() {
	register("join", command{"用 Agent 签发的令牌加入（参数里写令牌、- 表示从标准输入读、或用 WEBSSH_CLIENT_TOKEN）", runJoin})
}

const (
	joinRequest = "join@webssh"
	tokenEnv    = "WEBSSH_CLIENT_TOKEN"
)

// handshakeWait 是 SSH 握手的时限，测试里调短。
var handshakeWait = 20 * time.Second

// readToken 按优先级取令牌：命令行参数 > "-"（标准输入）> 环境变量。
// 参数是 "-" 时读标准输入。
func readToken(arg string, stdin io.Reader) (string, error) {
	switch {
	case arg == "-":
		b, err := io.ReadAll(io.LimitReader(stdin, 64<<10))
		if err != nil {
			return "", errors.New("读取标准输入失败")
		}
		return strings.TrimSpace(string(b)), nil
	case arg != "":
		return strings.TrimSpace(arg), nil
	}
	if v := strings.TrimSpace(os.Getenv(tokenEnv)); v != "" {
		return v, nil
	}
	return "", errors.New("没有令牌：把令牌写在命令后面、用 - 从标准输入读，或设置环境变量 " + tokenEnv)
}

var stdinReader io.Reader = os.Stdin

func runJoin(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("join", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := dataFlag(fs)
	agent := fs.String("agent", "", "Agent 的直连地址 主机:端口（可选）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 1 {
		_, _ = fmt.Fprintln(stderr, "用法: webssh-client join [-data 目录] [-agent 主机:端口] [令牌|-]")
		return 2
	}
	raw, err := readToken(fs.Arg(0), stdinReader)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
	}
	tok, err := clienttoken.Decode(raw)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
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
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := doJoin(ctx, dir, cfg, tok, *agent); err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "已加入 Agent，客户端 ID", cfg.ClientID+"，范围", strings.Join(cfg.Scopes, ","))
	if cfg.Node.ID != "" && !cfg.Node.Enrolled {
		_, _ = fmt.Fprintln(stdout, "出口节点正在等待 Agent 解锁后完成登记，用 webssh-client status 查看")
	}
	return 0
}

// doJoin 完成加入并保存配置。失败时 client.json 和原有的身份密钥保持不变。
func doJoin(ctx context.Context, dir string, cfg *clientcfg.Config, tok clienttoken.Token, agent string) error {
	// 令牌里的 Relay 信息必须是 wss://。
	if tok.RelayURL != "" {
		if u, err := url.Parse(tok.RelayURL); err != nil || u.Scheme != "wss" || u.Host == "" {
			return errors.New("令牌里的中继地址不是 wss://，拒绝使用")
		}
	}
	next := *cfg
	if agent != "" {
		next.Agent = agent
	}
	if tok.RelayURL != "" {
		next.Relay.URL, next.Relay.Pin, next.Relay.Headers = tok.RelayURL, tok.RelayPin, tok.RelayHeaders
		next.Relay.Token, next.Relay.TokenID = tok.RelayToken, tok.RelayTokenID
	}
	next.GateNode = tok.Gate
	next.ClientID = tok.Client
	if next.Agent == "" && !relayConfig(&next).Configured() {
		return errors.New("令牌里没有中继信息，请用 -agent 指定 Agent 的直连地址（主机:端口）")
	}

	// 身份密钥先只放在内存里，加入成功后才写盘（失败不动原有的密钥）。
	key, keyPEM, err := clientcfg.GenerateIdentity()
	if err != nil {
		return err
	}

	var hostKey ssh.PublicKey
	reply, err := connectVia(ctx, &next, tok.Gate, true, true, func(nc net.Conn) ([]byte, error) {
		return joinOnConn(nc, tok, key, &hostKey)
	})
	if err != nil {
		return err
	}
	p, err := parseReply(reply)
	if err != nil {
		return err
	}
	if hostKey != nil {
		next.GateHostKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostKey)))
	}
	if rejected := next.Apply(p); len(rejected) > 0 {
		// 不阻止加入：被拒绝的项保留原值，sync 会再报告。
		next.LastSyncErr = strings.Join(rejected, "；")
	}
	oldID, oldIDErr := os.ReadFile(filepath.Join(dir, "identity.key"))
	if err := clientcfg.SaveIdentity(dir, keyPEM); err != nil {
		return err
	}
	if err := next.Save(dir); err != nil {
		if oldIDErr == nil {
			_ = clientcfg.SaveIdentity(dir, oldID)
		} else {
			_ = os.Remove(filepath.Join(dir, "identity.key"))
		}
		return err
	}
	*cfg = next
	return nil
}

var errHostKeyMismatch = errors.New("网关的主机公钥与令牌里的指纹不符，已中止，没有发送加入密钥（可能连到了别的机器，请核对地址和令牌）")

// joinOnConn 在 nc 上握手（主机公钥指纹必须等于令牌里的），口令认证后发 join@webssh，返回应答。
// 公钥不符时握手在发送口令之前就失败。
func joinOnConn(nc net.Conn, tok clienttoken.Token, key ssh.Signer, got *ssh.PublicKey) ([]byte, error) {
	mismatch := false
	cc := &ssh.ClientConfig{
		User:          tok.Client,
		Auth:          []ssh.AuthMethod{ssh.Password(tok.Secret)},
		ClientVersion: tunnel.ClientVersionString(),
		HostKeyCallback: func(_ string, _ net.Addr, k ssh.PublicKey) error {
			if ssh.FingerprintSHA256(k) != tok.HostFP {
				mismatch = true
				return errHostKeyMismatch
			}
			*got = k
			return nil
		},
		Timeout: handshakeWait,
	}
	_ = nc.SetDeadline(time.Now().Add(handshakeWait))
	conn, chans, reqs, err := ssh.NewClientConn(nc, "gate", cc)
	if err != nil {
		switch {
		case mismatch:
			return nil, &fatalError{errHostKeyMismatch}
		case strings.Contains(err.Error(), "unable to authenticate"):
			return nil, &fatalError{errors.New("令牌被 Agent 拒绝：它可能已经用过、已过期或已被吊销，请在 Agent 上重新签发")}
		}
		return nil, fmt.Errorf("握手失败：%v", err)
	}
	_ = nc.SetDeadline(time.Now().Add(handshakeWait))
	client := ssh.NewClient(conn, chans, reqs)
	defer func() { _ = client.Close() }()
	host, _ := os.Hostname()
	body, _ := json.Marshal(map[string]string{
		"key":     strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key.PublicKey()))),
		"host":    host,
		"version": version,
	})
	okReq, reply, err := client.SendRequest(joinRequest, true, body)
	if err != nil {
		return nil, fmt.Errorf("加入请求失败：%v", err)
	}
	if !okReq {
		return nil, &fatalError{errors.New("对端 Agent 不支持加入请求，请先更新 Agent")}
	}
	return reply, nil
}
