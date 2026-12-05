package asset

import (
	"testing"

	"github.com/xuebkgithub/webssh/internal/vault"
)

func TestParseURI(t *testing.T) {
	cases := []struct {
		in   string
		host string
		port int
		ok   bool
	}{
		{"ssh://10.0.0.1:2222", "10.0.0.1", 2222, true},
		{"ssh://example.com", "example.com", 22, true},
		{"ssh://[fe80::1]:22", "fe80::1", 22, true},
		{"ssh://user@host:22", "host", 22, true},
		{"https://example.com", "", 0, false},
		{"ssh://host:0", "", 0, false},
		{"ssh://host:99999", "", 0, false},
		{"host:22", "", 0, false},
	}
	for _, c := range cases {
		h, p, ok := ParseURI(c.in)
		if h != c.host || p != c.port || ok != c.ok {
			t.Errorf("%q => %q %d %v", c.in, h, p, ok)
		}
	}
	if FormatURI("fe80::1", 22) != "ssh://[fe80::1]:22" {
		t.Error("IPv6 地址应加方括号")
	}
}

func TestRoundTripKeepsForeignContent(t *testing.T) {
	it := vault.Item{Type: vault.CipherLogin, Name: "old", URIs: []string{"ssh://a:22", "https://keep.example"}}
	it.SetField("custom", "keep", vault.FieldText)
	it.SetField(FieldHostKey, "ssh-ed25519 AAAA", vault.FieldText)
	it.SetField(FieldPassphrase, "to-be-removed", vault.FieldHidden)

	a, ok := FromItem(it)
	if !ok || a.Host != "a" || a.Route != RouteAuto || a.HostKey != "ssh-ed25519 AAAA" {
		t.Fatalf("%+v", a)
	}
	a.Name, a.Host, a.Port, a.Username, a.Password = "new", "b", 2200, "root", "pw"
	a.Passphrase = ""
	a.PrivateKey = "KEY"
	if err := a.Validate(); err != nil {
		t.Fatal(err)
	}
	a.Apply(&it)

	if it.URIs[0] != "ssh://b:2200" || it.URIs[1] != "https://keep.example" {
		t.Fatalf("地址不对: %v", it.URIs)
	}
	if v, _ := it.Field("custom"); v != "keep" {
		t.Fatal("不认识的自定义字段应保留")
	}
	if _, ok := it.Field(FieldPassphrase); ok {
		t.Fatal("清空的字段应删除")
	}
	b, _ := FromItem(it)
	if b.Name != "new" || b.Port != 2200 || !b.HasPrivateKey || !b.HasPassword || b.HasPassphrase {
		t.Fatalf("%+v", b)
	}
}

func TestNotAnAsset(t *testing.T) {
	for _, it := range []vault.Item{
		{Type: vault.CipherSecureNote, URIs: []string{"ssh://a"}},
		{Type: vault.CipherLogin, URIs: []string{"https://a"}},
		{Type: vault.CipherLogin},
		{Type: vault.CipherLogin, URIs: []string{"ssh://a"}, Unreadable: "x"},
	} {
		if _, ok := FromItem(it); ok {
			t.Errorf("不应视为资产: %+v", it)
		}
	}
}

func TestValidate(t *testing.T) {
	ok := Asset{Name: "n", Host: "h", Port: 22, Username: "u", Route: RouteAuto}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, mut := range []func(*Asset){
		func(a *Asset) { a.Name = " " },
		func(a *Asset) { a.Host = "a b" },
		func(a *Asset) { a.Port = 0 },
		func(a *Asset) { a.Username = "" },
		func(a *Asset) { a.Route = "x" },
	} {
		a := ok
		mut(&a)
		if a.Validate() == nil {
			t.Errorf("应无效: %+v", a)
		}
	}
}

func TestForwardRoundTrip(t *testing.T) {
	cases := []Asset{
		{Name: "数据库", Kind: KindTCP, Host: "10.0.0.5", Port: 5432, ExitNode: "n-aaaaaaaaaaaa", ListenPort: 15432,
			Listen: map[string]ListenNode{"n-bbbbbbbbbbbb": {Auto: true, Port: 25432, LAN: true}, "n-cccccccccccc": {}}},
		{Name: "路由器后台", Kind: KindTCP, Host: "router.lan", Port: 80, ExitNode: "n-aaaaaaaaaaaa", Web: "http"},
		{Name: "内网 DNS", Kind: KindUDP, Host: "10.0.0.1", Port: 53, ExitNode: "n-aaaaaaaaaaaa"},
		{Name: "整个内网", Kind: KindSOCKS5, ExitNode: "n-aaaaaaaaaaaa", Username: "u", Password: "p",
			Listen: map[string]ListenNode{"n-bbbbbbbbbbbb": {LAN: true}}},
	}
	for _, want := range cases {
		if err := want.Validate(); err != nil {
			t.Fatalf("%s: %v", want.Name, err)
		}
		var it vault.Item
		want.Apply(&it)
		got, ok := FromItem(it)
		if !ok || !got.IsForward() {
			t.Fatalf("%s: 存进去读不出来（URI %v）", want.Name, it.URIs)
		}
		if got.Kind != want.Kind || got.Host != want.Host || got.Port != want.Port || got.ExitNode != want.ExitNode ||
			got.ListenPort != want.ListenPort || got.Web != want.Web || got.Username != want.Username || got.Password != want.Password ||
			len(got.Listen) != len(want.Listen) {
			t.Fatalf("%s: 往返不一致\n got %+v\nwant %+v", want.Name, got, want)
		}
		for id, n := range want.Listen {
			if got.Listen[id] != n {
				t.Fatalf("%s: 监听节点 %s 往返不一致: %+v", want.Name, id, got.Listen[id])
			}
		}
		// SSH 资产专用的字段不出现在转发条目里。
		if _, ok := it.Field(FieldRoute); ok {
			t.Fatalf("%s: 转发条目里不该有 route", want.Name)
		}
	}
}

func TestForwardDefaultsAndValidation(t *testing.T) {
	for _, c := range []struct {
		a    Asset
		port int
	}{
		{Asset{Kind: KindTCP, Port: 5432}, 5432},
		{Asset{Kind: KindTCP, Port: 80}, 10080},
		{Asset{Kind: KindTCP, Port: 80, ListenPort: 8080}, 8080},
		{Asset{Kind: KindSOCKS5}, 1080},
	} {
		if got := c.a.DefaultListenPort(); got != c.port {
			t.Errorf("%+v 的默认端口是 %d，期望 %d", c.a, got, c.port)
		}
	}
	ok := Asset{Name: "x", Kind: KindTCP, Host: "h", Port: 1, ExitNode: "n-1"}
	bad := map[string]func(a *Asset){
		"没有出口节点":            func(a *Asset) { a.ExitNode = "" },
		"没有目标":              func(a *Asset) { a.Host = "" },
		"端口越界":              func(a *Asset) { a.Port = 70000 },
		"不认识的类型":            func(a *Asset) { a.Kind = "icmp" },
		"UDP 不能标成网页":        func(a *Asset) { a.Kind, a.Web = KindUDP, "http" },
		"web 取值不对":          func(a *Asset) { a.Web = "ftp" },
		"监听节点的端口越界":         func(a *Asset) { a.Listen = map[string]ListenNode{"n-2": {Port: -1}} },
		"SOCKS5 只填了用户名":     func(a *Asset) { a.Kind, a.Username = KindSOCKS5, "u" },
		"没有密码的 SOCKS5 开局域网": func(a *Asset) { a.Kind, a.Listen = KindSOCKS5, map[string]ListenNode{"n-2": {LAN: true}} },
	}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range bad {
		a := ok
		mut(&a)
		if a.Validate() == nil {
			t.Errorf("%s：应该被拒绝", name)
		}
	}
	// SSH 资产不受影响：ssh:// 仍然是主机，别的协议头不是资产。
	if a, ok := FromItem(vault.Item{Type: vault.CipherLogin, URIs: []string{"ssh://h:22"}}); !ok || a.IsForward() {
		t.Fatal("ssh:// 应该还是 SSH 主机")
	}
	for _, uri := range []string{"https://example.com", "tcp://host", "udp://host:0", "ftp://h:21"} {
		if _, ok := FromItem(vault.Item{Type: vault.CipherLogin, URIs: []string{uri}}); ok {
			t.Errorf("%s 不该被当成资产", uri)
		}
	}
}
