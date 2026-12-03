// Package update 负责 Agent 的版本检查、签名校验、下载、替换自身和回滚。
// 流程见 docs/部署与更新.md 第 3、4 节。
package update

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
)

// PublicKey 是发布公钥（base64 的 Ed25519 公钥），编译进程序。为空时不接受任何更新。
// 对应的私钥只存在 CI 的加密变量里。
var PublicKey = "jtu4v+yCgJsW/6J30suiH7H0cQ8HU92Kdas8Vw5zcLE="

// DefaultBaseURL 是默认的更新源：GitHub Releases 的"最新版本"下载地址。
const DefaultBaseURL = "https://github.com/xuebkgithub/webssh/releases/latest/download"

var (
	// ErrBadSignature 表示版本清单的签名校验失败。
	ErrBadSignature = errors.New("update: 版本清单签名校验失败")
	// ErrNoPublicKey 表示程序里没有发布公钥，无法校验更新。
	ErrNoPublicKey = errors.New("update: 程序没有内置发布公钥，不接受更新")
	// ErrBadFile 表示下载的程序文件与清单不符。
	ErrBadFile = errors.New("update: 下载的文件与版本清单不符")
)

// File 是清单里的一个程序文件。
type File struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Manifest 是版本清单。
type Manifest struct {
	Version    string          `json:"version"`
	Protocol   int             `json:"protocol"`
	ReleasedAt string          `json:"releasedAt"`
	Files      map[string]File `json:"files"`
}

// AssetName 返回某个平台的 Agent 文件名。
func AssetName(goos, goarch string) string {
	name := "webssh-agent-" + goos + "-" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

// LocalAssetName 返回当前平台的 Agent 文件名。
func LocalAssetName() string { return AssetName(runtime.GOOS, runtime.GOARCH) }

// ParsePublicKey 解析 base64 的 Ed25519 公钥。
func ParsePublicKey(b64 string) (ed25519.PublicKey, error) {
	if strings.TrimSpace(b64) == "" {
		return nil, ErrNoPublicKey
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("update: 发布公钥格式错误")
	}
	return ed25519.PublicKey(b), nil
}

// VerifyManifest 校验签名并解析清单。sig 是签名文件的内容（base64）。
// 签名不对时不解析清单内容。
func VerifyManifest(pub ed25519.PublicKey, data, sig []byte) (*Manifest, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil || len(raw) != ed25519.SignatureSize || !ed25519.Verify(pub, data, raw) {
		return nil, ErrBadSignature
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("update: 版本清单格式错误: %w", err)
	}
	if _, err := parseVersion(m.Version); err != nil {
		return nil, err
	}
	return &m, nil
}

// Sign 用发布私钥对清单签名，返回签名文件的内容。
func Sign(priv ed25519.PrivateKey, data []byte) []byte {
	return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, data)) + "\n")
}

func parseVersion(s string) ([3]int, error) {
	var v [3]int
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(s), "v"), ".")
	if len(parts) != 3 {
		return v, fmt.Errorf("update: 版本号 %q 不是 主.次.修订 的形式", s)
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, fmt.Errorf("update: 版本号 %q 不是 主.次.修订 的形式", s)
		}
		v[i] = n
	}
	return v, nil
}

// IsRelease 报告 v 是否是正式版本号（主.次.修订）。开发构建不是。
func IsRelease(v string) bool {
	_, err := parseVersion(v)
	return err == nil
}

// Newer 报告 candidate 是否严格高于 current。任何一个不是正式版本号时返回 false，
// 所以开发构建不会被自动更新，也不会被降级。
func Newer(candidate, current string) bool {
	a, err1 := parseVersion(candidate)
	b, err2 := parseVersion(current)
	if err1 != nil || err2 != nil {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}
