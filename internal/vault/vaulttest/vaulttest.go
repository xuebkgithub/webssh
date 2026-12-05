// Package vaulttest 提供依赖本机临时 Vaultwarden 容器的测试辅助函数。
package vaulttest

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/vault"
)

// DevEnv 读取环境变量，没有则从向上查找到的 dev.env 里取。
func DevEnv(key string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	dir, _ := os.Getwd()
	for i := 0; i < 6; i++ {
		if f, err := os.Open(filepath.Join(dir, "dev.env")); err == nil {
			defer f.Close()
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
				if ok && k == key {
					return strings.Trim(v, `"'`)
				}
			}
			return ""
		}
		dir = filepath.Dir(dir)
	}
	return ""
}

// IntegrationEnv 是打开集成测试的环境变量。要连 Vaultwarden 的测试默认不跑：它们占了
// 全部测试时间的九成以上（几分钟），并且依赖本机的容器。设成 1 才跑，make test-all 会设。
const IntegrationEnv = "WEBSSH_INTEGRATION"

// RequireIntegration 在没有打开集成测试时跳过当前测试。
func RequireIntegration(t *testing.T) {
	t.Helper()
	if v := os.Getenv(IntegrationEnv); v == "" || v == "0" {
		t.Skip("集成测试默认不跑；要跑设 " + IntegrationEnv + "=1，或用 make test-all")
	}
}

// LocalServer 返回本机测试 Vaultwarden 的地址；集成测试没有打开或它不可用时跳过当前测试。
func LocalServer(t *testing.T) string {
	t.Helper()
	RequireIntegration(t)
	base := strings.TrimRight(DevEnv("WEBSSH_LOCAL_VW_URL"), "/")
	if base == "" {
		t.Skip("未设置 WEBSSH_LOCAL_VW_URL")
	}
	c := http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get(base + "/alive")
	if err != nil {
		t.Skipf("本地 Vaultwarden 不可用: %v", err)
	}
	resp.Body.Close()
	return base
}

// Register 在测试服务器上注册一个随机邮箱的新账号（PBKDF2，迭代次数取低值以加快测试）。
func Register(t *testing.T, base, password string) (email string) {
	t.Helper()
	b := make([]byte, 6)
	rand.Read(b)
	email = "t" + hex.EncodeToString(b) + "@example.com"
	kdf := vault.KDFParams{Type: vault.KDFPBKDF2, Iterations: 100000}
	mk, err := vault.DeriveMasterKey(password, email, kdf)
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := vault.MasterPasswordHash(mk, password)
	stretched, _ := vault.StretchMasterKey(mk)
	userKey, _ := vault.GenerateSymmetricKey()
	protected, _ := stretched.Encrypt(userKey.Bytes())
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(priv)
	encPriv, _ := userKey.Encrypt(pkcs8)

	post := func(path string, body any) string {
		raw, _ := json.Marshal(body)
		// 注册接口有自己的频率限制，几个测试接连注册时会碰到，等一等再试。
		for attempt := 0; ; attempt++ {
			resp, err := http.Post(base+path, "application/json", bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			out, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusTooManyRequests && attempt < 30 {
				time.Sleep(2 * time.Second)
				continue
			}
			if resp.StatusCode/100 != 2 {
				t.Fatalf("%s 失败 %d: %.300s", path, resp.StatusCode, out)
			}
			return string(out)
		}
	}
	token := strings.Trim(strings.TrimSpace(post("/identity/accounts/register/send-verification-email",
		map[string]string{"email": email, "name": "test"})), `"`)
	post("/identity/accounts/register/finish", map[string]any{
		"email": email, "emailVerificationToken": token, "masterPasswordHash": hash, "masterPasswordHint": nil,
		"userSymmetricKey": protected, "kdf": int(kdf.Type), "kdfIterations": kdf.Iterations,
		"userAsymmetricKeys": map[string]string{"publicKey": base64.StdEncoding.EncodeToString(pub), "encryptedPrivateKey": encPriv},
	})
	return email
}
