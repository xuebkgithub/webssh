package relay

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/xuebkgithub/webssh/internal/config"
)

// 子令牌：属于某个范围（用户或共享令牌一组）、绑定一个节点 ID、权限受限、
// 由 Relay 自己轮换的令牌，只发给远程客户端。这里和磁盘上都只留令牌的 SHA-256。

const (
	// SubtokenTTL 是子令牌（含轮换后新签的）的总有效期，也是签发时 ttl 的上限。
	SubtokenTTL = 30 * 24 * time.Hour
	// SubtokenRotateBelow：剩余有效期少于这个值就该轮换（即距签发超过 7 天）。
	SubtokenRotateBelow = 23 * 24 * time.Hour
	// SubtokenOverlap：轮换后旧令牌最多再有效这么久。
	SubtokenOverlap = 24 * time.Hour

	subtokenMaxConnect   = 8
	subtokensFileVersion = 1
)

var (
	// ErrSubtokenExpired 表示子令牌已过期或已被轮换作废，客户端要重新向 Agent 要新令牌。
	ErrSubtokenExpired = errors.New("子令牌已过期")
	// ErrNotFound 表示没有这个对象，或它不在调用者的范围里（两者不区分）。
	ErrNotFound = errors.New("没有找到")
)

// Subtoken 是子令牌表里的一项。Hash 是当前令牌的 SHA-256；轮换后 PrevHash 是
// 旧令牌的 SHA-256，PrevUntil 之前仍然有效，新令牌第一次被使用时旧令牌提前作废。
type Subtoken struct {
	ID        string    `json:"id"`
	Scope     string    `json:"scope"`
	Node      string    `json:"node"`
	Label     string    `json:"label,omitempty"`
	Connect   []string  `json:"connect"`
	Created   time.Time `json:"created"`
	Expires   time.Time `json:"expires"`
	Hash      string    `json:"tokenSha256"`
	PrevHash  string    `json:"prevTokenSha256,omitempty"`
	PrevUntil time.Time `json:"prevUntil,omitempty"`
	Pending   bool      `json:"pending,omitempty"` // 当前令牌还没被用过
}

// Subtokens 是子令牌表。path 不为空时每次改动都写回这个文件。
type Subtokens struct {
	mu    sync.Mutex
	path  string
	items map[string]*Subtoken
	now   func() time.Time
}

type subtokensFile struct {
	Version   int        `json:"version"`
	Subtokens []Subtoken `json:"subtokens"`
}

func newSubtokenToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func newSubtokenID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "st-" + hex.EncodeToString(b)
}

// LoadSubtokens 读子令牌表。path 为空表示只放在内存里；文件不存在是空表；
// 文件在但读不了或内容不对时返回错误，不当作空表。
func LoadSubtokens(path string) (*Subtokens, error) {
	s := &Subtokens{path: path, items: map[string]*Subtoken{}, now: time.Now}
	if path == "" {
		return s, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	bad := func(why string) (*Subtokens, error) {
		return nil, fmt.Errorf("读取子令牌表 %s 失败: %s。修好它，或者把它移走（移走后客户端的 Relay 令牌全部失效）", path, why)
	}
	if err != nil {
		return bad(err.Error())
	}
	var f subtokensFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return bad("不是合法的 JSON: " + err.Error())
	}
	if f.Version != subtokensFileVersion {
		return bad(fmt.Sprintf("不认识的版本 %d", f.Version))
	}
	validHash := func(h string) bool {
		b, err := hex.DecodeString(h)
		return err == nil && len(b) == 32
	}
	for _, it := range f.Subtokens {
		it := it
		if it.ID == "" || it.Scope == "" || !validID(it.Node) {
			return bad("有一项缺少编号、范围或节点 ID 不对")
		}
		if !validHash(it.Hash) || (it.PrevHash != "" && !validHash(it.PrevHash)) {
			return bad("子令牌 " + it.ID + " 的哈希不对")
		}
		if s.items[it.ID] != nil {
			return bad("子令牌 " + it.ID + " 重复了")
		}
		s.items[it.ID] = &it
	}
	return s, nil
}

// save 把当前的表写回文件，调用时持有锁。
func (s *Subtokens) save() error {
	if s.path == "" {
		return nil
	}
	f := subtokensFile{Version: subtokensFileVersion, Subtokens: make([]Subtoken, 0, len(s.items))}
	for _, it := range s.items {
		f.Subtokens = append(f.Subtokens, *it)
	}
	sort.Slice(f.Subtokens, func(i, j int) bool { return f.Subtokens[i].ID < f.Subtokens[j].ID })
	body, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(s.path, append(body, '\n'))
}

func (it *Subtoken) clone() Subtoken {
	c := *it
	c.Connect = append([]string(nil), it.Connect...)
	return c
}

// mutate 在持有锁时改一项并落盘；落盘失败就还原，保证内存和文件一致。
func (s *Subtokens) mutate(it *Subtoken, fn func()) error {
	old := it.clone()
	fn()
	if err := s.save(); err != nil {
		*it = old
		return fmt.Errorf("写不了子令牌表: %w", err)
	}
	return nil
}

// Issue 签发子令牌，返回它和令牌原文。令牌原文只在这里给出这一次。
func (s *Subtokens) Issue(scope, node string, connect []string, ttl time.Duration, label string) (Subtoken, string, error) {
	switch {
	case scope == "":
		return Subtoken{}, "", errors.New("范围不能为空")
	case !validID(node):
		return Subtoken{}, "", errors.New("节点 ID 不合法")
	case ttl <= 0 || ttl > SubtokenTTL:
		return Subtoken{}, "", errors.New("有效期要大于 0 且不超过 30 天")
	case len(connect) > subtokenMaxConnect:
		return Subtoken{}, "", fmt.Errorf("可连接的节点最多 %d 个", subtokenMaxConnect)
	}
	for _, c := range connect {
		if !validID(c) {
			return Subtoken{}, "", fmt.Errorf("可连接的节点 ID %q 不合法", c)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC().Truncate(time.Second)
	token := newSubtokenToken()
	it := &Subtoken{
		ID: newSubtokenID(), Scope: scope, Node: node, Label: label,
		Connect: append([]string{}, connect...),
		Created: now, Expires: now.Add(ttl), Hash: hashToken(token),
	}
	for s.items[it.ID] != nil {
		it.ID = newSubtokenID()
	}
	s.items[it.ID] = it
	if err := s.save(); err != nil {
		delete(s.items, it.ID)
		return Subtoken{}, "", fmt.Errorf("写不了子令牌表，子令牌没有签发: %w", err)
	}
	return it.clone(), token, nil
}

// Delete 删除自己范围里的子令牌。别的范围或不存在都返回 ErrNotFound。
func (s *Subtokens) Delete(scope, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	it := s.items[id]
	if it == nil || it.Scope != scope {
		return ErrNotFound
	}
	delete(s.items, id)
	if err := s.save(); err != nil {
		s.items[id] = it
		return fmt.Errorf("写不了子令牌表，子令牌没有删除: %w", err)
	}
	return nil
}

// DeleteScope 删除一个范围里的全部子令牌（删除用户时用），返回被删的编号。
// 落盘失败时内存里仍然删除（令牌立刻不可用），文件会在下次改动时更新。
func (s *Subtokens) DeleteScope(scope string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id, it := range s.items {
		if it.Scope == scope {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		delete(s.items, id)
	}
	if len(ids) > 0 {
		_ = s.save()
	}
	return ids
}

func hashEq(a, b string) bool {
	return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// Peek 按令牌找子令牌，不改任何东西。viaPrev 为真表示凭重叠期内的旧令牌通过。
// 过期（或旧令牌已被作废）返回 ErrSubtokenExpired，不认识返回 ok=false。
// 返回的 Pending 为真表示这是还没被用过的新令牌；调用者确认请求可以通过后，
// 再调 CommitUse 把它标为已用。
func (s *Subtokens) Peek(token string) (st Subtoken, viaPrev bool, ok bool, err error) {
	if token == "" {
		return Subtoken{}, false, false, nil
	}
	h := hashToken(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, it := range s.items {
		switch {
		case hashEq(it.Hash, h):
			if !now.Before(it.Expires) {
				return Subtoken{}, false, true, ErrSubtokenExpired
			}
			return it.clone(), false, true, nil
		case hashEq(it.PrevHash, h):
			if !now.Before(it.PrevUntil) || !now.Before(it.Expires) {
				return Subtoken{}, true, true, ErrSubtokenExpired
			}
			return it.clone(), true, true, nil
		}
	}
	return Subtoken{}, false, false, nil
}

// CommitUse 记下"新令牌被使用了"：新令牌第一次被使用，说明客户端已经存下它，
// 旧令牌立刻作废。token 不是这一项当前还没用过的令牌时什么也不做。
func (s *Subtokens) CommitUse(id, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	it := s.items[id]
	if it == nil || !it.Pending || !hashEq(it.Hash, hashToken(token)) {
		return nil
	}
	now := s.now()
	return s.mutate(it, func() {
		it.Pending = false
		// 旧令牌的哈希留着，只是让它马上过期，这样旧令牌再来时
		// 得到 ErrSubtokenExpired 而不是"不认识"。
		it.PrevUntil = now
	})
}

// Lookup 是 Peek 加 CommitUse：命中还没用过的新令牌时立刻把它标为已用。
func (s *Subtokens) Lookup(token string) (st Subtoken, viaPrev bool, ok bool, err error) {
	st, viaPrev, ok, err = s.Peek(token)
	if !ok || err != nil || viaPrev || !st.Pending {
		return st, viaPrev, ok, err
	}
	if err := s.CommitUse(st.ID, token); err != nil {
		return Subtoken{}, false, true, err
	}
	st.Pending = false
	st.PrevUntil = s.now()
	return st, false, true, nil
}

// rotate 换一个新令牌，旧的进重叠期。调用时持有锁。
func (s *Subtokens) rotate(it *Subtoken, now time.Time) (string, error) {
	token := newSubtokenToken()
	err := s.mutate(it, func() {
		if !it.Pending {
			// 已经在重叠期里的（新令牌没人用过）保留原来的旧令牌和截止时间，不延长。
			it.PrevHash = it.Hash
			it.PrevUntil = now.Add(SubtokenOverlap)
		}
		it.Hash = hashToken(token)
		it.Expires = now.Add(SubtokenTTL)
		it.Pending = true
	})
	return token, err
}

// RotateIfDue 在剩余有效期少于 SubtokenRotateBelow 时轮换。新令牌还没被用过时
// 不再轮换（要重发用 Reissue）。已过期返回 ErrSubtokenExpired。
func (s *Subtokens) RotateIfDue(id string) (newToken string, st Subtoken, rotated bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it := s.items[id]
	if it == nil {
		return "", Subtoken{}, false, ErrNotFound
	}
	now := s.now()
	if !now.Before(it.Expires) {
		return "", Subtoken{}, false, ErrSubtokenExpired
	}
	if it.Pending || it.Expires.Sub(now) >= SubtokenRotateBelow {
		return "", it.clone(), false, nil
	}
	tok, err := s.rotate(it, now)
	if err != nil {
		return "", Subtoken{}, false, err
	}
	return tok, it.clone(), true, nil
}

// Reissue 作废还没用过的新令牌并另签一个（发给客户端的消息丢了）。旧令牌的
// 失效时间不延长。没有处在轮换中时等同于一次轮换。已过期返回 ErrSubtokenExpired。
func (s *Subtokens) Reissue(id string) (newToken string, st Subtoken, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it := s.items[id]
	if it == nil {
		return "", Subtoken{}, ErrNotFound
	}
	now := s.now()
	if !now.Before(it.Expires) {
		return "", Subtoken{}, ErrSubtokenExpired
	}
	tok, err := s.rotate(it, now)
	if err != nil {
		return "", Subtoken{}, err
	}
	return tok, it.clone(), nil
}

// Has 报告这个编号的子令牌还在不在表里。
func (s *Subtokens) Has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.items[id] != nil
}
