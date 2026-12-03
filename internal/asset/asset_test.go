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
