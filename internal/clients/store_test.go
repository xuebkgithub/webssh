package clients

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func newKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func open(t *testing.T) (*Store, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "clients.json")
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	return s, p
}

func TestIssueStoresHashOnly(t *testing.T) {
	s, p := open(t)
	c, secret, err := s.Issue("laptop", nil, 0)
	if err != nil || secret == "" {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c.ID, "c-") || c.State != "pending" || c.NodeID == "" {
		t.Fatalf("%+v", c)
	}
	if strings.Join(c.Scopes, ",") != "node,config" {
		t.Fatalf("默认范围: %v", c.Scopes)
	}
	st, err := os.Stat(p)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("权限 %v %v", st, err)
	}
	b, _ := os.ReadFile(p)
	if strings.Contains(string(b), secret) {
		t.Fatal("文件含 secret 明文")
	}
	if !strings.Contains(string(b), c.SecretHash) || c.SecretHash == "" {
		t.Fatal("应存哈希")
	}
}

func TestJoinOnce(t *testing.T) {
	s, _ := open(t)
	c, secret, _ := s.Issue("a", []string{"node"}, 0)
	if !s.CheckJoin(c.ID, secret) || s.CheckJoin(c.ID, secret+"x") || s.CheckJoin("c-none", secret) {
		t.Fatal("CheckJoin 判断错")
	}
	k := newKey(t)
	got, err := s.Bind(c.ID, k, "host", "v1")
	if err != nil || got.State != "active" || got.SecretHash != "" || got.Host != "host" {
		t.Fatalf("%+v %v", got, err)
	}
	if s.CheckJoin(c.ID, secret) {
		t.Fatal("Bind 后应失效")
	}
	if _, err := s.Bind(c.ID, k, "h", "v"); err == nil {
		t.Fatal("重复 Bind 应报错")
	}
	if g, ok := s.ByKey(k); !ok || g.ID != c.ID {
		t.Fatal("ByKey 找不到")
	}
	if _, ok := s.ByKey(newKey(t)); ok {
		t.Fatal("陌生密钥不应命中")
	}
}

func TestJoinExpires(t *testing.T) {
	s, _ := open(t)
	c, secret, _ := s.Issue("a", nil, 0)
	s.now = func() time.Time { return time.Now().Add(24*time.Hour + time.Minute) }
	if s.CheckJoin(c.ID, secret) {
		t.Fatal("24h 后应失效")
	}
	if _, err := s.Bind(c.ID, newKey(t), "h", "v"); err == nil {
		t.Fatal("过期后 Bind 应报错")
	}
}

func TestByKeyExpiredClient(t *testing.T) {
	s, _ := open(t)
	c, _, _ := s.Issue("a", nil, 2)
	k := newKey(t)
	if _, err := s.Bind(c.ID, k, "h", "v"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.ByKey(k); !ok || len(s.Expired()) != 0 {
		t.Fatal("未过期应可用")
	}
	s.now = func() time.Time { return time.Now().Add(3 * 24 * time.Hour) }
	if _, ok := s.ByKey(k); ok {
		t.Fatal("过期应不可用")
	}
	if e := s.Expired(); len(e) != 1 || e[0].ID != c.ID {
		t.Fatalf("Expired: %v", e)
	}
}

func TestGateIdentityStable(t *testing.T) {
	s, p := open(t)
	fp := ssh.FingerprintSHA256(s.GateSigner().PublicKey())
	node := s.Snapshot().GateNode
	if !strings.HasPrefix(node, "g-") || len(node) != 14 {
		t.Fatalf("GateNode %q", node)
	}
	s2, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if ssh.FingerprintSHA256(s2.GateSigner().PublicKey()) != fp || s2.Snapshot().GateNode != node {
		t.Fatal("重开后身份变了")
	}
}

func TestBadScope(t *testing.T) {
	s, _ := open(t)
	for _, sc := range [][]string{{"admin"}, {"node", "node"}, {""}} {
		if _, _, err := s.Issue("a", sc, 0); err == nil {
			t.Fatalf("范围 %v 应报错", sc)
		}
	}
	for _, n := range []string{"", strings.Repeat("x", 65)} {
		if _, _, err := s.Issue(n, nil, 0); err == nil {
			t.Fatalf("名称长度 %d 应报错", len(n))
		}
	}
}

func TestRemoveAndRelayState(t *testing.T) {
	s, p := open(t)
	c, _, _ := s.Issue("a", nil, 0)
	if err := s.SetRelaySub(c.ID, "sub1"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkNode(c.ID, true, false); err != nil {
		t.Fatal(err)
	}
	s.AddPendingRevoke("sub1")
	s.AddPendingRevoke("sub1")
	if got := s.Snapshot().PendingRelayRevoke; len(got) != 1 {
		t.Fatalf("%v", got)
	}
	if err := s.SetAccount(&RelayCache{URL: "wss://x"}, "pub", "relay"); err != nil {
		t.Fatal(err)
	}
	s2, _ := Open(p)
	if r := s2.Snapshot(); r.Relay == nil || r.Relay.URL != "wss://x" || r.Transport != "relay" || r.TunnelPub != "pub" {
		t.Fatalf("%+v", r)
	}
	got, err := s.Remove(c.ID)
	if err != nil || got.RelaySubID != "sub1" || !got.NodePending || len(s.List()) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := s.Remove(c.ID); err == nil {
		t.Fatal("再删应报错")
	}
	s.DonePendingRevoke("sub1")
	if len(s.Snapshot().PendingRelayRevoke) != 0 {
		t.Fatal("应清掉")
	}
	s.Touch("nope")
}
