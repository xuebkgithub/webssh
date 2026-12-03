package vault

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

// 这里只做自洽检查；与真实服务器和官方客户端的一致性由集成测试和阶段 0 验证覆盖。
func TestDeriveAndHashDeterministic(t *testing.T) {
	p := KDFParams{Type: KDFPBKDF2, Iterations: 5000}
	a, err := DeriveMasterKey("password", " User@Example.com ", p)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := DeriveMasterKey("password", "user@example.com", p)
	if string(a) != string(b) || len(a) != 32 {
		t.Fatal("盐应先转小写并去空白，输出 32 字节")
	}
	h1, _ := MasterPasswordHash(a, "password")
	h2, _ := MasterPasswordHash(a, "password2")
	if h1 == h2 {
		t.Fatal("不同主密码的哈希不应相同")
	}
	if raw, err := base64.StdEncoding.DecodeString(h1); err != nil || len(raw) != 32 {
		t.Fatal("哈希应为 32 字节的 base64")
	}
}

func TestArgon2id(t *testing.T) {
	p := KDFParams{Type: KDFArgon2id, Iterations: 3, Memory: 16, Parallelism: 2}
	k, err := DeriveMasterKey("password", "user@example.com", p)
	if err != nil || len(k) != 32 {
		t.Fatalf("argon2id: %v", err)
	}
}

func TestKDFValidate(t *testing.T) {
	bad := []KDFParams{
		{Type: KDFPBKDF2, Iterations: 1},
		{Type: KDFArgon2id, Iterations: 3, Memory: 1, Parallelism: 1},
		{Type: 7, Iterations: 100000},
	}
	for _, p := range bad {
		if err := p.Validate(); !errors.Is(err, ErrUnsupportedKDF) {
			t.Errorf("%+v 应被拒绝", p)
		}
	}
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	k, err := GenerateSymmetricKey()
	if err != nil {
		t.Fatal(err)
	}
	for _, plain := range []string{"", "a", "0123456789abcdef", "中文 ssh://host:22", strings.Repeat("x", 5000)} {
		s, err := k.EncryptString(plain)
		if err != nil {
			t.Fatal(err)
		}
		got, err := k.DecryptString(s)
		if err != nil || got != plain {
			t.Fatalf("往返失败 %q: %v", plain, err)
		}
	}
}

func TestDecryptRejectsTamperingAndWrongKey(t *testing.T) {
	k, _ := GenerateSymmetricKey()
	other, _ := GenerateSymmetricKey()
	s, _ := k.EncryptString("secret")
	if _, err := other.Decrypt(s); !errors.Is(err, ErrMACMismatch) {
		t.Fatalf("错误密钥应校验失败，得到 %v", err)
	}
	parts := strings.Split(strings.TrimPrefix(s, "2."), "|")
	ct, _ := base64.StdEncoding.DecodeString(parts[1])
	ct[0] ^= 1
	tampered := "2." + parts[0] + "|" + base64.StdEncoding.EncodeToString(ct) + "|" + parts[2]
	if _, err := k.Decrypt(tampered); !errors.Is(err, ErrMACMismatch) {
		t.Fatalf("被改动的密文应校验失败，得到 %v", err)
	}
}

func TestUnsupportedEncTypes(t *testing.T) {
	for _, s := range []string{"0.aaaa|bbbb", "7.abc", "4.abc", "noprefix", "x.y|z|w"} {
		if _, err := ParseEncString(s); !errors.Is(err, ErrUnsupportedEncType) {
			t.Errorf("%q 应返回 ErrUnsupportedEncType，得到 %v", s, err)
		}
	}
}

func TestUnwrapUserKeyWrongPassword(t *testing.T) {
	p := KDFParams{Type: KDFPBKDF2, Iterations: 5000}
	mk, _ := DeriveMasterKey("right", "u@e.com", p)
	st, _ := StretchMasterKey(mk)
	uk, _ := GenerateSymmetricKey()
	protected, _ := st.Encrypt(uk.Bytes())
	got, err := unwrapUserKey(mk, protected)
	if err != nil || string(got.Bytes()) != string(uk.Bytes()) {
		t.Fatalf("正确主密码应解开: %v", err)
	}
	wrong, _ := DeriveMasterKey("wrong", "u@e.com", p)
	if _, err := unwrapUserKey(wrong, protected); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("错误主密码应被拒绝，得到 %v", err)
	}
}
