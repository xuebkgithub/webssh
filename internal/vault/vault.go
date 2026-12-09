package vault

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	// ErrLocked 表示保险库未解锁。
	ErrLocked = errors.New("vault: 保险库未解锁")
	// ErrOfflineReadOnly 表示当前是离线解锁，不能写入。
	ErrOfflineReadOnly = errors.New("vault: 离线状态下只读")
	// ErrNoCache 表示连不上服务器，本地也没有可用的缓存。
	ErrNoCache = errors.New("vault: 无法连接服务器，且本地没有缓存")
	// ErrNotFound 表示条目或文件夹不存在。
	ErrNotFound = errors.New("vault: 条目不存在")
)

// Config 是保险库的连接配置。
type Config struct {
	ServerURL  string
	Email      string
	CachePath  string // 本地密文缓存文件；为空则不缓存，也就不能离线解锁
	DeviceID   string
	DeviceName string
}

// cacheFile 是本地缓存的内容：最近一次同步的原始密文响应和 KDF 参数。
// 里面没有任何明文或密钥。
type cacheFile struct {
	Version   int             `json:"version"`
	ServerURL string          `json:"serverUrl"`
	Email     string          `json:"email"`
	KDF       KDFParams       `json:"kdf"`
	SavedAt   time.Time       `json:"savedAt"`
	Sync      json.RawMessage `json:"sync"`
}

type syncResponse struct {
	Profile struct {
		ID    string `json:"id"`
		Email string `json:"email"`
		Key   string `json:"key"`
	} `json:"profile"`
	Folders []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"folders"`
	Ciphers []json.RawMessage `json:"ciphers"`
}

// Vault 持有解锁后的用户密钥和解密后的条目，全部只在内存里。
type Vault struct {
	cfg    Config
	client *Client

	mu           sync.RWMutex
	unlocked     bool
	online       bool
	userKey      SymmetricKey
	kdf          KDFParams
	protectedKey string // 用主密钥保护的用户密钥，用于再次校验主密码
	userID       string
	passwordHash string // 离线解锁后保留，联网时用来登录
	// 离线的原因，以及它是不是"连不上"这一类（值得很快再试）。在线时为空。
	offlineReason string
	offlineRetry  bool
	items         map[string]*Item
	folders       []Folder
	lastSync      time.Time
	lastSyncTook  time.Duration // 最近一次成功的同步用了多久，含重试
}

// SyncError 是重试之后仍然失败的同步。Attempts 是一共试了几次。
type SyncError struct {
	Attempts int
	Err      error
}

func (e *SyncError) Error() string { return e.Err.Error() }
func (e *SyncError) Unwrap() error { return e.Err }

// retryWait 是第 n 次重试（从 1 起）之前等多久。
var retryWait = func(n int) time.Duration { return time.Duration(2*n-1) * time.Second }

// SetTuning 设置读取超时和重试参数的函数，之后的每次请求都按它返回的值来。
func (v *Vault) SetTuning(f func() Tuning) { v.client.Tuning = f }

// SyncBudget 是一次同步连同重试最多要用的时间，调用方据此给期限。
func (v *Vault) SyncBudget() time.Duration {
	t := v.client.tuning()
	d := t.Request*time.Duration(t.Retries+1) + 10*time.Second
	for n := 1; n <= t.Retries; n++ {
		d += retryWait(n)
	}
	return d
}

// SetRoute 设置到服务器走哪条线路，见 Client.SetRoute。
func (v *Vault) SetRoute(mode func() string, relay func() (RelayRoute, bool), onSwitch func(via string, cause error)) {
	v.client.SetRoute(mode, relay, onSwitch)
}

// Open 创建一个未解锁的保险库。
func Open(cfg Config) *Vault {
	cfg.ServerURL = strings.TrimRight(cfg.ServerURL, "/")
	cfg.Email = strings.ToLower(strings.TrimSpace(cfg.Email))
	return &Vault{cfg: cfg, client: NewClient(cfg.ServerURL, cfg.DeviceID, cfg.DeviceName)}
}

// Client 返回底层 HTTP 客户端，供测试调整超时等设置。
func (v *Vault) Client() *Client { return v.client }

// Status 是保险库的当前状态。
type Status struct {
	Unlocked bool
	Online   bool
	LastSync time.Time
	// LastSyncTook 是最近一次成功的同步用了多久；还没有同步成功过时为 0。
	LastSyncTook time.Duration
	// OfflineReason 是离线的原因，在线时为空。
	OfflineReason string
	// OfflineRetry 表示离线是因为连不上服务器，过一会儿重试可能就好了；
	// 服务器明确拒绝（要两步验证、限流等）时为 false。
	OfflineRetry bool
	// Via 是最近一次走通的线路：ViaDirect 或 ViaRelay。
	Via string
}

// Status 返回当前状态。
// Email 返回这个保险库的登录邮箱（小写）。
func (v *Vault) Email() string { return v.cfg.Email }

func (v *Vault) Status() Status {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return Status{Unlocked: v.unlocked, Online: v.online, LastSync: v.lastSync, LastSyncTook: v.lastSyncTook,
		OfflineReason: v.offlineReason, OfflineRetry: v.offlineRetry, Via: v.client.Via()}
}

// KDF 返回账号的密钥派生参数（解锁后有效）。
func (v *Vault) KDF() KDFParams {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.kdf
}

// isUnavailable 判断错误是否表示"服务器连不上"，只有这类错误才允许退到离线解锁。
// 服务器明确拒绝（密码错误、需要两步验证等）不算。
func isUnavailable(err error) bool {
	var ue *url.Error
	var be *BodyError
	if errors.As(err, &ue) || errors.As(err, &be) {
		return true
	}
	var ae *APIError
	return errors.As(err, &ae) && ae.Status >= 500
}

// describeOffline 把错误写成给人看的离线原因。
func describeOffline(err error) string {
	var both *RouteError
	if errors.As(err, &both) {
		return describeOffline(both.Direct) + "；经 Relay 的备用线路也不通"
	}
	var re *RelayError
	if errors.As(err, &re) {
		return "经 Relay 连不上 Vaultwarden：" + re.Message
	}
	var ue *url.Error
	var ae *APIError
	var de *DialError
	var be *BodyError
	const hint = "多半是这台机器到它的网络有问题"
	switch {
	case errors.As(err, &de) && de.Stage == StageDNS:
		return "解析不了 Vaultwarden 的域名：" + de.Err.Error()
	case errors.As(err, &de) && de.Stage == StageTLS:
		return fmt.Sprintf("和 Vaultwarden 的 TLS 握手没有完成，试过 %d 个地址。%s", len(de.Tried), hint)
	case errors.As(err, &de):
		return fmt.Sprintf("连不上 Vaultwarden，试过 %d 个地址。%s", len(de.Tried), hint)
	case errors.As(err, &be):
		return fmt.Sprintf("Vaultwarden 的响应没有收完（已收到 %d KB），可以在设置里调大请求超时", be.Got/1024)
	case errors.As(err, &ue) && ue.Timeout():
		return "连接 Vaultwarden 超时"
	case errors.As(err, &ue):
		return "连不上 Vaultwarden：" + ue.Err.Error()
	case errors.Is(err, ErrTwoFactorRequired):
		return "账号开了两步验证，离线解锁后不能自动登录，请锁定后重新输入主密码和验证码"
	case errors.Is(err, ErrRateLimited):
		return "Vaultwarden 限制了登录频率，稍后会再试"
	case errors.As(err, &ae):
		return strings.TrimPrefix(ae.Error(), "vault: ")
	}
	return strings.TrimPrefix(err.Error(), "vault: ")
}

// setOffline 记下离线和原因。调用方持有写锁。
func (v *Vault) setOffline(err error) {
	v.online = false
	v.offlineReason, v.offlineRetry = describeOffline(err), isUnavailable(err)
}

// Unlock 用主密码解锁。能连上服务器时在线登录并同步；连不上时用本地缓存
// 离线解锁（只读）。返回值表示是否在线。主密码错误返回 ErrInvalidCredentials。
func (v *Vault) Unlock(ctx context.Context, password, totp string) (online bool, err error) {
	kdf, err := v.client.Prelogin(ctx, v.cfg.Email)
	if err != nil {
		if isUnavailable(err) {
			return false, v.unlockOffline(password, err)
		}
		return false, err
	}
	masterKey, err := DeriveMasterKey(password, v.cfg.Email, kdf)
	if err != nil {
		return false, err
	}
	defer clear(masterKey)
	hash, err := MasterPasswordHash(masterKey, password)
	if err != nil {
		return false, err
	}
	tok, err := v.client.Login(ctx, v.cfg.Email, hash, totp)
	if err != nil {
		if isUnavailable(err) {
			return false, v.unlockOffline(password, err)
		}
		return false, err
	}
	userKey, err := unwrapUserKey(masterKey, tok.Key)
	if err != nil {
		v.client.Logout()
		return false, err
	}
	v.mu.Lock()
	v.userKey.Wipe()
	v.userKey, v.kdf, v.protectedKey, v.passwordHash = userKey, kdf, tok.Key, hash
	v.unlocked, v.online = true, true
	v.offlineReason, v.offlineRetry = "", false
	v.mu.Unlock()
	if err := v.Sync(ctx); err != nil {
		// 登录成功但同步失败：尽量用缓存里的条目，保持解锁。
		if c, cerr := v.loadCache(); cerr == nil {
			v.mu.Lock()
			v.applySync(c.Sync, c.SavedAt)
			v.mu.Unlock()
		}
		return true, err
	}
	return true, nil
}

func unwrapUserKey(masterKey []byte, protected string) (SymmetricKey, error) {
	stretched, err := StretchMasterKey(masterKey)
	if err != nil {
		return SymmetricKey{}, err
	}
	defer stretched.Wipe()
	kb, err := stretched.Decrypt(protected)
	if err != nil {
		if errors.Is(err, ErrMACMismatch) {
			return SymmetricKey{}, ErrInvalidCredentials
		}
		return SymmetricKey{}, err
	}
	defer clear(kb)
	return NewSymmetricKey(kb)
}

// unlockOffline 用本地缓存解锁。cause 是连不上服务器的那个错误。
func (v *Vault) unlockOffline(password string, cause error) error {
	c, err := v.loadCache()
	if err != nil {
		return ErrNoCache
	}
	var s syncResponse
	if err := json.Unmarshal(c.Sync, &s); err != nil || s.Profile.Key == "" {
		return ErrNoCache
	}
	masterKey, err := DeriveMasterKey(password, v.cfg.Email, c.KDF)
	if err != nil {
		return err
	}
	defer clear(masterKey)
	userKey, err := unwrapUserKey(masterKey, s.Profile.Key)
	if err != nil {
		return err
	}
	hash, err := MasterPasswordHash(masterKey, password)
	if err != nil {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.userKey.Wipe()
	v.userKey, v.kdf, v.protectedKey, v.passwordHash = userKey, c.KDF, s.Profile.Key, hash
	v.unlocked = true
	v.setOffline(cause)
	v.applySync(c.Sync, c.SavedAt)
	return nil
}

// VerifyPassword 在已解锁的状态下再次校验主密码，不访问网络。
func (v *Vault) VerifyPassword(password string) error {
	v.mu.RLock()
	unlocked, kdf, protected := v.unlocked, v.kdf, v.protectedKey
	v.mu.RUnlock()
	if !unlocked {
		return ErrLocked
	}
	masterKey, err := DeriveMasterKey(password, v.cfg.Email, kdf)
	if err != nil {
		return err
	}
	defer clear(masterKey)
	k, err := unwrapUserKey(masterKey, protected)
	if err != nil {
		return err
	}
	k.Wipe()
	return nil
}

// Lock 清除内存里的密钥、令牌和明文条目。
func (v *Vault) Lock() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.userKey.Wipe()
	for _, it := range v.items {
		it.key.Wipe()
	}
	v.userKey, v.protectedKey, v.passwordHash = SymmetricKey{}, "", ""
	v.items, v.folders = nil, nil
	v.unlocked, v.online = false, false
	v.offlineReason, v.offlineRetry = "", false
	v.client.Logout()
}

// Sync 全量同步并刷新本地缓存。离线解锁后网络恢复时，会先自动登录。
func (v *Vault) Sync(ctx context.Context) error {
	v.mu.RLock()
	unlocked, hash, kdf := v.unlocked, v.passwordHash, v.kdf
	v.mu.RUnlock()
	if !unlocked {
		return ErrLocked
	}
	started := time.Now()
	fetch := func() (json.RawMessage, error) {
		raw, err := v.client.Sync(ctx)
		if errors.Is(err, ErrNotLoggedIn) && hash != "" {
			// 离线解锁后的首次联网：带两步验证的账号在这里会失败，需要重新登录。
			if _, lerr := v.client.Login(ctx, v.cfg.Email, hash, ""); lerr != nil {
				return nil, lerr
			}
			return v.client.Sync(ctx)
		}
		return raw, err
	}
	// 连不上的再试几次：一次握手超时不该让界面变成只读。服务器明确拒绝的不重试。
	retries := v.client.tuning().Retries
	raw, err := fetch()
	attempts := 1
retry:
	for err != nil && attempts <= retries && isUnavailable(err) {
		select {
		case <-ctx.Done():
			break retry
		case <-time.After(retryWait(attempts)):
		}
		raw, err = fetch()
		attempts++
	}
	if err != nil {
		if attempts > 1 {
			err = &SyncError{Attempts: attempts, Err: err}
		}
		// 连不上才转为离线；服务器明确拒绝时在线状态不变，但已经离线的要更新原因
		// （比如离线解锁后服务器要两步验证）。
		v.mu.Lock()
		if v.unlocked && (isUnavailable(err) || !v.online) {
			v.setOffline(err)
		}
		v.mu.Unlock()
		return err
	}
	now := time.Now()
	v.mu.Lock()
	if !v.unlocked {
		v.mu.Unlock()
		return ErrLocked
	}
	v.applySync(raw, now)
	v.lastSyncTook = now.Sub(started)
	v.online = true
	v.offlineReason, v.offlineRetry = "", false
	v.mu.Unlock()
	return v.saveCache(cacheFile{Version: 1, ServerURL: v.cfg.ServerURL, Email: v.cfg.Email, KDF: kdf, SavedAt: now, Sync: raw})
}

// applySync 解密同步响应并替换内存里的条目。调用方持有写锁。
func (v *Vault) applySync(raw json.RawMessage, at time.Time) {
	var s syncResponse
	if err := json.Unmarshal(raw, &s); err != nil {
		return
	}
	if s.Profile.Key != "" {
		v.protectedKey = s.Profile.Key
	}
	if s.Profile.ID != "" {
		v.userID = s.Profile.ID
	}
	items := make(map[string]*Item, len(s.Ciphers))
	for _, rc := range s.Ciphers {
		it := decryptItem(v.userKey, rc)
		if it.ID != "" {
			items[it.ID] = &it
		}
	}
	folders := make([]Folder, 0, len(s.Folders))
	for _, f := range s.Folders {
		name, err := v.userKey.DecryptString(f.Name)
		if err != nil {
			name = "（无法读取）"
		}
		folders = append(folders, Folder{ID: f.ID, Name: name})
	}
	slices.SortFunc(folders, func(a, b Folder) int { return cmp.Compare(a.Name, b.Name) })
	v.items, v.folders, v.lastSync = items, folders, at
}

func (v *Vault) loadCache() (*cacheFile, error) {
	if v.cfg.CachePath == "" {
		return nil, ErrNoCache
	}
	b, err := os.ReadFile(v.cfg.CachePath)
	if err != nil {
		return nil, err
	}
	var c cacheFile
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	if c.Version != 1 || c.ServerURL != v.cfg.ServerURL || c.Email != v.cfg.Email {
		return nil, ErrNoCache
	}
	return &c, nil
}

func (v *Vault) saveCache(c cacheFile) error {
	if v.cfg.CachePath == "" {
		return nil
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(v.cfg.CachePath), 0o700); err != nil {
		return err
	}
	tmp := v.cfg.CachePath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, v.cfg.CachePath)
}

func copyItem(it *Item) Item {
	c := *it
	c.URIs = slices.Clone(it.URIs)
	c.Fields = slices.Clone(it.Fields)
	return c
}

// Items 返回未删除的条目，按名称排序。
func (v *Vault) Items() ([]Item, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if !v.unlocked {
		return nil, ErrLocked
	}
	out := make([]Item, 0, len(v.items))
	for _, it := range v.items {
		if !it.Deleted {
			out = append(out, copyItem(it))
		}
	}
	slices.SortFunc(out, func(a, b Item) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

// Item 按 ID 取条目。
func (v *Vault) Item(id string) (Item, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if !v.unlocked {
		return Item{}, ErrLocked
	}
	it, ok := v.items[id]
	if !ok || it.Deleted {
		return Item{}, ErrNotFound
	}
	return copyItem(it), nil
}

// Folders 返回文件夹列表，按名称排序。
func (v *Vault) Folders() ([]Folder, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if !v.unlocked {
		return nil, ErrLocked
	}
	return slices.Clone(v.folders), nil
}

// reconnect 在离线时先试着连一次服务器。离线可能只是上一次请求超时留下的，
// 写之前值得再试，而不是直接拒绝。失败就保持离线，由 writable 报错。
func (v *Vault) reconnect(ctx context.Context) {
	v.mu.RLock()
	try := v.unlocked && !v.online
	v.mu.RUnlock()
	if try {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		v.Sync(ctx)
	}
}

func (v *Vault) writable() error {
	if !v.unlocked {
		return ErrLocked
	}
	if !v.online {
		return ErrOfflineReadOnly
	}
	return nil
}

// SaveItem 新建（ID 为空）或修改条目，返回服务器保存后的结果。
// 修改时带上已知的修订时间，服务器上已被改动则返回 ErrConflict。
func (v *Vault) SaveItem(ctx context.Context, it Item) (Item, error) {
	v.reconnect(ctx)
	v.mu.RLock()
	if err := v.writable(); err != nil {
		v.mu.RUnlock()
		return Item{}, err
	}
	key := v.userKey
	var base map[string]json.RawMessage
	var old *Item
	if it.ID != "" {
		cur, ok := v.items[it.ID]
		if !ok || cur.Deleted {
			v.mu.RUnlock()
			return Item{}, ErrNotFound
		}
		if cur.Unreadable != "" {
			v.mu.RUnlock()
			return Item{}, errors.New("vault: 无法读取的条目不能修改")
		}
		c := copyItem(cur)
		old, base, key = &c, cur.raw, cur.key
		it.Type = cur.Type
	}
	userKey, userID := v.userKey, v.userID
	v.mu.RUnlock()

	req, err := buildCipherRequest(key, base, old, it)
	if err != nil {
		return Item{}, err
	}
	// 新版服务器要求写入时声明密文是为哪个用户加密的；旧版忽略这个字段。
	req["encryptedFor"] = userID
	var raw json.RawMessage
	if it.ID == "" {
		raw, err = v.client.CreateCipher(ctx, req)
	} else {
		// 服务器只在它的修订时间比我们已知的晚 1 秒以上时才拒绝，1 秒之内的并发修改会被
		// 直接覆盖。所以写之前先读一次，修订时间对不上就当作冲突。剩下的空档只有这一读
		// 一写之间的几毫秒。
		if old.RevisionDate != "" {
			var cur struct {
				RevisionDate string `json:"revisionDate"`
			}
			curRaw, gerr := v.client.GetCipher(ctx, it.ID)
			if gerr != nil {
				v.noteUnavailable(gerr)
				return Item{}, gerr
			}
			if json.Unmarshal(curRaw, &cur) == nil && cur.RevisionDate != "" && !sameInstant(cur.RevisionDate, old.RevisionDate) {
				return Item{}, ErrConflict
			}
		}
		raw, err = v.client.UpdateCipher(ctx, it.ID, req)
	}
	if err != nil {
		v.noteUnavailable(err)
		return Item{}, err
	}
	saved := decryptItem(userKey, raw)
	if saved.ID == "" || saved.Unreadable != "" {
		return Item{}, errors.New("vault: 服务器返回的条目无法读取")
	}
	v.mu.Lock()
	if v.unlocked {
		v.items[saved.ID] = &saved
	}
	v.mu.Unlock()
	return copyItem(&saved), nil
}

// TrashItem 把条目移入回收站。
func (v *Vault) TrashItem(ctx context.Context, id string) error {
	v.reconnect(ctx)
	v.mu.RLock()
	err := v.writable()
	_, ok := v.items[id]
	v.mu.RUnlock()
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	if err := v.client.TrashCipher(ctx, id); err != nil {
		v.noteUnavailable(err)
		return err
	}
	v.mu.Lock()
	if it, ok := v.items[id]; ok {
		it.Deleted = true
	}
	v.mu.Unlock()
	return nil
}

// SaveFolder 新建（id 为空）或重命名文件夹。
func (v *Vault) SaveFolder(ctx context.Context, id, name string) (Folder, error) {
	v.reconnect(ctx)
	v.mu.RLock()
	err := v.writable()
	key := v.userKey
	v.mu.RUnlock()
	if err != nil {
		return Folder{}, err
	}
	encName, err := key.EncryptString(name)
	if err != nil {
		return Folder{}, err
	}
	var raw json.RawMessage
	if id == "" {
		raw, err = v.client.CreateFolder(ctx, encName)
	} else {
		raw, err = v.client.UpdateFolder(ctx, id, encName)
	}
	if err != nil {
		v.noteUnavailable(err)
		return Folder{}, err
	}
	var w struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &w); err != nil || w.ID == "" {
		return Folder{}, errors.New("vault: 服务器返回的文件夹无法读取")
	}
	f := Folder{ID: w.ID, Name: name}
	v.mu.Lock()
	v.folders = slices.DeleteFunc(v.folders, func(x Folder) bool { return x.ID == f.ID })
	v.folders = append(v.folders, f)
	slices.SortFunc(v.folders, func(a, b Folder) int { return cmp.Compare(a.Name, b.Name) })
	v.mu.Unlock()
	return f, nil
}

// DeleteFolder 删除文件夹，其中的条目变为无文件夹。
func (v *Vault) DeleteFolder(ctx context.Context, id string) error {
	v.reconnect(ctx)
	v.mu.RLock()
	err := v.writable()
	v.mu.RUnlock()
	if err != nil {
		return err
	}
	if err := v.client.DeleteFolder(ctx, id); err != nil {
		v.noteUnavailable(err)
		return err
	}
	v.mu.Lock()
	v.folders = slices.DeleteFunc(v.folders, func(x Folder) bool { return x.ID == id })
	for _, it := range v.items {
		if it.FolderID == id {
			it.FolderID = ""
		}
	}
	v.mu.Unlock()
	return nil
}

// noteUnavailable 在写入因为连不上而失败后调用：转为离线并记下原因。写请求不自动重试
// （可能已经到了服务器）；后台每隔一会儿会带着重试再同步，下一次写入之前也会先重连。
func (v *Vault) noteUnavailable(err error) {
	if isUnavailable(err) {
		v.mu.Lock()
		if v.unlocked {
			v.setOffline(err)
		}
		v.mu.Unlock()
	}
}

// sameInstant 比较两个时间戳是不是同一时刻。解析不了时按字符串比较。
func sameInstant(a, b string) bool {
	ta, ea := time.Parse(time.RFC3339Nano, a)
	tb, eb := time.Parse(time.RFC3339Nano, b)
	if ea != nil || eb != nil {
		return a == b
	}
	return ta.Equal(tb)
}
