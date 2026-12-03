// Package vault 实现 Bitwarden 客户端协议的最小子集：密钥派生、加解密、
// 登录、同步、条目写入和本地密文缓存。所有对 Vaultwarden 的调用都集中在这里。
package vault

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

var (
	// ErrUnsupportedEncType 表示遇到了不认识的加密串类型。调用方应把对应条目
	// 标记为无法读取，不能猜测或跳过校验。
	ErrUnsupportedEncType = errors.New("vault: 不支持的加密串类型")
	// ErrMACMismatch 表示密文校验失败：密钥不对，或密文被改动。
	ErrMACMismatch = errors.New("vault: 密文校验失败")
	// ErrUnsupportedKDF 表示账号的 KDF 类型或参数不在支持范围内。
	ErrUnsupportedKDF = errors.New("vault: 不支持的 KDF 设置")
)

// KDFType 是 Bitwarden 账号的密钥派生算法。
type KDFType int

const (
	KDFPBKDF2   KDFType = 0
	KDFArgon2id KDFType = 1
)

// KDFParams 是账号的密钥派生参数。Memory 的单位是 MiB。
type KDFParams struct {
	Type        KDFType `json:"type"`
	Iterations  int     `json:"iterations"`
	Memory      int     `json:"memory,omitempty"`
	Parallelism int     `json:"parallelism,omitempty"`
}

// Validate 拒绝过弱或离谱的参数。预登录接口不需要认证，参数不能无条件相信。
func (p KDFParams) Validate() error {
	switch p.Type {
	case KDFPBKDF2:
		if p.Iterations < 5000 || p.Iterations > 10_000_000 {
			return fmt.Errorf("%w: PBKDF2 迭代次数 %d", ErrUnsupportedKDF, p.Iterations)
		}
	case KDFArgon2id:
		if p.Iterations < 2 || p.Iterations > 100 ||
			p.Memory < 16 || p.Memory > 1024 ||
			p.Parallelism < 1 || p.Parallelism > 16 {
			return fmt.Errorf("%w: Argon2id t=%d m=%dMiB p=%d", ErrUnsupportedKDF, p.Iterations, p.Memory, p.Parallelism)
		}
	default:
		return fmt.Errorf("%w: 类型 %d", ErrUnsupportedKDF, p.Type)
	}
	return nil
}

// DeriveMasterKey 用主密码和盐（账号邮箱，小写去空白）派生 32 字节主密钥。
func DeriveMasterKey(password, salt string, p KDFParams) ([]byte, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	salt = strings.ToLower(strings.TrimSpace(salt))
	switch p.Type {
	case KDFPBKDF2:
		return pbkdf2.Key(sha256.New, password, []byte(salt), p.Iterations, 32)
	default:
		saltHash := sha256.Sum256([]byte(salt))
		return argon2.IDKey([]byte(password), saltHash[:], uint32(p.Iterations), uint32(p.Memory)*1024, uint8(p.Parallelism), 32), nil
	}
}

// MasterPasswordHash 计算登录时提交给服务器的主密码哈希。主密码本身不发送。
func MasterPasswordHash(masterKey []byte, password string) (string, error) {
	h, err := pbkdf2.Key(sha256.New, string(masterKey), []byte(password), 1, 32)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(h), nil
}

// SymmetricKey 是一对 AES-256-CBC 加密密钥和 HMAC-SHA256 校验密钥。
type SymmetricKey struct {
	Enc []byte
	Mac []byte
}

// NewSymmetricKey 把 64 字节拆成加密密钥和校验密钥。
func NewSymmetricKey(b []byte) (SymmetricKey, error) {
	if len(b) != 64 {
		return SymmetricKey{}, fmt.Errorf("vault: 密钥长度应为 64 字节，实际 %d", len(b))
	}
	return SymmetricKey{Enc: bytes.Clone(b[:32]), Mac: bytes.Clone(b[32:])}, nil
}

// GenerateSymmetricKey 生成随机密钥。
func GenerateSymmetricKey() (SymmetricKey, error) {
	b := make([]byte, 64)
	if _, err := rand.Read(b); err != nil {
		return SymmetricKey{}, err
	}
	return NewSymmetricKey(b)
}

// Bytes 返回 64 字节的拼接形式。
func (k SymmetricKey) Bytes() []byte {
	return append(bytes.Clone(k.Enc), k.Mac...)
}

// IsZero 报告密钥是否为空。
func (k SymmetricKey) IsZero() bool { return len(k.Enc) == 0 }

// Wipe 把密钥内容清零（尽力而为）。
func (k SymmetricKey) Wipe() {
	clear(k.Enc)
	clear(k.Mac)
}

// StretchMasterKey 用 HKDF-Expand 把主密钥扩展成加密密钥和校验密钥，
// 用来解开服务器返回的受保护用户密钥。
func StretchMasterKey(masterKey []byte) (SymmetricKey, error) {
	enc, err := hkdf.Expand(sha256.New, masterKey, "enc", 32)
	if err != nil {
		return SymmetricKey{}, err
	}
	mac, err := hkdf.Expand(sha256.New, masterKey, "mac", 32)
	if err != nil {
		return SymmetricKey{}, err
	}
	return SymmetricKey{Enc: enc, Mac: mac}, nil
}

// encTypeAESCBC256HMAC 是唯一支持的加密串类型：AES-256-CBC + HMAC-SHA256。
const encTypeAESCBC256HMAC = 2

// EncString 是解析后的 Bitwarden 加密串 "2.iv|ct|mac"。
type EncString struct {
	Type int
	IV   []byte
	CT   []byte
	MAC  []byte
}

// ParseEncString 解析加密串。类型不是 2 时返回 ErrUnsupportedEncType。
func ParseEncString(s string) (EncString, error) {
	head, rest, ok := strings.Cut(s, ".")
	if !ok {
		return EncString{}, fmt.Errorf("%w: 缺少类型前缀", ErrUnsupportedEncType)
	}
	typ, err := strconv.Atoi(head)
	if err != nil {
		return EncString{}, fmt.Errorf("%w: 类型 %q", ErrUnsupportedEncType, head)
	}
	if typ != encTypeAESCBC256HMAC {
		return EncString{}, fmt.Errorf("%w: 类型 %d", ErrUnsupportedEncType, typ)
	}
	parts := strings.Split(rest, "|")
	if len(parts) != 3 {
		return EncString{}, errors.New("vault: 加密串格式错误")
	}
	e := EncString{Type: typ}
	if e.IV, err = base64.StdEncoding.DecodeString(parts[0]); err != nil || len(e.IV) != aes.BlockSize {
		return EncString{}, errors.New("vault: 加密串 IV 错误")
	}
	if e.CT, err = base64.StdEncoding.DecodeString(parts[1]); err != nil || len(e.CT) == 0 || len(e.CT)%aes.BlockSize != 0 {
		return EncString{}, errors.New("vault: 加密串密文错误")
	}
	if e.MAC, err = base64.StdEncoding.DecodeString(parts[2]); err != nil || len(e.MAC) != sha256.Size {
		return EncString{}, errors.New("vault: 加密串 MAC 错误")
	}
	return e, nil
}

// Decrypt 先验 HMAC 再解密。校验不过返回 ErrMACMismatch。
func (k SymmetricKey) Decrypt(s string) ([]byte, error) {
	e, err := ParseEncString(s)
	if err != nil {
		return nil, err
	}
	m := hmac.New(sha256.New, k.Mac)
	m.Write(e.IV)
	m.Write(e.CT)
	if subtle.ConstantTimeCompare(m.Sum(nil), e.MAC) != 1 {
		return nil, ErrMACMismatch
	}
	block, err := aes.NewCipher(k.Enc)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(e.CT))
	cipher.NewCBCDecrypter(block, e.IV).CryptBlocks(out, e.CT)
	pad := int(out[len(out)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(out) {
		return nil, errors.New("vault: 填充错误")
	}
	for _, b := range out[len(out)-pad:] {
		if int(b) != pad {
			return nil, errors.New("vault: 填充错误")
		}
	}
	return out[:len(out)-pad], nil
}

// DecryptString 解密出 UTF-8 文本。
func (k SymmetricKey) DecryptString(s string) (string, error) {
	b, err := k.Decrypt(s)
	return string(b), err
}

// Encrypt 生成类型 2 的加密串。
func (k SymmetricKey) Encrypt(plain []byte) (string, error) {
	block, err := aes.NewCipher(k.Enc)
	if err != nil {
		return "", err
	}
	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	buf := append(bytes.Clone(plain), bytes.Repeat([]byte{byte(pad)}, pad)...)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(buf, buf)
	m := hmac.New(sha256.New, k.Mac)
	m.Write(iv)
	m.Write(buf)
	b64 := base64.StdEncoding.EncodeToString
	return "2." + b64(iv) + "|" + b64(buf) + "|" + b64(m.Sum(nil)), nil
}

// EncryptString 加密一段文本。
func (k SymmetricKey) EncryptString(s string) (string, error) {
	return k.Encrypt([]byte(s))
}
