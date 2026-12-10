package relaypin

import (
	"crypto/ed25519"
	"strings"
	"testing"
)

// 指纹是 SubjectPublicKeyInfo 的 SHA-256，写作 SHA256: 加不带填充的 base64。
// 期望值是用 Python 对 SPKI 的 DER 字节独立算出来的，不是用被测代码算的。
func TestOfPublicKey(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	got, err := OfPublicKey(ed25519.PublicKey(key))
	if err != nil {
		t.Fatal(err)
	}
	const want = "SHA256:lAhFeu/Qcc7BJ8H5hTmTCGGtG6lMlA25dclywJ/Gi2g"
	if got != want {
		t.Fatalf("指纹 %q，应是 %q", got, want)
	}
	if !Valid(got) {
		t.Fatalf("自己算出来的指纹应当合格: %q", got)
	}
}

func TestValid(t *testing.T) {
	good := "SHA256:lAhFeu/Qcc7BJ8H5hTmTCGGtG6lMlA25dclywJ/Gi2g"
	for _, s := range []string{good, "SHA256:" + strings.Repeat("A", 43), "SHA256:" + strings.Repeat("+", 42) + "A"} {
		if !Valid(s) {
			t.Errorf("应当合格: %q", s)
		}
	}
	for _, s := range []string{
		"",
		"SHA256:",
		"sha256:lAhFeu/Qcc7BJ8H5hTmTCGGtG6lMlA25dclywJ/Gi2g",  // 前缀大小写不对
		"lAhFeu/Qcc7BJ8H5hTmTCGGtG6lMlA25dclywJ/Gi2g",         // 没有前缀
		"SHA256:lAhFeu/Qcc7BJ8H5hTmTCGGtG6lMlA25dclywJ/Gi2g=", // 带填充
		"SHA256:lAhFeu/Qcc7BJ8H5hTmTCGGtG6lMlA25dclywJ/Gi2",   // 42 个字符
		"SHA256:lAhFeu/Qcc7BJ8H5hTmTCGGtG6lMlA25dclywJ/Gi2gg", // 44 个字符
		"SHA256:lAhFeu_Qcc7BJ8H5hTmTCGGtG6lMlA25dclywJ-Gi2g",  // URL 安全的字母表
		"SHA256:lAhFeu/Qcc7BJ8H5hTmTCGGtG6lMlA25dclywJ/Gi2h",  // 最后一个字符的低位不是 0，解不回 32 字节
		" SHA256:lAhFeu/Qcc7BJ8H5hTmTCGGtG6lMlA25dclywJ/Gi2g",
		"MD5:00:11:22",
	} {
		if Valid(s) {
			t.Errorf("应当不合格: %q", s)
		}
	}
}
