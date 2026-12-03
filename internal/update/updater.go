package update

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// maxStartAttempts 是新版本启动后未能确认健康的最多次数，超过就回滚。
const maxStartAttempts = 2

// Info 是更新状态，供界面显示。
type Info struct {
	Current   string    `json:"current"`
	Latest    string    `json:"latest,omitempty"`
	Available bool      `json:"available"` // 有更高的版本
	Staged    bool      `json:"staged"`    // 已下载并校验，重启即可生效
	CheckedAt time.Time `json:"checkedAt,omitzero"`
	Error     string    `json:"error,omitempty"`
	// RolledBack 非空表示上次更新到这个版本失败，已回滚。
	RolledBack string `json:"rolledBack,omitempty"`
}

type pending struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Backup   string `json:"backup"`
	Attempts int    `json:"attempts"`
}

// state 保存在数据目录的 update-state.json。
type state struct {
	Pending    *pending `json:"pending,omitempty"`
	Bad        []string `json:"bad,omitempty"` // 装过但起不来的版本，不再重试
	RolledBack string   `json:"rolledBack,omitempty"`
}

// Updater 检查并安装新版本。
type Updater struct {
	Current string // 当前版本号
	BaseURL string // 更新源，下面有 manifest.json、manifest.json.sig 和各平台的程序文件
	DataDir string
	Pub     ed25519.PublicKey
	HTTP    *http.Client
	// 以下三项在测试里替换。
	ExePath  string
	Restart  func(exe string) error
	SelfTest func(ctx context.Context, exe, wantVersion string) error

	mu      sync.Mutex
	latest  *Manifest
	staged  string // 已下载文件的路径
	checked time.Time
	lastErr string
}

// New 创建更新器。baseURL 为空时使用默认更新源。
func New(current, baseURL, dataDir string) (*Updater, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	u := &Updater{
		Current: current, BaseURL: strings.TrimRight(baseURL, "/"), DataDir: dataDir,
		HTTP: &http.Client{Timeout: 10 * time.Minute}, ExePath: exe, Restart: restart,
	}
	u.SelfTest = func(ctx context.Context, exe, want string) error { return runSelfTest(ctx, exe, want, dataDir) }
	// 没有公钥时照常运行，只是所有检查都会报错。
	u.Pub, _ = ParsePublicKey(PublicKey)
	return u, nil
}

func (u *Updater) statePath() string { return filepath.Join(u.DataDir, "update-state.json") }

func (u *Updater) loadState() state {
	var s state
	if b, err := os.ReadFile(u.statePath()); err == nil {
		json.Unmarshal(b, &s)
	}
	return s
}

func (u *Updater) saveState(s state) error {
	b, _ := json.MarshalIndent(s, "", "  ")
	tmp := u.statePath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, u.statePath())
}

// Info 返回当前的更新状态。
func (u *Updater) Info() Info {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.infoLocked()
}

func (u *Updater) infoLocked() Info {
	i := Info{Current: u.Current, CheckedAt: u.checked, Error: u.lastErr, Staged: u.staged != "",
		RolledBack: u.loadState().RolledBack}
	if u.latest != nil {
		i.Latest = u.latest.Version
		i.Available = Newer(u.latest.Version, u.Current)
	}
	return i
}

func (u *Updater) fetch(ctx context.Context, name string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.BaseURL+"/"+name, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "webssh-agent/"+u.Current)
	resp, err := u.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("update: 下载 %s 失败: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("update: 下载 %s 失败: HTTP %d", name, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("update: %s 超过大小上限", name)
	}
	return b, nil
}

// Check 下载并校验版本清单。只有签名正确、版本更高、且不在坏版本名单里的才算可用。
func (u *Updater) Check(ctx context.Context) (Info, error) {
	m, err := u.check(ctx)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.checked = time.Now()
	if err != nil {
		u.lastErr = err.Error()
		return u.infoLocked(), err
	}
	u.lastErr = ""
	if u.latest == nil || u.latest.Version != m.Version {
		u.staged = ""
	}
	u.latest = m
	return u.infoLocked(), nil
}

func (u *Updater) check(ctx context.Context) (*Manifest, error) {
	if u.Pub == nil {
		return nil, ErrNoPublicKey
	}
	data, err := u.fetch(ctx, "manifest.json", 1<<20)
	if err != nil {
		return nil, err
	}
	sig, err := u.fetch(ctx, "manifest.json.sig", 4096)
	if err != nil {
		return nil, err
	}
	m, err := VerifyManifest(u.Pub, data, sig)
	if err != nil {
		return nil, err
	}
	if slices.Contains(u.loadState().Bad, m.Version) {
		// 这个版本装过但起不来。当作没有新版本，等下一个版本。
		m.Version = u.Current
	}
	return m, nil
}

// Download 下载当前平台的新版程序并核对大小和 SHA-256。没有新版本时什么也不做。
func (u *Updater) Download(ctx context.Context) error {
	u.mu.Lock()
	m, staged := u.latest, u.staged
	u.mu.Unlock()
	if m == nil || !Newer(m.Version, u.Current) || staged != "" {
		return nil
	}
	name := LocalAssetName()
	f, ok := m.Files[name]
	if !ok || f.Size <= 0 || f.Size > 200<<20 {
		return fmt.Errorf("update: 版本 %s 没有提供 %s", m.Version, name)
	}
	data, err := u.fetch(ctx, name, f.Size)
	if err != nil {
		return u.fail(err)
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != f.Size || !strings.EqualFold(hex.EncodeToString(sum[:]), f.SHA256) {
		return u.fail(ErrBadFile)
	}
	dir := filepath.Join(u.DataDir, "update")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return u.fail(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o755); err != nil {
		return u.fail(err)
	}
	u.mu.Lock()
	u.staged, u.lastErr = path, ""
	u.mu.Unlock()
	return nil
}

func (u *Updater) fail(err error) error {
	u.mu.Lock()
	u.lastErr = err.Error()
	u.mu.Unlock()
	return err
}

// Apply 安装已下载的版本并重启。安装前先让新程序自检；自检不过就不安装，
// 并把这个版本记为坏版本。成功时这个函数不会返回（进程已被替换）。
func (u *Updater) Apply(ctx context.Context) error {
	u.mu.Lock()
	m, staged := u.latest, u.staged
	u.mu.Unlock()
	if m == nil || staged == "" {
		return errors.New("update: 没有已下载的新版本")
	}
	if err := u.SelfTest(ctx, staged, m.Version); err != nil {
		s := u.loadState()
		s.Bad = append(s.Bad, m.Version)
		u.saveState(s)
		os.Remove(staged)
		u.mu.Lock()
		u.staged, u.latest = "", nil
		u.mu.Unlock()
		return u.fail(fmt.Errorf("update: 版本 %s 自检失败，没有安装: %w", m.Version, err))
	}
	backup := filepath.Join(u.DataDir, "previous", filepath.Base(u.ExePath))
	if err := os.MkdirAll(filepath.Dir(backup), 0o700); err != nil {
		return u.fail(err)
	}
	if err := copyFile(u.ExePath, backup); err != nil {
		return u.fail(fmt.Errorf("update: 备份当前程序失败: %w", err))
	}
	s := u.loadState()
	s.Pending = &pending{From: u.Current, To: m.Version, Backup: backup}
	s.RolledBack = ""
	if err := u.saveState(s); err != nil {
		return u.fail(err)
	}
	if err := swap(staged, u.ExePath); err != nil {
		s.Pending = nil
		u.saveState(s)
		return u.fail(fmt.Errorf("update: 替换程序失败: %w", err))
	}
	return u.Restart(u.ExePath)
}

// Startup 在程序启动时调用。如果上次更新后的新版本一直没能确认健康，
// 换回上一版并重启（成功时不返回）。
func (u *Updater) Startup() error {
	s := u.loadState()
	p := s.Pending
	if p == nil {
		return nil
	}
	if p.To != u.Current {
		// 正在运行的不是那次更新的目标版本（替换没成功，或已经回滚）。
		s.Pending = nil
		return u.saveState(s)
	}
	p.Attempts++
	if p.Attempts <= maxStartAttempts {
		return u.saveState(s)
	}
	s.Pending = nil
	s.Bad = append(s.Bad, p.To)
	s.RolledBack = p.To
	if err := u.saveState(s); err != nil {
		return err
	}
	if err := swap(p.Backup, u.ExePath); err != nil {
		return fmt.Errorf("update: 回滚到 %s 失败: %w", p.From, err)
	}
	return u.Restart(u.ExePath)
}

// Confirm 在新版本确认健康后调用：结束这次更新，清理下载的文件。
func (u *Updater) Confirm() {
	s := u.loadState()
	if s.Pending != nil {
		s.Pending = nil
		u.saveState(s)
	}
	os.RemoveAll(filepath.Join(u.DataDir, "update"))
	os.Remove(u.ExePath + ".old")
}

// swap 把 src 的内容装到 dst（正在运行的程序）。
func swap(src, dst string) error {
	tmp := dst + ".new"
	if err := copyFile(src, tmp); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		os.Remove(tmp)
		return err
	}
	if runtime.GOOS == "windows" {
		// 运行中的程序不能覆盖，但可以改名。
		old := dst + ".old"
		os.Remove(old)
		if err := os.Rename(dst, old); err != nil {
			os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, dst); err != nil {
			os.Rename(old, dst)
			return err
		}
		return nil
	}
	// 同目录内改名是原子的。
	return os.Rename(tmp, dst)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	return out.Close()
}

// runSelfTest 运行新程序的自检：它要能读配置、能监听端口，并报出预期的版本号。
func runSelfTest(ctx context.Context, exe, wantVersion, dataDir string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-selftest")
	cmd.Env = append(os.Environ(), "WEBSSH_DATA="+dataDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %.200s", err, out)
	}
	got, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "selftest ok ")
	if !ok || strings.TrimPrefix(got, "v") != strings.TrimPrefix(wantVersion, "v") {
		return fmt.Errorf("自检输出不符: %.200q", out)
	}
	return nil
}
