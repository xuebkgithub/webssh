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
	// Task 是最近一次更新任务，没执行过任务时为空。
	Task *Task `json:"task,omitempty"`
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
	// HTTP 不为空时所有请求都用它（测试里用）；为空时按 Net 里的代理设置现建。
	HTTP *http.Client
	// Net 返回加速前缀和代理，每次检查、下载时读取；可为 nil。
	Net func() Net
	// Source 返回更新源，覆盖 BaseURL；可为 nil，返回空串时用 BaseURL。
	Source func() string
	// Asset 是清单里要下载的文件名，空表示当前平台的 Agent。Product 是请求头 User-Agent
	// 里的程序名，空表示 webssh-agent。Relay 的 update 命令用这两项取自己的程序。
	Asset   string
	Product string
	// Log 不为空时，每条日志都交给它一份（不管有没有任务在执行）。命令行里用来直接打印。
	Log func(level, msg string)
	// 以下三项在测试里替换。
	ExePath  string
	Restart  func(exe string) error
	SelfTest func(ctx context.Context, exe, wantVersion string) error
	// RestartDelay 是装好之后到重启之前的停顿，让界面来得及取走最后几条日志。
	RestartDelay time.Duration

	mu     sync.Mutex
	latest *Manifest
	staged string // 已下载文件的路径
	// goodSource 是上一次成功的来源，下一次先试它。
	goodSource string
	checked    time.Time
	lastErr    string
	// 以下是更新任务，见 task.go。
	task       *Task
	taskLoaded bool
	cancel     context.CancelFunc
	done       chan struct{}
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
		ExePath: exe, Restart: restart,
		RestartDelay: time.Second,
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
		RolledBack: u.loadState().RolledBack, Task: u.viewLocked(-1)}
	if u.latest != nil {
		i.Latest = u.latest.Version
		i.Available = Newer(u.latest.Version, u.Current)
	}
	return i
}

func (u *Updater) netSettings() Net {
	if u.Net != nil {
		return u.Net()
	}
	return Net{}
}

func (u *Updater) base() string {
	if u.Source != nil {
		if b := strings.TrimRight(strings.TrimSpace(u.Source()), "/"); b != "" {
			return b
		}
	}
	return u.BaseURL
}

func (u *Updater) client() (*http.Client, error) {
	if u.HTTP != nil {
		return u.HTTP, nil
	}
	return newClient(u.netSettings().Proxy)
}

func (u *Updater) userAgent() string {
	if u.Product != "" {
		return u.Product + "/" + u.Current
	}
	return "webssh-agent/" + u.Current
}

func (u *Updater) asset() string {
	if u.Asset != "" {
		return u.Asset
	}
	return LocalAssetName()
}

// Staged 返回已下载并校验过的新程序的路径，没有时是空串。
func (u *Updater) Staged() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.staged
}

// sources 排出这一次要试的来源，上一次成功的那个排在最前面。
func (u *Updater) sources() []source {
	srcs := sourcesFor(u.base(), u.netSettings().Mirrors)
	u.mu.Lock()
	good := u.goodSource
	u.mu.Unlock()
	for i, s := range srcs {
		if s.base == good && i > 0 {
			srcs = append([]source{s}, append(srcs[:i:i], srcs[i+1:]...)...)
			break
		}
	}
	return srcs
}

func (u *Updater) noteGood(s source) {
	u.mu.Lock()
	u.goodSource = s.base
	u.mu.Unlock()
}

// fetch 取一个小文件（清单、签名）。各个来源依次试，都不行才失败。
func (u *Updater) fetch(ctx context.Context, name string, limit int64) ([]byte, error) {
	client, err := u.client()
	if err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}
	srcs := u.sources()
	var last error
	for i, src := range srcs {
		b, err := fetchSmall(ctx, client, src.base+"/"+name, u.userAgent(), limit)
		if err == nil {
			if src.label != "" && name == "manifest.json" {
				u.logf(LevelInfo, "%s读到了版本清单", src.label)
			}
			u.noteGood(src)
			return b, nil
		}
		last = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if i+1 < len(srcs) {
			u.logf(LevelWarn, "%s下载 %s 失败（%v），改为%s", src.label, name, err, srcs[i+1].label)
		}
	}
	return nil, fmt.Errorf("update: 下载 %s 失败: %w", name, last)
}

// Check 下载并校验版本清单。只有签名正确、版本更高、且不在坏版本名单里的才算可用。
func (u *Updater) Check(ctx context.Context) (Info, error) {
	u.setPhase(PhaseCheck, true)
	u.logf(LevelInfo, "当前版本 %s，读取版本清单 %s/manifest.json", u.Current, u.base())
	if n := u.netSettings(); n.Proxy != "" && u.HTTP == nil {
		u.logf(LevelInfo, "经代理 %s", RedactProxy(n.Proxy))
	}
	m, err := u.check(ctx)
	if err == nil {
		if Newer(m.Version, u.Current) {
			u.logf(LevelInfo, "清单签名校验通过，发现新版本 %s", m.Version)
			u.setTarget(m.Version)
		} else {
			u.logf(LevelInfo, "清单签名校验通过，最新版本是 %s", m.Version)
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if err != nil {
		// 用户取消不算检查失败，不留在状态里。
		if !errors.Is(err, context.Canceled) {
			u.checked, u.lastErr = time.Now(), err.Error()
		}
		return u.infoLocked(), err
	}
	u.checked, u.lastErr = time.Now(), ""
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
		u.logf(LevelWarn, "版本 %s 之前安装失败过，跳过，等下一个版本", m.Version)
		m.Version = u.Current
	}
	return m, nil
}

// Download 下载当前平台的新版程序并核对大小和 SHA-256。没有新版本时什么也不做。
func (u *Updater) Download(ctx context.Context) error {
	u.mu.Lock()
	m, staged := u.latest, u.staged
	u.mu.Unlock()
	if m == nil || !Newer(m.Version, u.Current) {
		return nil
	}
	if staged != "" {
		u.logf(LevelInfo, "版本 %s 之前已经下载并校验过，不重复下载", m.Version)
		return nil
	}
	name := u.asset()
	f, ok := m.Files[name]
	if !ok || f.Size <= 0 || f.Size > 200<<20 {
		return u.fail(fmt.Errorf("update: 版本 %s 没有提供 %s", m.Version, name))
	}
	u.setPhase(PhaseDownload, true)
	u.setProgress(0, f.Size, 0)
	u.logf(LevelInfo, "下载 %s（%s）", name, formatBytes(float64(f.Size)))
	data, err := u.fetchFile(ctx, m.Version, name, f.Size)
	if err != nil {
		return u.fail(err)
	}
	u.setPhase(PhaseVerify, true)
	u.logf(LevelInfo, "核对文件大小和 SHA-256")
	sum := sha256.Sum256(data)
	if int64(len(data)) != f.Size || !strings.EqualFold(hex.EncodeToString(sum[:]), f.SHA256) {
		return u.fail(ErrBadFile)
	}
	u.logf(LevelInfo, "校验通过，sha256 %s", hex.EncodeToString(sum[:]))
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

// fetchFile 下载程序文件，边下边报告进度。size 是清单里写的大小，多一个字节都不收。
// 中断了就带着已经下到的部分接着下：先在同一个来源上重试，再换下一个来源。各个来源给的
// 应当是同一个文件，拼起来对不对由调用方用 SHA-256 核对。
func (u *Updater) fetchFile(ctx context.Context, version, name string, size int64) ([]byte, error) {
	client, err := u.client()
	if err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}
	srcs := u.sources()
	data := make([]byte, 0, size)
	start := time.Now()
	markT, markN, logT, speed := start, 0, start, 0.0
	// 读一段响应体，接在 data 后面。
	read := func(body io.Reader) error {
		chunk := make([]byte, 64<<10)
		for {
			n, err := body.Read(chunk)
			data = append(data, chunk[:n]...)
			if int64(len(data)) > size {
				return errTooBig
			}
			// 字节数每读一块就更新；速度按不短于 400 毫秒的窗口算，免得跳得太厉害。
			now := time.Now()
			window := now.Sub(markT) >= 400*time.Millisecond
			if window {
				speed = float64(len(data)-markN) / now.Sub(markT).Seconds()
				markT, markN = now, len(data)
			}
			u.setProgress(int64(len(data)), size, speed)
			if window && now.Sub(logT) >= 3*time.Second {
				logT = now
				u.logf(LevelInfo, "已下载 %s / %s（%d%%），%s/s", formatBytes(float64(len(data))),
					formatBytes(float64(size)), int64(len(data))*100/size, formatBytes(speed))
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	// 一次请求：从 data 现在的长度接着取。
	once := func(src source) error {
		resp, err := get(ctx, client, fileBase(src.base, version)+"/"+name, u.userAgent(), int64(len(data)))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusOK:
			// 服务器不认 Range（或者本来就是从头取）：从头来。
			data = data[:0]
			markN = 0
		case resp.StatusCode == http.StatusPartialContent && len(data) > 0:
		default:
			return fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return read(resp.Body)
	}
	var last error
	for i, src := range srcs {
		for attempt := 0; attempt <= fileRetries; attempt++ {
			if int64(len(data)) == size {
				break
			}
			if attempt > 0 {
				u.logf(LevelWarn, "下载中断（%v），从 %s 处接着下，第 %d 次重试", last, formatBytes(float64(len(data))), attempt)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(retryPause):
				}
			}
			if last = once(src); last == nil {
				break
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(last, errTooBig) {
				return nil, fmt.Errorf("update: %s 超过大小上限", name)
			}
		}
		if int64(len(data)) == size || last == nil {
			u.noteGood(src)
			last = nil
			break
		}
		if i+1 < len(srcs) {
			u.logf(LevelWarn, "%s下载 %s 失败（%v），改为%s", src.label, name, last, srcs[i+1].label)
		}
	}
	if last != nil {
		return nil, fmt.Errorf("update: 下载 %s 失败: %w", name, last)
	}
	took := time.Since(start)
	avg := float64(len(data)) / max(took.Seconds(), 0.001)
	u.setProgress(int64(len(data)), size, avg)
	u.logf(LevelInfo, "下载完成，用时 %s，平均 %s/s", took.Round(100*time.Millisecond), formatBytes(avg))
	return data, nil
}

var errTooBig = errors.New("超过大小上限")

func (u *Updater) fail(err error) error {
	// 用户取消不算出错，不留在状态里。
	if errors.Is(err, context.Canceled) {
		return err
	}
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
	u.setPhase(PhaseSelfTest, true)
	u.logf(LevelInfo, "安装前自检：运行新版本 %s，确认它能读配置、能监听端口", m.Version)
	if err := u.SelfTest(ctx, staged, m.Version); err != nil {
		if ctx.Err() != nil {
			// 自检是被取消或超时打断的，不能据此认定这个版本是坏的。
			return ctx.Err()
		}
		s := u.loadState()
		s.Bad = append(s.Bad, m.Version)
		u.saveState(s)
		os.Remove(staged)
		u.mu.Lock()
		u.staged, u.latest = "", nil
		u.mu.Unlock()
		return u.fail(fmt.Errorf("update: 版本 %s 自检失败，没有安装: %w", m.Version, err))
	}
	u.logf(LevelInfo, "自检通过")
	// 从这里开始改动程序文件，不能再取消。
	u.setPhase(PhaseBackup, false)
	if err := ctx.Err(); err != nil {
		return err
	}
	backup := filepath.Join(u.DataDir, "previous", filepath.Base(u.ExePath))
	u.logf(LevelInfo, "备份当前程序 %s 到 %s", u.Current, backup)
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
	u.setPhase(PhaseSwap, false)
	u.logf(LevelInfo, "替换程序文件 %s", u.ExePath)
	if err := swap(staged, u.ExePath); err != nil {
		s.Pending = nil
		u.saveState(s)
		return u.fail(fmt.Errorf("update: 替换程序失败: %w", err))
	}
	u.setPhase(PhaseRestart, false)
	u.logf(LevelInfo, "程序已替换，重启 Agent，所有终端会话会断开")
	time.Sleep(u.RestartDelay)
	if err := u.Restart(u.ExePath); err != nil {
		return u.fail(fmt.Errorf("update: 重启失败: %w", err))
	}
	return nil
}

// Startup 在程序启动时调用。如果上次更新后的新版本一直没能确认健康，
// 换回上一版并重启（成功时不返回）。
func (u *Updater) Startup() error {
	u.resumeTask()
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
	u.logf(LevelError, "新版本 %s 连续 %d 次没能正常运行，换回 %s", p.To, maxStartAttempts, p.From)
	u.endTask(StateFailed, fmt.Sprintf("新版本 %s 无法正常运行，已回滚到 %s", p.To, p.From))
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
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.runningLocked() && u.task.Phase == PhaseConfirm {
		u.appendLogLocked(LevelSuccess, fmt.Sprintf("新版本 %s 运行正常，更新完成", u.Current))
		u.finishLocked(StateSucceeded, "")
	}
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
