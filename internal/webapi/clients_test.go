package webapi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/clients"
	"github.com/xuebkgithub/webssh/internal/clienttoken"
	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// memAcct 是内存里的"保险库"：不依赖 Vaultwarden，只替换账号配置条目的读写。
type memAcct struct {
	mu       sync.Mutex
	unlocked bool
	acc      node.Account
	saves    int
	failSave bool
}

func (m *memAcct) access() acctAccess {
	return acctAccess{
		unlocked: func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.unlocked },
		load: func() (*node.Account, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if !m.unlocked {
				return nil, vault.ErrLocked
			}
			a := m.acc
			a.Nodes = append([]node.Entry(nil), m.acc.Nodes...)
			return &a, nil
		},
		save: func(_ context.Context, a *node.Account) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			if !m.unlocked {
				return vault.ErrLocked
			}
			if m.failSave {
				return errors.New("模拟保险库写入失败")
			}
			m.acc = *a
			m.acc.Nodes = append([]node.Entry(nil), a.Nodes...)
			m.saves++
			return nil
		},
	}
}

func (m *memAcct) setUnlocked(v bool) { m.mu.Lock(); m.unlocked = v; m.mu.Unlock() }

func (m *memAcct) nodes() []node.Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]node.Entry(nil), m.acc.Nodes...)
}

type clientRig struct {
	*harness
	mem   *memAcct
	relay *relay.Server
	rts   *httptest.Server
	down  atomic.Bool
	cfg   tunnel.RelayConfig // 账号的 Relay 设置
	token string
}

const rigEmail = "alice@example.com"

// newClientRig 起一个带内存保险库的 Agent 和一个真的 Relay。withRelay 为假时账号没有配 Relay。
func newClientRig(t *testing.T, withRelay bool, oldRelay bool) *clientRig {
	t.Helper()
	h := newHarness(t)
	r := &clientRig{harness: h, mem: &memAcct{unlocked: true}}
	if err := h.api.cfg.Update(func(c *config.Config) error { c.Email = rigEmail; return nil }); err != nil {
		t.Fatal(err)
	}
	r.mem.acc = node.Account{Version: 1, Transport: node.TransportRelay, TunnelKey: tunnelKeyPEM(t)}
	if withRelay {
		subs, _ := relay.LoadSubtokens("")
		r.relay = relay.New(relay.Config{Token: "shared-token-0123456789", Subtokens: subs}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		_, r.token, _ = r.relay.AddUser(rigEmail, "")
		inner := r.relay.Handler()
		r.rts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			if r.down.Load() {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			if oldRelay && strings.HasPrefix(q.URL.Path, "/v1/subtokens") {
				http.NotFound(w, q)
				return
			}
			inner.ServeHTTP(w, q)
		}))
		t.Cleanup(r.rts.Close)
		r.cfg = tunnel.RelayConfig{URL: "ws" + strings.TrimPrefix(r.rts.URL, "http"), Token: r.token, User: rigEmail}
		r.mem.acc.Relay = r.cfg
	}
	h.api.hub.acct = r.mem.access()
	// 已解锁的会话：直接放一个浏览器会话令牌。
	h.api.mu.Lock()
	h.api.webSessions["rig-session"] = time.Now().Add(time.Hour)
	h.api.mu.Unlock()
	h.http.Jar.SetCookies(mustURL(h.ts.URL), []*http.Cookie{{Name: cookieName, Value: "rig-session", Path: "/"}})
	return r
}

func tunnelKeyPEM(t *testing.T) string {
	t.Helper()
	acc := &node.Account{}
	if _, err := acc.EnsureTunnelKey(); err != nil {
		t.Fatal(err)
	}
	return acc.TunnelKey
}

func newTestSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// listen 打开直连入口，返回监听地址。
func (r *clientRig) listen(t *testing.T) string {
	t.Helper()
	if err := r.api.cfg.Update(func(c *config.Config) error { c.ClientListen = "127.0.0.1:0"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := r.api.syncClientListen(); err != nil {
		t.Fatal(err)
	}
	a := r.api.hub.listenAddr()
	if a == "" {
		t.Fatal("没有监听")
	}
	return a
}

func (r *clientRig) issue(t *testing.T, body map[string]any) (client map[string]any, token string, tok clienttoken.Token, out map[string]any) {
	t.Helper()
	out = r.must("POST", "/clients", body)
	client = out["client"].(map[string]any)
	token = out["token"].(string)
	var err error
	if tok, err = clienttoken.Decode(token); err != nil {
		t.Fatal(err)
	}
	return
}

func (r *clientRig) sshConf(user string, auth ssh.AuthMethod, hostFP string) *ssh.ClientConfig {
	return &ssh.ClientConfig{
		User: user, Auth: []ssh.AuthMethod{auth}, ClientVersion: "SSH-2.0-WebSSH_8",
		HostKeyCallback: func(_ string, _ net.Addr, k ssh.PublicKey) error {
			if ssh.FingerprintSHA256(k) != hostFP {
				return errors.New("Gate 主机密钥指纹不符")
			}
			return nil
		},
		Timeout: 5 * time.Second,
	}
}

// join 像客户端那样加入：口令认证，发 join@webssh。返回客户端密钥和应答。
func (r *clientRig) join(t *testing.T, addr string, tok clienttoken.Token) (ssh.Signer, map[string]any) {
	t.Helper()
	signer := newTestSigner(t)
	c, err := ssh.Dial("tcp", addr, r.sshConf(tok.Client, ssh.Password(tok.Secret), tok.HostFP))
	if err != nil {
		t.Fatalf("加入时连接: %v", err)
	}
	defer func() { _ = c.Close() }()
	payload, _ := json.Marshal(map[string]string{"key": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))), "host": "laptop", "version": "0.0.1"})
	ok, reply, err := c.SendRequest("join@webssh", true, payload)
	if err != nil || !ok {
		t.Fatalf("join@webssh: %v %v", ok, err)
	}
	var out map[string]any
	if err := json.Unmarshal(reply, &out); err != nil {
		t.Fatalf("join 应答不是 JSON: %q", reply)
	}
	return signer, out
}

func (r *clientRig) connect(t *testing.T, addr string, tok clienttoken.Token, signer ssh.Signer) *ssh.Client {
	t.Helper()
	c, err := ssh.Dial("tcp", addr, r.sshConf(tok.Client, ssh.PublicKeys(signer), tok.HostFP))
	if err != nil {
		t.Fatalf("公钥连接: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (r *clientRig) configReq(t *testing.T, c *ssh.Client, body string) (map[string]any, string) {
	t.Helper()
	ok, reply, err := c.SendRequest("config@webssh", true, []byte(body))
	if err != nil || !ok {
		t.Fatalf("config@webssh: %v %v", ok, err)
	}
	var out map[string]any
	if err := json.Unmarshal(reply, &out); err != nil {
		t.Fatalf("config 应答不是 JSON: %q", reply)
	}
	return out, string(reply)
}

func (r *clientRig) subtokenValid(tokenStr string) bool {
	cfg := r.cfg
	cfg.Token = tokenStr
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := tunnel.QueryRelay(ctx, cfg)
	return err == nil
}

func (r *clientRig) storeClient(id string) (clients.Client, bool) {
	for _, c := range r.api.hub.store.List() {
		if c.ID == id {
			return c, true
		}
	}
	return clients.Client{}, false
}

func TestIssueRequiresUnlock(t *testing.T) {
	r := newClientRig(t, true, false)
	r.mem.setUnlocked(false)
	r.expect("POST", "/clients", map[string]any{"name": "笔记本"}, 423, "VAULT_LOCKED")
	r.expect("DELETE", "/clients/c-000000000000", nil, 423, "VAULT_LOCKED")
	if n := len(r.api.hub.store.List()); n != 0 {
		t.Fatalf("锁定时不该留下记录: %d", n)
	}
}

func TestIssueNodeNeedsRelay(t *testing.T) {
	// 没配 Relay：默认范围含 node，被拒绝并说明原因。
	r := newClientRig(t, false, false)
	out := r.expect("POST", "/clients", map[string]any{"name": "a"}, 400, "BAD_REQUEST")
	if msg, _ := out["message"].(string); !strings.Contains(msg, "Relay") {
		t.Fatalf("应说明原因: %v", out)
	}
	r.expect("POST", "/clients", map[string]any{"name": "a", "scopes": []string{"node"}}, 400, "BAD_REQUEST")
	// 不要 node 范围就不需要 Relay。
	got := r.must("POST", "/clients", map[string]any{"name": "a", "scopes": []string{"config"}})
	if got["relay"] != "none" {
		t.Fatalf("没配 Relay: %v", got)
	}
	// 配了 Relay 但账号的传输方式不是 Relay。
	r2 := newClientRig(t, true, false)
	r2.mem.acc.Transport = node.TransportTailscale
	r2.expect("POST", "/clients", map[string]any{"name": "a", "scopes": []string{"node", "config"}}, 400, "BAD_REQUEST")
	if n := len(r2.api.hub.store.List()); n != 0 {
		t.Fatalf("被拒绝时不该留下记录: %d", n)
	}
	r2.expect("POST", "/clients", map[string]any{"name": ""}, 400, "BAD_REQUEST")
	r2.expect("POST", "/clients", map[string]any{"name": "a", "scopes": []string{"root"}}, 400, "BAD_REQUEST")
}

func TestIssueAndList(t *testing.T) {
	r := newClientRig(t, true, false)
	client, token, tok, out := r.issue(t, map[string]any{"name": "笔记本", "days": 30})
	if out["relay"] != "ok" || !strings.HasPrefix(token, "wsc1.") {
		t.Fatalf("签发应答: %v", out)
	}
	if client["state"] != "pending" || client["name"] != "笔记本" || client["expires"] == nil || !strings.HasPrefix(client["id"].(string), "c-") {
		t.Fatalf("client: %v", client)
	}
	scopes := fmt.Sprint(client["scopes"])
	if scopes != "[node config]" {
		t.Fatalf("默认范围: %s", scopes)
	}
	if tok.Client != client["id"] || tok.Secret == "" || !strings.HasPrefix(tok.HostFP, "SHA256:") || tok.Gate == "" ||
		tok.RelayURL != r.cfg.URL || tok.RelayToken == "" || tok.RelayTokenID == "" {
		t.Fatalf("令牌内容: %+v", tok)
	}
	if tok.RelayToken == r.token {
		t.Fatal("令牌里不能是账号的 Relay 令牌")
	}
	if !r.subtokenValid(tok.RelayToken) {
		t.Fatal("给客户端的子令牌应在 Relay 上有效")
	}
	// 列表不含令牌和加入密钥。
	status, raw := r.rawGet(t, "/clients")
	if status != 200 {
		t.Fatalf("list: %d %s", status, raw)
	}
	for _, secret := range []string{token, tok.Secret, tok.RelayToken, r.token, "wsc1."} {
		if strings.Contains(raw, secret) {
			t.Fatalf("列表里不该出现 %q: %s", secret[:6], raw)
		}
	}
	var lst struct {
		Clients []map[string]any `json:"clients"`
	}
	if err := json.Unmarshal([]byte(raw), &lst); err != nil || len(lst.Clients) != 1 {
		t.Fatalf("list: %s", raw)
	}
	c := lst.Clients[0]
	nd, _ := c["node"].(map[string]any)
	for _, k := range []string{"id", "name", "scopes", "state", "created", "expires", "lastSeen", "host", "node", "relay"} {
		if _, ok := c[k]; !ok {
			t.Fatalf("列表缺少 %s: %v", k, c)
		}
	}
	if c["relay"] != "ok" || nd["pending"] != false || nd["enrolled"] != false || nd["id"] == "" {
		t.Fatalf("list 项: %v", c)
	}
	// 落盘的文件里也没有明文。
	disk := readFile(t, r.api.cfg.Path("clients.json"))
	for _, secret := range []string{tok.Secret, tok.RelayToken, token} {
		if strings.Contains(disk, secret) {
			t.Fatal("clients.json 里不该有令牌明文")
		}
	}
	if !strings.Contains(disk, r.token) {
		// 账号 Relay 令牌的副本在文件里（设计 D5），这里只确认文件权限。
		t.Log("账号令牌副本不在文件里")
	}
}

func TestJoinEnrollsNodeWhenUnlocked(t *testing.T) {
	r := newClientRig(t, true, false)
	addr := r.listen(t)
	client, _, tok, _ := r.issue(t, map[string]any{"name": "笔记本"})
	signer, reply := r.join(t, addr, tok)
	if reply["error"] != nil {
		t.Fatalf("加入被拒绝: %v", reply)
	}
	if cl, _ := reply["client"].(map[string]any); cl["id"] != client["id"] || fmt.Sprint(cl["scopes"]) != "[node config]" {
		t.Fatalf("join 应答: %v", reply)
	}
	nodes := r.mem.nodes()
	if len(nodes) != 1 {
		t.Fatalf("保险库的节点: %+v", nodes)
	}
	want := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	nd := reply["node"].(map[string]any)
	if nodes[0].HostKey != want || nodes[0].Name != "笔记本" || nodes[0].ID != nd["id"] || nodes[0].EnrolledAt == "" || nd["enrolled"] != true {
		t.Fatalf("节点登记: %+v 应答 %v", nodes[0], nd)
	}
	c, _ := r.storeClient(client["id"].(string))
	if c.State != clients.StateActive || !c.NodeEnrolled || c.NodePending || c.Host != "laptop" {
		t.Fatalf("记录: %+v", c)
	}
	// 加入密钥只能用一次。
	if _, err := ssh.Dial("tcp", addr, r.sshConf(tok.Client, ssh.Password(tok.Secret), tok.HostFP)); err == nil {
		t.Fatal("加入密钥不该能再用")
	}
	// 之后用公钥连得上。
	r.connect(t, addr, tok, signer)
}

func TestJoinPendingUntilUnlock(t *testing.T) {
	r := newClientRig(t, true, false)
	addr := r.listen(t)
	client, _, tok, _ := r.issue(t, map[string]any{"name": "笔记本"})
	r.mem.setUnlocked(false)
	signer, reply := r.join(t, addr, tok)
	if reply["error"] != nil {
		t.Fatalf("锁定时也应能加入: %v", reply)
	}
	if nd := reply["node"].(map[string]any); nd["enrolled"] != false {
		t.Fatalf("锁定时节点应未登记: %v", nd)
	}
	if len(r.mem.nodes()) != 0 {
		t.Fatal("锁定时不该写保险库")
	}
	id := client["id"].(string)
	if c, _ := r.storeClient(id); !c.NodePending || c.NodeEnrolled || c.State != clients.StateActive {
		t.Fatalf("应记为待登记: %+v", c)
	}
	// 列表里 pending 为真。
	var found bool
	for _, c := range r.must("GET", "/clients", nil)["clients"].([]any) {
		m := c.(map[string]any)
		if m["id"] == id {
			found = true
			if nd := m["node"].(map[string]any); nd["pending"] != true || nd["enrolled"] != false {
				t.Fatalf("list node: %v", nd)
			}
		}
	}
	if !found {
		t.Fatal("列表里没有这个客户端")
	}
	// 解锁、同步之后补写。
	r.mem.setUnlocked(true)
	acc, _ := r.mem.access().load()
	r.api.reconcileClients(acc)
	nodes := r.mem.nodes()
	if len(nodes) != 1 || nodes[0].ID == "" || nodes[0].HostKey != strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) {
		t.Fatalf("补写后的节点: %+v", nodes)
	}
	if c, _ := r.storeClient(id); c.NodePending || !c.NodeEnrolled {
		t.Fatalf("补写后的记录: %+v", c)
	}
	// 再次同步不重复登记。
	acc, _ = r.mem.access().load()
	r.api.reconcileClients(acc)
	if n := len(r.mem.nodes()); n != 1 {
		t.Fatalf("重复登记: %d", n)
	}
}

func flatKeys(m map[string]any) []string {
	var out []string
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok && k != "headers" {
			for _, s := range flatKeys(sub) {
				out = append(out, k+"."+s)
			}
			continue
		}
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestConfigWhitelist(t *testing.T) {
	r := newClientRig(t, true, false)
	addr := r.listen(t)
	// 账号里有别的东西：不该出现在应答里。
	r.mem.acc.Nodes = []node.Entry{{ID: "n-aaaaaaaaaaaa", Name: "机密的服务器名", HostKey: "ssh-ed25519 AAAA"}}
	_ = r.api.cfg.Update(func(c *config.Config) error {
		c.UpdateURL, c.UpdateMirrors, c.UpdateProxy = "https://updates.example.com", []string{"https://m.example.com/"}, "socks5://127.0.0.1:1080"
		return nil
	})
	_, _, tok, _ := r.issue(t, map[string]any{"name": "笔记本"})
	signer, _ := r.join(t, addr, tok)
	conn := r.connect(t, addr, tok, signer)
	got, raw := r.configReq(t, conn, `{}`)
	want := []string{"node.enrolled", "node.id", "node.tunnelPub", "relay.gate", "relay.headers", "relay.pin", "relay.url",
		"revision", "update.mirrors", "update.proxy", "update.url"}
	if k := flatKeys(got); strings.Join(k, ",") != strings.Join(want, ",") {
		t.Fatalf("键集合 %v，期望 %v", k, want)
	}
	for _, bad := range []string{"tunnelKey", "机密的服务器名", "n-aaaaaaaaaaaa", r.token, tok.RelayToken, "PRIVATE KEY", "\"token\""} {
		if strings.Contains(raw, bad) {
			t.Fatalf("应答里不该有 %q: %s", bad, raw)
		}
	}
	rl := got["relay"].(map[string]any)
	if rl["url"] != r.cfg.URL || rl["gate"] != tok.Gate {
		t.Fatalf("relay: %v", rl)
	}
	nd := got["node"].(map[string]any)
	if nd["tunnelPub"] != (&node.Account{TunnelKey: r.mem.acc.TunnelKey}).TunnelPub() || nd["tunnelPub"] == "" {
		t.Fatalf("tunnelPub: %v", nd)
	}
	if up := got["update"].(map[string]any); up["url"] != "https://updates.example.com" || up["proxy"] != "socks5://127.0.0.1:1080" {
		t.Fatalf("update: %v", up)
	}
	// 没有 node 范围时 node 里只有节点编号（控制连接要用，不是秘密），没有隧道公钥和登记状态。
	c2, _, tok2, _ := r.issue(t, map[string]any{"name": "只要配置", "scopes": []string{"config"}})
	s2, _ := r.join(t, addr, tok2)
	got2, raw2 := r.configReq(t, r.connect(t, addr, tok2, s2), `{}`)
	nd2, _ := got2["node"].(map[string]any)
	stored2, _ := r.storeClient(c2["id"].(string))
	if len(nd2) != 1 || nd2["id"] == "" || nd2["id"] != stored2.NodeID {
		t.Fatalf("没有 node 范围时 node 只应有 id: %v", got2)
	}
	if strings.Contains(raw2, "tunnelPub") || strings.Contains(raw2, "enrolled") {
		t.Fatalf("没有 node 范围不该有隧道公钥和登记状态: %s", raw2)
	}
	// revision 稳定。
	again, _ := r.configReq(t, conn, `{}`)
	if again["revision"] != got["revision"] {
		t.Fatal("内容没变，revision 应相同")
	}
	// 没有 config 范围：SCOPE_DENIED。
	_, _, tok3, _ := r.issue(t, map[string]any{"name": "只要会话", "scopes": []string{"sessions"}})
	s3, jr3 := r.join(t, addr, tok3)
	if nd, _ := jr3["node"].(map[string]any); len(nd) != 1 || nd["id"] == "" {
		t.Fatalf("只有 sessions 范围的客户端加入时也应拿到节点编号: %v", jr3)
	}
	denied, _ := r.configReq(t, r.connect(t, addr, tok3, s3), `{}`)
	if denied["error"] != "SCOPE_DENIED" {
		t.Fatalf("应拒绝: %v", denied)
	}
}

func TestConfigNeedRelayToken(t *testing.T) {
	r := newClientRig(t, true, false)
	addr := r.listen(t)
	client, _, tok, _ := r.issue(t, map[string]any{"name": "笔记本"})
	signer, _ := r.join(t, addr, tok)
	conn := r.connect(t, addr, tok, signer)
	got, raw := r.configReq(t, conn, `{"needRelayToken":true}`)
	rl := got["relay"].(map[string]any)
	newTok, _ := rl["token"].(string)
	if newTok == "" || rl["tokenId"] == "" || rl["expires"] == "" || newTok == tok.RelayToken || rl["tokenId"] == tok.RelayTokenID {
		t.Fatalf("应带新子令牌: %v", rl)
	}
	if strings.Contains(raw, r.token) {
		t.Fatal("不能泄露账号令牌")
	}
	if r.subtokenValid(tok.RelayToken) {
		t.Fatal("旧子令牌应已被删除")
	}
	if !r.subtokenValid(newTok) {
		t.Fatal("新子令牌应有效")
	}
	c, _ := r.storeClient(client["id"].(string))
	if c.RelaySubID != rl["tokenId"] {
		t.Fatalf("记录里的子令牌编号: %q 应为 %v", c.RelaySubID, rl["tokenId"])
	}
	// 之后的普通同步不再带令牌。
	plain, _ := r.configReq(t, conn, `{}`)
	if _, ok := plain["relay"].(map[string]any)["token"]; ok {
		t.Fatal("没要令牌就不该带")
	}
}

func TestRevokeKicksAndDeletesSubtoken(t *testing.T) {
	r := newClientRig(t, true, false)
	addr := r.listen(t)
	client, _, tok, _ := r.issue(t, map[string]any{"name": "笔记本"})
	signer, _ := r.join(t, addr, tok)
	conn := r.connect(t, addr, tok, signer)
	id := client["id"].(string)
	if len(r.mem.nodes()) != 1 {
		t.Fatal("加入后应登记节点")
	}
	r.expect("DELETE", "/clients/c-ffffffffffff", nil, 404, "NOT_FOUND")

	r.must("DELETE", "/clients/"+id, nil)
	done := make(chan struct{})
	go func() { _ = conn.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Gate 上的连接没有断开")
	}
	if r.subtokenValid(tok.RelayToken) {
		t.Fatal("Relay 上这个子令牌应失效")
	}
	if _, ok := r.storeClient(id); ok {
		t.Fatal("记录应已删除")
	}
	if len(r.mem.nodes()) != 0 {
		t.Fatalf("节点应已移出保险库: %+v", r.mem.nodes())
	}
	if _, err := ssh.Dial("tcp", addr, r.sshConf(tok.Client, ssh.PublicKeys(signer), tok.HostFP)); err == nil {
		t.Fatal("吊销后不该再能连")
	}
	r.expect("DELETE", "/clients/"+id, nil, 404, "NOT_FOUND")
	if l := r.must("GET", "/clients", nil)["clients"].([]any); len(l) != 0 {
		t.Fatalf("列表应为空: %v", l)
	}
}

func TestRevokeRelayDownRetries(t *testing.T) {
	r := newClientRig(t, true, false)
	client, _, tok, _ := r.issue(t, map[string]any{"name": "笔记本", "scopes": []string{"config"}})
	id := client["id"].(string)
	r.down.Store(true)
	r.must("DELETE", "/clients/"+id, nil)
	if p := r.api.hub.store.Snapshot().PendingRelayRevoke; len(p) != 1 || p[0] != tok.RelayTokenID {
		t.Fatalf("应记入待吊销: %v", p)
	}
	// Relay 还没好：定时任务试了也不丢记录。
	r.api.clientCleanup()
	if p := r.api.hub.store.Snapshot().PendingRelayRevoke; len(p) != 1 {
		t.Fatalf("Relay 仍不可用时应保留: %v", p)
	}
	r.down.Store(false)
	r.api.clientCleanup()
	if p := r.api.hub.store.Snapshot().PendingRelayRevoke; len(p) != 0 {
		t.Fatalf("Relay 恢复后应清空: %v", p)
	}
	if r.subtokenValid(tok.RelayToken) {
		t.Fatal("恢复后子令牌应已删除")
	}
}

func TestExpiredClientRevoked(t *testing.T) {
	t.Run("解锁", func(t *testing.T) {
		r := newClientRig(t, true, false)
		addr := r.listen(t)
		client, _, tok, _ := r.issue(t, map[string]any{"name": "笔记本", "days": 1})
		signer, _ := r.join(t, addr, tok)
		conn := r.connect(t, addr, tok, signer)
		id := client["id"].(string)
		r.api.clientCleanup()
		if _, ok := r.storeClient(id); !ok {
			t.Fatal("未过期不该被清理")
		}
		r.api.hub.store.SetClock(func() time.Time { return time.Now().Add(48 * time.Hour) })
		r.api.clientCleanup()
		if _, ok := r.storeClient(id); ok {
			t.Fatal("过期的客户端应被吊销")
		}
		done := make(chan struct{})
		go func() { _ = conn.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("过期后连接应被断开")
		}
		if r.subtokenValid(tok.RelayToken) || len(r.mem.nodes()) != 0 {
			t.Fatal("子令牌和节点都应已移除")
		}
	})
	t.Run("锁定时节点留到解锁", func(t *testing.T) {
		r := newClientRig(t, true, false)
		addr := r.listen(t)
		client, _, tok, _ := r.issue(t, map[string]any{"name": "笔记本", "days": 1})
		r.join(t, addr, tok)
		id := client["id"].(string)
		r.mem.setUnlocked(false)
		r.api.hub.store.SetClock(func() time.Time { return time.Now().Add(48 * time.Hour) })
		r.api.clientCleanup()
		if r.subtokenValid(tok.RelayToken) {
			t.Fatal("锁定时也应删子令牌")
		}
		if len(r.mem.nodes()) != 1 {
			t.Fatal("锁定时不能动保险库")
		}
		if _, ok := r.storeClient(id); !ok {
			t.Fatal("节点还没移除，记录要留着等解锁")
		}
		r.mem.setUnlocked(true)
		r.api.clientCleanup()
		if len(r.mem.nodes()) != 0 {
			t.Fatal("解锁后应移除节点")
		}
		if _, ok := r.storeClient(id); ok {
			t.Fatal("解锁后记录应删除")
		}
	})
	t.Run("加入期限已过的待加入客户端", func(t *testing.T) {
		r := newClientRig(t, true, false)
		client, _, tok, _ := r.issue(t, map[string]any{"name": "没人用"})
		r.api.hub.store.SetClock(func() time.Time { return time.Now().Add(25 * time.Hour) })
		r.api.clientCleanup()
		if _, ok := r.storeClient(client["id"].(string)); ok {
			t.Fatal("过了加入期限的 pending 记录应被清理")
		}
		if r.subtokenValid(tok.RelayToken) {
			t.Fatal("它的子令牌应一并删除")
		}
	})
}

func TestClientListenDefaultOff(t *testing.T) {
	r := newClientRig(t, true, false)
	if err := r.api.syncClientListen(); err != nil {
		t.Fatal(err)
	}
	if a := r.api.hub.listenAddr(); a != "" {
		t.Fatalf("默认不该监听: %s", a)
	}
	// 签发客户端也不会打开监听。
	r.issue(t, map[string]any{"name": "笔记本"})
	if a := r.api.hub.listenAddr(); a != "" {
		t.Fatalf("签发后不该监听: %s", a)
	}
	// 设置里改：非法地址 400，空是关闭。
	for _, bad := range []string{"not-an-address", "127.0.0.1:99999", "127.0.0.1:0", "127.0.0.1", "a b:80"} {
		r.expect("PUT", "/settings", map[string]any{"clientListen": bad}, 400, "BAD_REQUEST")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	if got := r.must("PUT", "/settings", map[string]any{"clientListen": addr}); got["clientListen"] != addr {
		t.Fatalf("设置应答: %v", got["clientListen"])
	}
	if a := r.api.hub.listenAddr(); a != addr {
		t.Fatalf("应监听 %s，实际 %q", addr, a)
	}
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("应能连上: %v", err)
	}
	_ = c.Close()
	r.must("PUT", "/settings", map[string]any{"clientListen": ""})
	if a := r.api.hub.listenAddr(); a != "" {
		t.Fatalf("清空后应关闭: %s", a)
	}
}

func TestOldRelayUnsupported(t *testing.T) {
	r := newClientRig(t, true, true)
	client, _, tok, out := r.issue(t, map[string]any{"name": "笔记本"})
	if out["relay"] != "unsupported" {
		t.Fatalf("应提示不支持: %v", out)
	}
	if tok.RelayToken != "" || tok.RelayTokenID != "" {
		t.Fatalf("令牌里不该有 rt/ri: %+v", tok)
	}
	if tok.RelayURL != "" {
		t.Fatalf("旧版 Relay 时令牌里不该有 Relay 部分: %+v", tok)
	}
	if tok.Client != client["id"] || tok.Secret == "" || tok.HostFP == "" {
		t.Fatalf("令牌其余部分应照常: %+v", tok)
	}
	for _, c := range r.must("GET", "/clients", nil)["clients"].([]any) {
		if c.(map[string]any)["relay"] != "none" {
			t.Fatalf("list 的 relay: %v", c)
		}
	}
	// 账号令牌绝不会进令牌。
	if strings.Contains(fmt.Sprint(tok), r.token) {
		t.Fatal("账号令牌泄露")
	}
}

func TestClientAuditLog(t *testing.T) {
	logs, err := logx.Open(filepath.Join(t.TempDir(), "agent.log"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(logs.Close)
	h := newHarnessWithLogs(t, logs)
	r := &clientRig{harness: h, mem: &memAcct{unlocked: true}}
	r.mem.acc = node.Account{Version: 1, Transport: node.TransportRelay, TunnelKey: tunnelKeyPEM(t)}
	h.api.hub.acct = r.mem.access()
	h.api.mu.Lock()
	h.api.webSessions["rig-session"] = time.Now().Add(time.Hour)
	h.api.mu.Unlock()
	h.http.Jar.SetCookies(mustURL(h.ts.URL), []*http.Cookie{{Name: cookieName, Value: "rig-session", Path: "/"}})
	addr := r.listen(t)
	client, _, tok, _ := r.issue(t, map[string]any{"name": "审计用", "scopes": []string{"config", "sessions"}})
	signer, _ := r.join(t, addr, tok)
	conn := r.connect(t, addr, tok, signer)
	if ok, _, err := conn.SendRequest("sessions@webssh", true, ssh.Marshal(struct{ ID, From string }{"", "x"})); err != nil {
		t.Fatalf("sessions: %v %v", ok, err)
	}
	var text string
	eventually(t, "认证日志", func() bool {
		es, _ := logs.Query(0, "", "auth", "")
		var b strings.Builder
		for _, e := range es {
			b.WriteString(e.Msg + "\n")
		}
		text = b.String()
		return strings.Contains(text, "客户端已加入") && strings.Contains(text, "列出了")
	})
	id := client["id"].(string)
	for _, want := range []string{id, "审计用"} {
		if !strings.Contains(text, want) {
			t.Fatalf("认证日志应含 %q:\n%s", want, text)
		}
	}
	for _, secret := range []string{tok.Secret, "wsc1."} {
		if strings.Contains(text, secret) {
			t.Fatal("日志里不能有令牌")
		}
	}
}

func mustURL(s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		panic(err)
	}
	return u
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (r *clientRig) rawGet(t *testing.T, path string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", r.ts.URL+"/api/v1"+path, nil)
	req.Header.Set("Origin", r.ts.URL)
	resp, err := r.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (r *clientRig) relayNodes(t *testing.T) map[string]bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := tunnel.QueryRelay(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, n := range st.Nodes {
		out[n.ID] = true
	}
	return out
}

// Gate 只在有客户端记录时连 Relay；最后一个客户端被吊销后下线。
func TestGateOnlineOnlyWithClients(t *testing.T) {
	r := newClientRig(t, true, false)
	r.api.syncGate()
	gate := r.api.hub.store.Snapshot().GateNode
	time.Sleep(300 * time.Millisecond)
	if r.relayNodes(t)[gate] {
		t.Fatal("没有客户端时 Gate 不该上线")
	}
	client, _, _, _ := r.issue(t, map[string]any{"name": "笔记本", "scopes": []string{"config"}})
	eventually(t, "Gate 上线", func() bool { return r.relayNodes(t)[gate] })
	r.must("DELETE", "/clients/"+client["id"].(string), nil)
	eventually(t, "Gate 下线", func() bool { return !r.relayNodes(t)[gate] })
}

func (m *memAcct) setFailSave(v bool) { m.mu.Lock(); m.failSave = v; m.mu.Unlock() }

// A：吊销时保险库写入失败，节点记入待移除列表，之后重试直到移除，不留受信的孤儿节点。
func TestRevokeVaultSaveFailureKeepsPendingNodeRemoval(t *testing.T) {
	r := newClientRig(t, true, false)
	addr := r.listen(t)
	client, _, tok, _ := r.issue(t, map[string]any{"name": "笔记本"})
	r.join(t, addr, tok)
	id := client["id"].(string)
	nodeID := r.mem.nodes()[0].ID
	r.mem.setFailSave(true)
	r.must("DELETE", "/clients/"+id, nil)
	if _, ok := r.storeClient(id); ok {
		t.Fatal("记录应已删除")
	}
	if p := r.api.hub.store.Snapshot().PendingNodeRemoval; len(p) != 1 || p[0] != nodeID {
		t.Fatalf("应记入待移除: %v", p)
	}
	if len(r.mem.nodes()) != 1 {
		t.Fatal("写入失败时节点还在名单里")
	}
	// 仍写不进去：保留记录。
	r.api.clientCleanup()
	if len(r.api.hub.store.Snapshot().PendingNodeRemoval) != 1 {
		t.Fatal("写入仍失败时应保留待移除记录")
	}
	r.mem.setFailSave(false)
	acc, _ := r.mem.access().load()
	r.api.reconcileClients(acc)
	if len(r.mem.nodes()) != 0 || len(r.api.hub.store.Snapshot().PendingNodeRemoval) != 0 {
		t.Fatalf("恢复后应移除节点: %+v %v", r.mem.nodes(), r.api.hub.store.Snapshot().PendingNodeRemoval)
	}
}

// B：clients.json 写不进去时吊销也要先断开连接，再返回错误。
func TestRevokeFailsClosedWhenStoreWriteFails(t *testing.T) {
	r := newClientRig(t, true, false)
	addr := r.listen(t)
	client, _, tok, _ := r.issue(t, map[string]any{"name": "笔记本", "scopes": []string{"config"}})
	signer, _ := r.join(t, addr, tok)
	conn := r.connect(t, addr, tok, signer)
	// 握手完成后服务端会异步 Touch(LastSeen) 并重写 clients.json；
	// 等它落盘再破坏文件，否则会落在 Remove 与 Mkdir 之间，使 Mkdir 报 file exists。
	cid := client["id"].(string)
	eventually(t, "LastSeen 落盘", func() bool {
		c, ok := r.storeClient(cid)
		return ok && c.LastSeen != nil
	})
	path := r.api.cfg.Path("clients.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil { // 让原子写入的改名失败
		t.Fatal(err)
	}
	status, _ := r.do("DELETE", "/clients/"+client["id"].(string), nil)
	if status/100 == 2 {
		t.Fatalf("写入失败应返回错误: %d", status)
	}
	done := make(chan struct{})
	go func() { _ = conn.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("写入失败时也应断开连接")
	}
}

// C：reconcileClients 用持锁时重新读出的账号写保险库，不覆盖并发登记的节点。
func TestReconcileDoesNotOverwriteConcurrentEnroll(t *testing.T) {
	r := newClientRig(t, true, false)
	addr := r.listen(t)
	_, _, tok1, _ := r.issue(t, map[string]any{"name": "甲"})
	r.mem.setUnlocked(false)
	r.join(t, addr, tok1) // 锁定：待登记
	r.mem.setUnlocked(true)
	stale, _ := r.mem.access().load() // 此刻的账号：还没有任何节点
	_, _, tok2, _ := r.issue(t, map[string]any{"name": "乙"})
	r.join(t, addr, tok2) // 已解锁：登记乙
	if len(r.mem.nodes()) != 1 {
		t.Fatalf("乙应已登记: %+v", r.mem.nodes())
	}
	r.api.reconcileClients(stale)
	names := map[string]bool{}
	for _, n := range r.mem.nodes() {
		names[n.Name] = true
	}
	if len(names) != 2 || !names["甲"] || !names["乙"] {
		t.Fatalf("甲乙都应在名单里: %+v", r.mem.nodes())
	}
}

// D：吊销之后，旧快照上的换发请求不能再签出子令牌。
func TestReissueAfterRevokeFails(t *testing.T) {
	r := newClientRig(t, true, false)
	client, _, tok, _ := r.issue(t, map[string]any{"name": "笔记本", "scopes": []string{"config"}})
	stale, _ := r.storeClient(client["id"].(string))
	r.must("DELETE", "/clients/"+stale.ID, nil)
	if g, err := r.api.reissueSubtoken(stale); err == nil || g != nil {
		t.Fatalf("已吊销的客户端不该换到子令牌: %v %v", g, err)
	}
	if r.subtokenValid(tok.RelayToken) {
		t.Fatal("旧子令牌应已删除")
	}
}

// E/F：直连监听因出错退出后，状态被清掉，下一次同步会重建。
func TestClientListenRebuildsAfterListenerDies(t *testing.T) {
	r := newClientRig(t, true, false)
	_ = r.listen(t)
	r.api.hub.mu.Lock()
	ln := r.api.hub.ln
	r.api.hub.mu.Unlock()
	_ = ln.Close() // 模拟 Accept 出非临时性错误
	eventually(t, "监听状态被清掉", func() bool { return r.api.hub.listenAddr() == "" })
	if err := r.api.syncClientListen(); err != nil {
		t.Fatal(err)
	}
	if got := r.api.hub.listenAddr(); got == "" {
		t.Fatalf("应重建监听: %q", got)
	}
}

// G：定时清理不堆积：上一次还没做完时，新的触发直接返回。
func TestClientCleanupCoalesces(t *testing.T) {
	r := newClientRig(t, true, false)
	r.api.hub.cleanMu.Lock()
	done := make(chan struct{})
	go func() { r.api.clientCleanup(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("清理在上一次未完成时应直接返回")
	}
	r.api.hub.cleanMu.Unlock()
}

// H：Relay 拒绝签发子令牌时回 502 RELAY_UNAVAILABLE，不留记录，应答里没有令牌。
func TestIssueRelayFailureIs502(t *testing.T) {
	r := newClientRig(t, true, false)
	r.down.Store(true)
	out := r.expect("POST", "/clients", map[string]any{"name": "笔记本", "scopes": []string{"config"}}, 502, "RELAY_UNAVAILABLE")
	if strings.Contains(fmt.Sprint(out), r.token) || strings.Contains(fmt.Sprint(out), "wsc1.") {
		t.Fatalf("应答不该含令牌: %v", out)
	}
	if n := len(r.api.hub.store.List()); n != 0 {
		t.Fatalf("失败时不该留下记录: %d", n)
	}
}

// 签发会生成能开本机终端、读写本机文件的令牌：只能在这台机器上做，局域网里有会话也不行。
func TestIssueLocalOnly(t *testing.T) {
	r := newClientRig(t, true, false)
	var lan atomic.Bool
	r.api.fromThisMachine = func(*http.Request) bool { return !lan.Load() }
	lan.Store(true)
	r.expect("POST", "/clients", map[string]any{"name": "笔记本", "scopes": []string{"files", "sessions"}}, 403, "LOCAL_ONLY")
	if n := len(r.api.hub.store.List()); n != 0 {
		t.Fatalf("被拒绝不该留下记录: %d", n)
	}
	// 列表和吊销不受影响。
	r.must("GET", "/clients", nil)
	lan.Store(false)
	c, _, _, _ := r.issue(t, map[string]any{"name": "笔记本"})
	lan.Store(true)
	r.must("GET", "/clients", nil)
	r.must("DELETE", "/clients/"+c["id"].(string), nil)
}

// 命令行经管理接口来的请求算本机，局域网地址的浏览器请求不算。
func TestIssueLocalOnlyDefaultPredicate(t *testing.T) {
	r := newClientRig(t, true, false)
	cli := httptest.NewRequest("POST", "/api/v1/clients", nil)
	cli = cli.WithContext(context.WithValue(cli.Context(), adminKey{}, true))
	cli.RemoteAddr = adminRemote
	lan := httptest.NewRequest("POST", "/api/v1/clients", nil)
	lan.RemoteAddr = "192.168.1.20:5555"
	if !r.api.fromThisMachine(cli) || r.api.fromThisMachine(lan) {
		t.Fatal("命令行应算本机，局域网地址不算")
	}
}

func TestMemoryAccountHelpers(t *testing.T) {
	h := newHarness(t)
	a, b := h.api.OpenTestSession(), h.api.OpenTestSession()
	if a.Value == b.Value || len(a.Value) < 32 {
		t.Fatalf("测试会话的令牌应是随机的: %q %q", a.Value, b.Value)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("没有客户端入口时 UseMemoryAccount 应当报错而不是悄悄忽略")
		}
	}()
	(&Server{}).UseMemoryAccount(MemoryAccount{})
}
