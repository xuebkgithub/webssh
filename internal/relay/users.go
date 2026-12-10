package relay

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// 用户表：每个用户一个邮箱和一个令牌。Relay 凭令牌确定请求属于哪个邮箱，
// 不相信请求自报的邮箱。令牌由管理员签发，只在创建和重置时给出一次，
// 这里和磁盘上都只留它的 SHA-256。

// TokenPrefix 是用户令牌的前缀，用来和共享令牌区分。
const TokenPrefix = "wru_"

const usersFileVersion = 1

var (
	ErrBadEmail     = errors.New("邮箱无效：要含 @，不超过 254 个字符，不能有空白字符")
	ErrUserExists   = errors.New("这个邮箱已经有用户了")
	ErrUserNotFound = errors.New("没有这个用户")
)

// User 是用户表里的一项，不含令牌。
type User struct {
	Email    string    `json:"email"`
	Disabled bool      `json:"disabled"`
	Created  time.Time `json:"created"`
	Note     string    `json:"note"`
}

type userEntry struct {
	User
	hash string // 令牌的 SHA-256，十六进制
}

// Users 是用户表。path 不为空时每次改动都写回这个文件。
type Users struct {
	path string

	mu      sync.RWMutex
	byEmail map[string]*userEntry
	byHash  map[string]*userEntry
}

type usersFile struct {
	Version int             `json:"version"`
	Users   []usersFileUser `json:"users"`
}

type usersFileUser struct {
	User
	TokenSHA256 string `json:"tokenSha256"`
}

// NormalizeEmail 去掉首尾空白并转成小写，同时检查写法。
func NormalizeEmail(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	at := strings.LastIndexByte(s, '@')
	if at <= 0 || at == len(s)-1 || len(s) > 254 {
		return "", ErrBadEmail
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", ErrBadEmail
		}
	}
	return s, nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newUserToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return TokenPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// LoadUsers 读用户表。path 为空表示只放在内存里；文件不存在是空表；
// 文件在但读不了或内容不对时返回错误，不当作空表。
func LoadUsers(path string) (*Users, error) {
	u := &Users{path: path, byEmail: map[string]*userEntry{}, byHash: map[string]*userEntry{}}
	if path == "" {
		return u, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return u, nil
	}
	bad := func(why string) (*Users, error) {
		return nil, fmt.Errorf("读取用户表 %s 失败: %s。修好它，或者把它移走（移走后用户要重新建）", path, why)
	}
	if err != nil {
		return bad(err.Error())
	}
	var f usersFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return bad("不是合法的 JSON: " + err.Error())
	}
	if f.Version != usersFileVersion {
		return bad(fmt.Sprintf("不认识的版本 %d", f.Version))
	}
	for _, fu := range f.Users {
		email, err := NormalizeEmail(fu.Email)
		if err != nil {
			return bad(fmt.Sprintf("邮箱 %q 无效", fu.Email))
		}
		if h, err := hex.DecodeString(fu.TokenSHA256); err != nil || len(h) != sha256.Size {
			return bad("用户 " + email + " 的令牌哈希不对")
		}
		hash := strings.ToLower(fu.TokenSHA256)
		if u.byEmail[email] != nil || u.byHash[hash] != nil {
			return bad("用户 " + email + " 重复了")
		}
		e := &userEntry{User: fu.User, hash: hash}
		e.Email = email
		u.byEmail[email], u.byHash[hash] = e, e
	}
	return u, nil
}

// save 把当前的表写回文件，调用时持有写锁。先写临时文件再改名。
func (u *Users) save() error {
	if u.path == "" {
		return nil
	}
	f := usersFile{Version: usersFileVersion, Users: make([]usersFileUser, 0, len(u.byEmail))}
	for _, e := range u.byEmail {
		f.Users = append(f.Users, usersFileUser{User: e.User, TokenSHA256: e.hash})
	}
	sort.Slice(f.Users, func(i, j int) bool { return f.Users[i].Email < f.Users[j].Email })
	body, _ := json.MarshalIndent(f, "", "  ")
	tmp, err := os.CreateTemp(filepath.Dir(u.path), ".users-*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // 改名成功后它已经不在了
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(body, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), u.path)
}

// Add 创建用户，返回它的令牌。令牌只在这里给出这一次。
func (u *Users) Add(email, note string) (User, string, error) {
	email, err := NormalizeEmail(email)
	if err != nil {
		return User{}, "", err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.byEmail[email] != nil {
		return User{}, "", ErrUserExists
	}
	token := newUserToken()
	e := &userEntry{User: User{Email: email, Created: time.Now().UTC().Truncate(time.Second), Note: note}, hash: hashToken(token)}
	u.byEmail[email], u.byHash[e.hash] = e, e
	if err := u.save(); err != nil {
		delete(u.byEmail, email)
		delete(u.byHash, e.hash)
		return User{}, "", fmt.Errorf("写不了用户表，用户没有创建: %w", err)
	}
	return e.User, token, nil
}

// SetDisabled 停用或启用用户，令牌不变。
func (u *Users) SetDisabled(email string, disabled bool) error {
	email, err := NormalizeEmail(email)
	if err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	e := u.byEmail[email]
	if e == nil {
		return ErrUserNotFound
	}
	old := e.Disabled
	e.Disabled = disabled
	if err := u.save(); err != nil {
		e.Disabled = old
		return fmt.Errorf("写不了用户表，状态没有改: %w", err)
	}
	return nil
}

// Reset 给用户换一个令牌，旧的立即失效。
func (u *Users) Reset(email string) (string, error) {
	email, err := NormalizeEmail(email)
	if err != nil {
		return "", err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	e := u.byEmail[email]
	if e == nil {
		return "", ErrUserNotFound
	}
	token := newUserToken()
	old := e.hash
	delete(u.byHash, old)
	e.hash = hashToken(token)
	u.byHash[e.hash] = e
	if err := u.save(); err != nil {
		delete(u.byHash, e.hash)
		e.hash = old
		u.byHash[old] = e
		return "", fmt.Errorf("写不了用户表，令牌没有换: %w", err)
	}
	return token, nil
}

// Remove 删除用户。
func (u *Users) Remove(email string) error {
	email, err := NormalizeEmail(email)
	if err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	e := u.byEmail[email]
	if e == nil {
		return ErrUserNotFound
	}
	delete(u.byEmail, email)
	delete(u.byHash, e.hash)
	if err := u.save(); err != nil {
		u.byEmail[email], u.byHash[e.hash] = e, e
		return fmt.Errorf("写不了用户表，用户没有删除: %w", err)
	}
	return nil
}

// List 返回全部用户，按邮箱排序。
func (u *Users) List() []User {
	u.mu.RLock()
	defer u.mu.RUnlock()
	out := make([]User, 0, len(u.byEmail))
	for _, e := range u.byEmail {
		out = append(out, e.User)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Email < out[j].Email })
	return out
}

// Get 返回一个用户。email 要是规范化过的。
func (u *Users) Get(email string) (User, bool) {
	u.mu.RLock()
	defer u.mu.RUnlock()
	e := u.byEmail[email]
	if e == nil {
		return User{}, false
	}
	return e.User, true
}

// Len 返回用户数。
func (u *Users) Len() int {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return len(u.byEmail)
}

// lookup 按令牌找用户。查的是令牌的哈希，所以比较的耗时不透露令牌的内容。
func (u *Users) lookup(token string) (email string, disabled, ok bool) {
	if !strings.HasPrefix(token, TokenPrefix) {
		return "", false, false
	}
	hash := hashToken(token)
	u.mu.RLock()
	defer u.mu.RUnlock()
	e := u.byHash[hash]
	if e == nil {
		return "", false, false
	}
	return e.Email, e.Disabled, true
}
