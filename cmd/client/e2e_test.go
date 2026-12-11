package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/clientcfg"
	"github.com/xuebkgithub/webssh/internal/clienttoken"
	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/webapi"
)

// e2eAgent 是进程内的 Agent：真的 webapi.Server，账号配置条目放在内存里（不依赖 Vaultwarden）。
type e2eAgent struct {
	api   *webapi.Server
	ts    *httptest.Server
	ck    *http.Cookie
	mu    sync.Mutex
	acc   node.Account
	token string // 账号的 Relay 令牌
}

func (a *e2eAgent) account() node.Account {
	a.mu.Lock()
	defer a.mu.Unlock()
	acc := a.acc
	acc.Nodes = append([]node.Entry(nil), a.acc.Nodes...)
	return acc
}

func (a *e2eAgent) call(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, a.ts.URL+"/api/v1"+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Origin", a.ts.URL)
	req.AddCookie(a.ck)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

const (
	e2eMaster = "主密码-不该出现在客户端-9f3a"
	e2eHost   = "内部数据库主机-xk7q"
	e2eAddr   = "10.77.66.55"
)

func newE2EAgent(t *testing.T, e *relayEnv) *e2eAgent {
	t.Helper()
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error { c.Email = "alice@example.com"; return nil }); err != nil {
		t.Fatal(err)
	}
	api := webapi.New(cfg, nil, quietLog)
	api.Version = "test"
	a := &e2eAgent{api: api, token: e.acct.Token}
	a.acc = node.Account{Version: 1, Transport: node.TransportRelay, Relay: e.acct}
	if _, err := a.acc.EnsureTunnelKey(); err != nil {
		t.Fatal(err)
	}
	// 账号里原有的、和客户端无关的节点：它们的名称和地址不该出现在客户端的数据目录里。
	a.acc.Nodes = []node.Entry{{ID: "n-other00001", Name: e2eHost, HostKey: e2eAddr, EnrolledAt: "2026-01-01T00:00:00Z"}}
	api.UseMemoryAccount(webapi.MemoryAccount{
		Unlocked: func() bool { return true },
		Load: func() (*node.Account, error) {
			acc := a.account()
			return &acc, nil
		},
		Save: func(_ context.Context, acc *node.Account) error {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.acc = *acc
			a.acc.Nodes = append([]node.Entry(nil), acc.Nodes...)
			return nil
		},
	})
	a.ts = httptest.NewServer(api.Handler())
	t.Cleanup(func() { a.ts.Close(); api.Close() })
	a.ck = api.OpenTestSession()
	return a
}

func relayNodeOnline(e *relayEnv, id string) bool {
	st, err := tunnel.QueryRelay(context.Background(), e.acct)
	if err != nil {
		return false
	}
	for _, n := range st.Nodes {
		if n.ID == id {
			return true
		}
	}
	return false
}

func e2eRun(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return code, out.String(), errb.String()
}

// 端到端：签发 -> 客户端只凭令牌经 Relay 加入 -> 列会话、取文件 -> Agent 经 Relay 把客户端当出口 ->
// 子令牌自动轮换后客户端仍在线 -> 吊销后客户端被断开、被拒绝，数据目录里没有 Agent 的秘密。
func TestE2EIssueJoinSyncRevoke(t *testing.T) {
	fastSync(t, time.Hour)
	e := newRelayEnv(t, false)
	a := newE2EAgent(t, e)

	// 1. 签发：node、config、sessions、files。
	status, out := a.call(t, "POST", "/clients", map[string]any{"name": "e2e笔记本", "scopes": []string{"node", "config", "sessions", "files"}})
	if status != 201 {
		t.Fatalf("签发: %d %v", status, out)
	}
	cl := out["client"].(map[string]any)
	id := cl["id"].(string)
	rawTok := out["token"].(string)
	tok, err := clienttoken.Decode(rawTok)
	if err != nil {
		t.Fatal(err)
	}
	if out["relay"] != "ok" || tok.RelayToken == "" || tok.RelayToken == e.acct.Token {
		t.Fatalf("令牌里应是子令牌: %v", out["relay"])
	}
	waitFor(t, func() bool { return relayNodeOnline(e, tok.Gate) })

	// 2. 客户端只带令牌加入（没有直连地址，只能经 Relay）。
	dir := t.TempDir()
	if code, so, se := e2eRun("join", "-data", dir, rawTok); code != 0 {
		t.Fatalf("join: %d %s %s", code, so, se)
	}
	cfg, err := clientcfg.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientID != id || cfg.Node.ID == "" || !cfg.Node.Enrolled || cfg.Node.TunnelPub == "" {
		t.Fatalf("加入后的配置: %+v", cfg)
	}
	nodeID := cfg.Node.ID
	var entry node.Entry
	for _, n := range a.account().Nodes {
		if n.ID == nodeID {
			entry = n
		}
	}
	if entry.ID == "" || entry.HostKey == "" {
		t.Fatalf("Agent 应登记出口节点: %+v", a.account().Nodes)
	}

	// 3. 列会话、取文件。
	if code, so, se := e2eRun("sessions", "list", "-data", dir); code != 0 {
		t.Fatalf("sessions list: %d %s %s", code, so, se)
	}
	remote := filepath.Join(t.TempDir(), "hello.txt")
	want := bytes.Repeat([]byte("端到端文件内容\n"), 2000)
	if err := os.WriteFile(remote, want, 0o600); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(t.TempDir(), "got.txt")
	if code, so, se := e2eRun("files", "get", "-data", dir, remote, local); code != 0 {
		t.Fatalf("files get: %d %s %s", code, so, se)
	}
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("取回的文件不一致: %v", err)
	}

	// 4. 启动客户端服务；Agent 用账号隧道密钥经 Relay 把客户端当出口节点转发。
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, dir, quietLog) }()
	t.Cleanup(func() {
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
	waitFor(t, func() bool { return relayNodeOnline(e, nodeID) })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer func() { _ = c.Close() }(); _, _ = io.Copy(c, c) }()
		}
	}()
	acc := a.account()
	signer, err := acc.Signer()
	if err != nil {
		t.Fatal(err)
	}
	hostPub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(entry.HostKey))
	if err != nil {
		t.Fatal(err)
	}
	echo := func() error {
		d := &tunnel.Dialer{
			Transport: tunnel.RelayTransport(func() tunnel.RelayConfig { return e.acct }),
			TunnelKey: func() (ssh.Signer, error) { return signer, nil },
			NodeKey:   func(string) (ssh.PublicKey, bool) { return hostPub, true },
		}
		defer d.Close()
		dctx, c1 := context.WithTimeout(context.Background(), 10*time.Second)
		defer c1()
		c, err := d.Dial(dctx, nodeID, ln.Addr().String())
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
	if err := echo(); err != nil {
		t.Fatalf("经客户端出口转发: %v", err)
	}

	// 5. 轮换：签发时子令牌只有 24 小时，不足 23 天，连上控制连接就会换新令牌；客户端写盘后继续在线。
	oldRelayTok := tok.RelayToken
	waitFor(t, func() bool {
		c, err := clientcfg.Load(dir)
		return err == nil && c.Relay.Token != "" && c.Relay.Token != oldRelayTok
	})
	rotated, _ := clientcfg.Load(dir)
	if !time.Now().Add(29 * 24 * time.Hour).Before(rotated.Relay.Expires) {
		t.Fatalf("新令牌应有约 30 天有效期: %v", rotated.Relay.Expires)
	}
	if !relayNodeOnline(e, nodeID) {
		t.Fatal("轮换后客户端应仍在线")
	}
	if err := echo(); err != nil {
		t.Fatalf("轮换后转发: %v", err)
	}
	// 轮换后 sessions list 用新令牌仍可用。
	if code, so, se := e2eRun("sessions", "list", "-data", dir); code != 0 {
		t.Fatalf("轮换后 sessions list: %d %s %s", code, so, se)
	}

	// 数据目录里没有 Agent 的秘密（吊销前就检查）。
	checkNoSecrets := func(when string) {
		t.Helper()
		pem := strings.Fields(acc.TunnelKey)
		forbidden := map[string]string{
			"主密码":          e2eMaster,
			"主机名称":         e2eHost,
			"主机地址":         e2eAddr,
			"账号的 Relay 令牌": a.token,
			"加入密钥":         tok.Secret,
		}
		for _, w := range pem {
			if len(w) > 24 {
				forbidden["隧道私钥"] = w
			}
		}
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			b, _ := os.ReadFile(p)
			for name, s := range forbidden {
				if s != "" && bytes.Contains(b, []byte(s)) {
					t.Errorf("%s：%s 里出现了%s", when, d.Name(), name)
				}
			}
			return nil
		})
	}
	checkNoSecrets("吊销前")

	// 6. 吊销：Gate 和客户端的 Relay 连接断开，之后 sessions list 被拒绝。
	if status, out := a.call(t, "DELETE", "/clients/"+id, nil); status != 200 {
		t.Fatalf("吊销: %d %v", status, out)
	}
	waitFor(t, func() bool { return !relayNodeOnline(e, nodeID) })
	waitFor(t, func() bool { return !relayNodeOnline(e, tok.Gate) })
	code, _, se := e2eRun("sessions", "list", "-data", dir)
	if code == 0 {
		t.Fatal("吊销后 sessions list 应被拒绝")
	}
	if se == "" {
		t.Fatal("被拒绝时应说明原因")
	}
	// 重连也被拒绝：几秒内节点不会回来。
	time.Sleep(1500 * time.Millisecond)
	if relayNodeOnline(e, nodeID) {
		t.Fatal("吊销后客户端不该再上线")
	}
	if err := echo(); err == nil {
		t.Fatal("吊销后 Agent 不该再能经客户端转发")
	}
	if n := len(a.account().Nodes); n != 1 {
		t.Fatalf("吊销后 Agent 应移除出口节点，只剩原有的: %+v", a.account().Nodes)
	}
	checkNoSecrets("吊销后")
}
