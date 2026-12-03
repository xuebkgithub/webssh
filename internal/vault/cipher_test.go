package vault

import (
	"encoding/json"
	"testing"
)

func mustEnc(t *testing.T, k SymmetricKey, s string) string {
	t.Helper()
	out, err := k.EncryptString(s)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// 条目带独立密钥时：先用用户密钥解出条目密钥，再解字段；修改时继续用条目密钥。
func TestItemWithOwnKey(t *testing.T) {
	userKey, _ := GenerateSymmetricKey()
	itemKey, _ := GenerateSymmetricKey()
	wrapped, _ := userKey.Encrypt(itemKey.Bytes())
	raw, _ := json.Marshal(map[string]any{
		"id": "c1", "type": 1, "key": wrapped, "revisionDate": "2026-01-01T00:00:00Z",
		"name": mustEnc(t, itemKey, "主机"),
		"login": map[string]any{
			"username": mustEnc(t, itemKey, "root"), "password": mustEnc(t, itemKey, "pw"),
			"totp": "KEEP-ME", "fido2Credentials": []any{map[string]any{"x": 1}},
			"uris": []any{map[string]any{"uri": mustEnc(t, itemKey, "ssh://h:22"), "match": 3, "uriChecksum": "CHK"}},
		},
		"fields":          []any{map[string]any{"type": 1, "name": mustEnc(t, itemKey, "private_key"), "value": mustEnc(t, itemKey, "KEY")}},
		"passwordHistory": []any{map[string]any{"password": "old", "lastUsedDate": "2025-01-01T00:00:00Z"}},
	})
	it := decryptItem(userKey, raw)
	if it.Unreadable != "" || it.Name != "主机" || it.Username != "root" || it.URIs[0] != "ssh://h:22" {
		t.Fatalf("解密不对: %+v", it)
	}
	if v, _ := it.Field("private_key"); v != "KEY" {
		t.Fatal("字段不对")
	}

	old := copyItem(&it)
	it.SetField("host_key", "ssh-ed25519 AAAA", FieldText)
	it.Password = "new"
	req, err := buildCipherRequest(it.key, it.raw, &old, it)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(req)
	var out struct {
		Key                   string
		LastKnownRevisionDate string
		PasswordHistory       []any
		Login                 struct {
			Password         string
			Totp             string
			Fido2Credentials []any
			URIs             []struct {
				URI, URIChecksum string
				Match            int
			}
		}
		Fields []struct{ Name, Value string }
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.Key != wrapped || out.LastKnownRevisionDate != "2026-01-01T00:00:00Z" || len(out.PasswordHistory) != 1 {
		t.Fatal("条目密钥、修订时间或密码历史没有带回")
	}
	if out.Login.Totp != "KEEP-ME" || len(out.Login.Fido2Credentials) != 1 {
		t.Fatal("login 里不认识的内容应原样保留")
	}
	if len(out.Login.URIs) != 1 || out.Login.URIs[0].Match != 3 || out.Login.URIs[0].URIChecksum != "CHK" {
		t.Fatal("没改的地址应原样保留")
	}
	if pw, err := itemKey.DecryptString(out.Login.Password); err != nil || pw != "new" {
		t.Fatal("新值应使用条目密钥加密")
	}
	if len(out.Fields) != 2 {
		t.Fatal("字段数量不对")
	}
	if name, _ := itemKey.DecryptString(out.Fields[1].Name); name != "host_key" {
		t.Fatal("新字段应使用条目密钥加密")
	}
}

// 任何一个字段解不开，整条标记为无法读取，不返回部分明文。
func TestItemUnreadable(t *testing.T) {
	userKey, _ := GenerateSymmetricKey()
	other, _ := GenerateSymmetricKey()
	cases := map[string]map[string]any{
		"密文校验失败":    {"id": "a", "type": 1, "name": mustEnc(t, userKey, "ok"), "notes": mustEnc(t, other, "x")},
		"不支持的加密格式":  {"id": "b", "type": 1, "name": "7.abcdef"},
		"组织条目，暂不支持": {"id": "c", "type": 1, "organizationId": "org", "name": mustEnc(t, userKey, "ok")},
	}
	for want, c := range cases {
		raw, _ := json.Marshal(c)
		it := decryptItem(userKey, raw)
		if it.Unreadable != want || it.Name != "" {
			t.Errorf("期望 %q，得到 %q（name=%q）", want, it.Unreadable, it.Name)
		}
	}
}
