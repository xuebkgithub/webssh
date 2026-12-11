package clientcfg

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func fullPayload() SyncPayload {
	var p SyncPayload
	p.Revision = "rev1"
	p.Relay.URL = "wss://relay.example.com"
	p.Relay.Pin = ""
	p.Relay.Headers = map[string]string{"CF-Access-Client-Id": "x"}
	p.Relay.Gate = "gate-1"
	p.Relay.Token = "wsr1.secret-subtoken"
	p.Relay.TokenID = "sub-1"
	p.Relay.Expires = "2030-01-02T03:04:05Z"
	p.Update.URL = "https://github.com/xuebkgithub/webssh"
	p.Update.Mirrors = []string{"https://gh-proxy.com"}
	p.Update.Proxy = "http://u:pw123@proxy.example.com:8080"
	p.Node = &SyncNode{ID: "n-abc", TunnelPub: "ssh-ed25519 AAAA", Enrolled: true}
	return p
}

func TestApplyMirrorsAgent(t *testing.T) {
	c := New()
	c.Agent = "agent.example.com:7788"
	c.Node.Deny = []string{"10.0.0.0/8"}
	if rej := c.Apply(fullPayload()); len(rej) != 0 {
		t.Fatalf("rejected: %v", rej)
	}
	if c.Relay.URL != "wss://relay.example.com" || c.Relay.Headers["CF-Access-Client-Id"] != "x" || c.GateNode != "gate-1" {
		t.Fatalf("relay: %+v", c.Relay)
	}
	if c.Relay.Token != "wsr1.secret-subtoken" || c.Relay.TokenID != "sub-1" || c.Relay.Expires.IsZero() {
		t.Fatalf("token: %+v", c.Relay)
	}
	if c.Update.URL != "https://github.com/xuebkgithub/webssh" || !reflect.DeepEqual(c.Update.Mirrors, []string{"https://gh-proxy.com/"}) ||
		c.Update.Proxy != "http://u:pw123@proxy.example.com:8080" {
		t.Fatalf("update: %+v", c.Update)
	}
	if c.Node.ID != "n-abc" || c.Node.TunnelPub != "ssh-ed25519 AAAA" || !c.Node.Enrolled {
		t.Fatalf("node: %+v", c.Node)
	}
	if c.Agent != "agent.example.com:7788" || !reflect.DeepEqual(c.Node.Deny, []string{"10.0.0.0/8"}) {
		t.Fatalf("agent/deny changed: %q %v", c.Agent, c.Node.Deny)
	}
	if c.Revision != "rev1" || c.LastSync.IsZero() || c.LastSyncErr != "" {
		t.Fatalf("meta: %q %v %q", c.Revision, c.LastSync, c.LastSyncErr)
	}
}

func TestApplyRejectsWS(t *testing.T) {
	c := New()
	c.Relay.URL = "wss://old.example.com"
	p := fullPayload()
	p.Relay.URL = "ws://evil.example.com"
	rej := c.Apply(p)
	if len(rej) != 1 || !strings.Contains(rej[0], "relay.url") {
		t.Fatalf("rejected: %v", rej)
	}
	if c.Relay.URL != "wss://old.example.com" {
		t.Fatalf("url changed: %s", c.Relay.URL)
	}
	if c.Update.URL == "" || c.Node.ID != "n-abc" || c.Relay.Token == "" {
		t.Fatalf("other items not applied: %+v", c)
	}
	if c.Revision != "" || c.LastSyncErr == "" {
		t.Fatalf("revision must not advance on rejection: %q %q", c.Revision, c.LastSyncErr)
	}
}

func TestApplyBadProxyKept(t *testing.T) {
	c := New()
	c.Update.Proxy = "socks5://old.example.com:1080"
	p := fullPayload()
	p.Update.Proxy = "ftp://bad"
	rej := c.Apply(p)
	if len(rej) != 1 || !strings.Contains(rej[0], "update.proxy") {
		t.Fatalf("rejected: %v", rej)
	}
	if c.Update.Proxy != "socks5://old.example.com:1080" {
		t.Fatalf("proxy: %s", c.Update.Proxy)
	}
	if c.Relay.URL == "" {
		t.Fatal("relay not applied")
	}
}

func TestApplyEmptyClears(t *testing.T) {
	c := New()
	c.Apply(fullPayload())
	p := fullPayload()
	p.Revision = "rev2"
	p.Update.URL, p.Update.Mirrors, p.Update.Proxy = "", nil, ""
	p.Relay.Token = ""
	if rej := c.Apply(p); len(rej) != 0 {
		t.Fatalf("rejected: %v", rej)
	}
	if c.Update.Proxy != "" || c.Update.URL != "" || len(c.Update.Mirrors) != 0 {
		t.Fatalf("not cleared: %+v", c.Update)
	}
	if c.Relay.Token != "wsr1.secret-subtoken" {
		t.Fatal("empty token in payload must keep the stored one")
	}
}

func TestApplySyncOffOnlyAccess(t *testing.T) {
	c := New()
	c.Sync = false
	c.Update.Proxy = "http://mine:8080"
	c.Relay.URL = "wss://mine.example.com"
	c.Apply(fullPayload())
	if c.Update.Proxy != "http://mine:8080" || c.Relay.URL != "wss://mine.example.com" || c.Update.URL != "" {
		t.Fatalf("settings touched: %+v %+v", c.Relay, c.Update)
	}
	if c.Relay.Token == "" || c.Node.ID != "n-abc" {
		t.Fatalf("access items not applied: %+v", c)
	}
}

func TestSetBlockedWhileSync(t *testing.T) {
	c := New()
	for _, k := range []string{"relay-url", "relay-pin", "update-url", "update-mirrors", "update-proxy"} {
		err := c.Set(k, "wss://x.example.com")
		if err == nil || !strings.Contains(err.Error(), "config set sync off") {
			t.Fatalf("%s: %v", k, err)
		}
	}
	if err := c.Set("agent", "a:1"); err != nil || c.Agent != "a:1" {
		t.Fatalf("agent: %v", err)
	}
	if err := c.Set("exit-deny", "10.0.0.0/8, 192.168.0.0/16"); err != nil || len(c.Node.Deny) != 2 {
		t.Fatalf("deny: %v %v", err, c.Node.Deny)
	}
	if err := c.Set("exit-deny", "nonsense"); err == nil {
		t.Fatal("bad CIDR accepted")
	}
	if err := c.Set("sync", "off"); err != nil || c.Sync {
		t.Fatalf("sync: %v", err)
	}
	if err := c.Set("update-proxy", "socks5://p:1"); err != nil || c.Update.Proxy != "socks5://p:1" {
		t.Fatalf("proxy: %v", err)
	}
	if err := c.Set("update-mirrors", "https://a.example.com,https://b.example.com/"); err != nil || len(c.Update.Mirrors) != 2 {
		t.Fatalf("mirrors: %v %v", err, c.Update.Mirrors)
	}
	if err := c.Set("bogus", "x"); err == nil {
		t.Fatal("unknown key accepted")
	}
}

func TestSetRelayURLRequiresWSS(t *testing.T) {
	c := New()
	c.Sync = false
	for _, v := range []string{"ws://r.example.com", "https://r.example.com", "r.example.com", ""} {
		if err := c.Set("relay-url", v); err == nil {
			t.Fatalf("%q accepted", v)
		}
	}
	if err := c.Set("relay-url", "wss://r.example.com"); err != nil || c.Relay.URL != "wss://r.example.com" {
		t.Fatalf("%v", err)
	}
}

func TestGetMasksSecrets(t *testing.T) {
	c := New()
	c.Apply(fullPayload())
	m := c.Get()
	var all strings.Builder
	for k, v := range m {
		all.WriteString(k + "=" + v + "\n")
	}
	s := all.String()
	for _, bad := range []string{"wsr1.secret-subtoken", "pw123", "CF-Access-Client-Id=x"} {
		if strings.Contains(s, bad) {
			t.Fatalf("leaked %q in:\n%s", bad, s)
		}
	}
	if m["relay.token"] != "已设置" || !strings.Contains(m["update.proxy"], "已设置") || !strings.Contains(m["update.proxy"], "proxy.example.com") {
		t.Fatalf("masking: %v", m)
	}
}

func TestFilesMode0600(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	c := New()
	c.Apply(fullPayload())
	if err := c.Save(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := NewIdentity(dir); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"client.json", "identity.key"} {
		st, err := os.Stat(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v", n, st.Mode())
		}
	}
	got, err := Load(dir)
	if err != nil || got.Relay.Token != c.Relay.Token || got.Node.ID != "n-abc" || !got.Sync {
		t.Fatalf("load: %v %+v", err, got)
	}
	a, err := LoadIdentity(dir)
	if err != nil || a == nil {
		t.Fatal(err)
	}
}

func TestLoadMissingDefaults(t *testing.T) {
	c, err := Load(t.TempDir())
	if err != nil || !c.Sync {
		t.Fatalf("%v %+v", err, c)
	}
}

func TestApplyIgnoresUnknownFields(t *testing.T) {
	var p SyncPayload
	raw := `{"revision":"r","relay":{"url":"wss://r.example.com","gate":"g","hosts":["x"],"tunnelKey":"SECRETKEY"},
	 "hosts":[{"name":"h"}],"tunnelKey":"SECRETKEY2","update":{"url":"","mirrors":[],"proxy":"","vault":"V"},
	 "node":{"id":"n-1","tunnelPub":"pub","enrolled":false,"tunnelKey":"SECRETKEY3"}}`
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	c := New()
	c.Apply(p)
	dir := t.TempDir()
	if err := c.Save(dir); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "client.json"))
	for _, bad := range []string{"hosts", "tunnelKey", "SECRETKEY", "vault"} {
		if strings.Contains(string(b), bad) {
			t.Fatalf("client.json contains %q:\n%s", bad, b)
		}
	}
}

func TestConversions(t *testing.T) {
	c := New()
	c.Apply(fullPayload())
	rc := c.RelayConfig()
	if rc.URL != c.Relay.URL || rc.Token != c.Relay.Token || rc.Headers["CF-Access-Client-Id"] != "x" {
		t.Fatalf("%+v", rc)
	}
	n := c.UpdateNet()
	if n.Proxy != c.Update.Proxy || len(n.Mirrors) != 1 {
		t.Fatalf("%+v", n)
	}
}
