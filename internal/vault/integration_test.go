package vault

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 集成测试对着本机的临时 Vaultwarden 容器运行，地址取自仓库根目录 dev.env 的
// WEBSSH_LOCAL_VW_URL（或同名环境变量）。默认不跑，设 WEBSSH_INTEGRATION=1 才跑；连不上时跳过。

func devEnv(key string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	f, err := os.Open(filepath.Join("..", "..", "dev.env"))
	if err != nil {
		return ""
	}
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

func localServer(t *testing.T) string {
	t.Helper()
	// 和 vaulttest.RequireIntegration 是同一个开关；这个包不能引用 vaulttest（循环依赖）。
	if v := os.Getenv("WEBSSH_INTEGRATION"); v == "" || v == "0" {
		t.Skip("集成测试默认不跑；要跑设 WEBSSH_INTEGRATION=1，或用 make test-all")
	}
	base := strings.TrimRight(devEnv("WEBSSH_LOCAL_VW_URL"), "/")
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

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// registerAccount 在测试服务器上注册一个新账号，返回邮箱。
func registerAccount(t *testing.T, base, password string, kdf KDFParams) string {
	t.Helper()
	email := "t" + randHex(6) + "@example.com"
	mk, err := DeriveMasterKey(password, email, kdf)
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := MasterPasswordHash(mk, password)
	stretched, _ := StretchMasterKey(mk)
	userKey, _ := GenerateSymmetricKey()
	protected, _ := stretched.Encrypt(userKey.Bytes())
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(priv)
	encPriv, _ := userKey.Encrypt(pkcs8)
	// 新版注册流程：先取邮箱验证令牌（未配置邮件时服务器直接返回），再提交账号数据。
	vb, _ := json.Marshal(map[string]string{"email": email, "name": "test"})
	vresp, err := http.Post(base+"/identity/accounts/register/send-verification-email", "application/json", bytes.NewReader(vb))
	if err != nil {
		t.Fatal(err)
	}
	var tokBuf bytes.Buffer
	tokBuf.ReadFrom(vresp.Body)
	vresp.Body.Close()
	if vresp.StatusCode/100 != 2 {
		t.Fatalf("取注册令牌失败 %d: %s", vresp.StatusCode, tokBuf.String())
	}
	token := strings.Trim(strings.TrimSpace(tokBuf.String()), `"`)
	body := map[string]any{
		"email": email, "emailVerificationToken": token, "masterPasswordHash": hash, "masterPasswordHint": nil,
		"userSymmetricKey": protected, "kdf": int(kdf.Type), "kdfIterations": kdf.Iterations,
		"userAsymmetricKeys": map[string]string{"publicKey": base64.StdEncoding.EncodeToString(pub), "encryptedPrivateKey": encPriv},
	}
	if kdf.Type == KDFArgon2id {
		body["kdfMemory"], body["kdfParallelism"] = kdf.Memory, kdf.Parallelism
	}
	b, _ := json.Marshal(body)
	resp, err := http.Post(base+"/identity/accounts/register/finish", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var buf bytes.Buffer
		buf.ReadFrom(resp.Body)
		t.Fatalf("注册失败 %d: %s", resp.StatusCode, buf.String())
	}
	return email
}

func newVault(t *testing.T, base, email, cache string) *Vault {
	t.Helper()
	return Open(Config{ServerURL: base, Email: email, CachePath: cache,
		DeviceID:   fmt.Sprintf("%s-%s-4%s-8%s-%s", randHex(4), randHex(2), randHex(2)[1:], randHex(2)[1:], randHex(6)),
		DeviceName: "webssh-test"})
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("network down")
}

func TestIntegrationLifecycle(t *testing.T) {
	base := localServer(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		kdf  KDFParams
	}{
		{"pbkdf2", KDFParams{Type: KDFPBKDF2, Iterations: 600000}},
		{"argon2id", KDFParams{Type: KDFArgon2id, Iterations: 3, Memory: 64, Parallelism: 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const password = "correct horse battery"
			email := registerAccount(t, base, password, tc.kdf)
			cache := filepath.Join(t.TempDir(), "cache.json")
			v := newVault(t, base, email, cache)

			if _, err := v.Unlock(ctx, "wrong password", ""); !errors.Is(err, ErrInvalidCredentials) {
				t.Fatalf("错误主密码应被拒绝，得到 %v", err)
			}
			online, err := v.Unlock(ctx, password, "")
			if err != nil || !online {
				t.Fatalf("在线解锁失败: online=%v err=%v", online, err)
			}
			if got := v.KDF(); got != tc.kdf {
				t.Fatalf("KDF 参数不一致: %+v", got)
			}

			folder, err := v.SaveFolder(ctx, "", "机房 A")
			if err != nil {
				t.Fatal(err)
			}
			draft := Item{Type: CipherLogin, Name: "测试主机", FolderID: folder.ID,
				Username: "root", Password: "p@ss 密码", URIs: []string{"ssh://10.0.0.1:22"}, Notes: "备注"}
			draft.SetField("host_key", "ssh-ed25519 AAAAC3Nza", FieldText)
			draft.SetField("private_key", "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----\n", FieldHidden)
			draft.SetField("route", "auto", FieldText)
			created, err := v.SaveItem(ctx, draft)
			if err != nil {
				t.Fatal(err)
			}

			// 另一个客户端同步后应看到相同内容。
			v2 := newVault(t, base, email, "")
			if _, err := v2.Unlock(ctx, password, ""); err != nil {
				t.Fatal(err)
			}
			got, err := v2.Item(created.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Name != draft.Name || got.Username != "root" || got.Password != draft.Password ||
				got.Notes != "备注" || len(got.URIs) != 1 || got.URIs[0] != draft.URIs[0] || got.FolderID != folder.ID {
				t.Fatalf("同步后的内容不一致: %+v", got)
			}
			if pk, _ := got.Field("private_key"); !strings.Contains(pk, "OPENSSH PRIVATE KEY") {
				t.Fatal("隐藏字段不一致")
			}
			if fs, _ := v2.Folders(); len(fs) != 1 || fs[0].Name != "机房 A" {
				t.Fatalf("文件夹不一致: %+v", fs)
			}

			// 修改：改字段、改地址。
			// Vaultwarden 自己只在"服务器修订时间比客户端已知的晚 1 秒以上"时才判冲突。
			// 这里不等待，紧接着改：冲突靠写入前读回修订时间来发现。
			got.SetField("host_key", "ssh-ed25519 BBBB", FieldText)
			got.SetField("exit_node", "node-1", FieldText)
			got.URIs = []string{"ssh://10.0.0.2:2222"}
			updated, err := v2.SaveItem(ctx, got)
			if err != nil {
				t.Fatal(err)
			}
			if hk, _ := updated.Field("host_key"); hk != "ssh-ed25519 BBBB" || updated.URIs[0] != "ssh://10.0.0.2:2222" {
				t.Fatalf("修改未生效: %+v", updated)
			}

			// 第一个客户端的副本已过期，写入应冲突。
			stale, _ := v.Item(created.ID)
			stale.Name = "过期的修改"
			if _, err := v.SaveItem(ctx, stale); !errors.Is(err, ErrConflict) {
				t.Fatalf("过期副本应冲突，得到 %v", err)
			}
			if err := v.Sync(ctx); err != nil {
				t.Fatal(err)
			}
			fresh, _ := v.Item(created.ID)
			if en, _ := fresh.Field("exit_node"); en != "node-1" {
				t.Fatal("重新同步后应看到对方的修改")
			}

			// 已解锁状态下再次校验主密码。
			if err := v.VerifyPassword(password); err != nil {
				t.Fatal(err)
			}
			if err := v.VerifyPassword("nope"); !errors.Is(err, ErrInvalidCredentials) {
				t.Fatalf("得到 %v", err)
			}

			// 离线：用缓存解锁，只读。
			off := newVault(t, base, email, cache)
			off.Client().HTTP = &http.Client{Transport: failingTransport{}}
			if _, err := off.Unlock(ctx, "wrong password", ""); !errors.Is(err, ErrInvalidCredentials) {
				t.Fatalf("离线时错误主密码应被拒绝，得到 %v", err)
			}
			online, err = off.Unlock(ctx, password, "")
			if err != nil || online {
				t.Fatalf("离线解锁失败: online=%v err=%v", online, err)
			}
			offItem, err := off.Item(created.ID)
			if err != nil || offItem.Password != draft.Password {
				t.Fatalf("离线读取失败: %v", err)
			}
			if _, err := off.SaveItem(ctx, offItem); !errors.Is(err, ErrOfflineReadOnly) {
				t.Fatalf("离线写入应被拒绝，得到 %v", err)
			}
			if st := off.Status(); st.OfflineReason == "" || !st.OfflineRetry {
				t.Fatalf("离线时应记下原因并标记为可重试，得到 %+v", st)
			}
			// 网络恢复后，写入前会自己重连（自动登录并同步），不用等定时同步。
			off.Client().HTTP = &http.Client{Timeout: 10 * time.Second}
			offItem.Notes = "离线恢复后写入"
			resaved, err := off.SaveItem(ctx, offItem)
			if err != nil || resaved.Notes != offItem.Notes {
				t.Fatalf("网络恢复后写入失败: %v", err)
			}
			if st := off.Status(); !st.Online || st.OfflineReason != "" || st.OfflineRetry {
				t.Fatalf("恢复后状态不对: %+v", st)
			}
			// 写入时断网：转为离线并记下原因，下一次同步恢复。
			off.Client().HTTP = &http.Client{Transport: failingTransport{}}
			if _, err := off.SaveItem(ctx, resaved); err == nil {
				t.Fatal("断网时写入应失败")
			}
			if st := off.Status(); st.Online || st.OfflineReason == "" {
				t.Fatalf("断网后应为离线并带原因，得到 %+v", st)
			}
			off.Client().HTTP = &http.Client{Timeout: 10 * time.Second}
			if err := off.Sync(ctx); err != nil || !off.Status().Online {
				t.Fatalf("恢复联网失败: %v", err)
			}

			// 没有缓存时离线解锁失败。
			none := newVault(t, base, email, filepath.Join(t.TempDir(), "none.json"))
			none.Client().HTTP = &http.Client{Transport: failingTransport{}}
			if _, err := none.Unlock(ctx, password, ""); !errors.Is(err, ErrNoCache) {
				t.Fatalf("得到 %v", err)
			}

			// 回收站与文件夹删除。
			if err := v.TrashItem(ctx, created.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := v.Item(created.ID); !errors.Is(err, ErrNotFound) {
				t.Fatal("移入回收站后不应再列出")
			}
			if err := v.DeleteFolder(ctx, folder.ID); err != nil {
				t.Fatal(err)
			}

			// 锁定后不可读。
			v.Lock()
			if _, err := v.Items(); !errors.Is(err, ErrLocked) {
				t.Fatal("锁定后应不可读")
			}
		})
	}
}
