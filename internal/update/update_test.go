package update

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fixture 是一个假的更新源和一个假的"正在运行的程序"。
type fixture struct {
	t        *testing.T
	priv     ed25519.PrivateKey
	files    map[string][]byte
	u        *Updater
	restarts int
	selfTest error
	// gate 不为空时，程序文件只发出一半，等它关闭后才发完。
	gate chan struct{}
}

func newFixture(t *testing.T, current string) *fixture {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	f := &fixture{t: t, priv: priv, files: map[string][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := f.files[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if f.gate != nil && r.URL.Path == "/"+LocalAssetName() {
			w.Write(b[:len(b)/2])
			w.(http.Flusher).Flush()
			select {
			case <-f.gate:
			case <-r.Context().Done():
				return
			}
			b = b[len(b)/2:]
		}
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	// 先于关服务器执行：不管测试怎么结束，都放开还卡在半路的下载。
	t.Cleanup(func() { f.u.Cancel(); f.u.Wait() })
	dir := t.TempDir()
	exe := filepath.Join(dir, "bin", "agent")
	os.MkdirAll(filepath.Dir(exe), 0o755)
	os.WriteFile(exe, []byte("binary "+current), 0o755)
	f.u = &Updater{Current: current, BaseURL: srv.URL, DataDir: filepath.Join(dir, "data"), Pub: pub,
		HTTP: srv.Client(), ExePath: exe,
		Restart:  func(string) error { f.restarts++; return nil },
		SelfTest: func(context.Context, string, string) error { return f.selfTest },
	}
	os.MkdirAll(f.u.DataDir, 0o700)
	return f
}

// publish 发布一个版本：程序内容为 "binary <版本>"。
func (f *fixture) publish(version string) {
	bin := []byte("binary " + version)
	sum := sha256.Sum256(bin)
	m := Manifest{Version: version, Protocol: 1, Files: map[string]File{
		LocalAssetName(): {SHA256: hex.EncodeToString(sum[:]), Size: int64(len(bin))}}}
	data, _ := json.Marshal(m)
	f.files["manifest.json"] = data
	f.files["manifest.json.sig"] = Sign(f.priv, data)
	f.files[LocalAssetName()] = bin
}

func (f *fixture) exe() string {
	b, _ := os.ReadFile(f.u.ExePath)
	return string(b)
}

func TestNewer(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"1.2.3", "1.2.2", true}, {"v1.10.0", "1.9.9", true}, {"2.0.0", "1.99.99", true},
		{"1.2.3", "1.2.3", false}, {"1.2.2", "1.2.3", false},
		{"1.2.3", "dev", false}, {"dev", "1.2.3", false}, {"1.2", "1.1.0", false}, {"1.2.x", "1.0.0", false},
	}
	for _, c := range cases {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%q,%q)=%v", c.a, c.b, got)
		}
	}
}

// A14：发现新版本，下载、校验、替换、重启。
func TestUpdateHappyPath(t *testing.T) {
	f := newFixture(t, "1.0.0")
	f.publish("1.1.0")
	ctx := context.Background()
	info, err := f.u.Check(ctx)
	if err != nil || !info.Available || info.Latest != "1.1.0" || info.Staged {
		t.Fatalf("%+v %v", info, err)
	}
	if err := f.u.Download(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.u.Info().Staged || f.exe() != "binary 1.0.0" {
		t.Fatal("下载后应处于待安装状态，程序还没被替换")
	}
	if err := f.u.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if f.exe() != "binary 1.1.0" || f.restarts != 1 {
		t.Fatalf("程序应已替换并重启: %q restarts=%d", f.exe(), f.restarts)
	}
	backup, _ := os.ReadFile(filepath.Join(f.u.DataDir, "previous", "agent"))
	if string(backup) != "binary 1.0.0" {
		t.Fatal("上一版应保留在数据目录")
	}

	// 新版本启动并确认健康。
	f.u.Current = "1.1.0"
	if err := f.u.Startup(); err != nil || f.restarts != 1 {
		t.Fatal("健康的新版本不应回滚")
	}
	f.u.Confirm()
	if f.u.loadState().Pending != nil {
		t.Fatal("确认后应结束这次更新")
	}
	if info, _ := f.u.Check(ctx); info.Available {
		t.Fatal("已是最新版本")
	}
}

// 版本不更高时不安装，防止被降级。
func TestNoDowngrade(t *testing.T) {
	f := newFixture(t, "2.0.0")
	f.publish("1.9.0")
	info, err := f.u.Check(context.Background())
	if err != nil || info.Available {
		t.Fatalf("%+v %v", info, err)
	}
	if err := f.u.Download(context.Background()); err != nil || f.u.Info().Staged {
		t.Fatal("旧版本不应下载")
	}
	if f.u.Apply(context.Background()) == nil {
		t.Fatal("没有新版本时安装应报错")
	}
}

// A15：篡改清单或程序文件，校验失败，不安装。
func TestTampering(t *testing.T) {
	ctx := context.Background()

	f := newFixture(t, "1.0.0")
	f.publish("1.1.0")
	f.files["manifest.json"] = []byte(strings.Replace(string(f.files["manifest.json"]), "1.1.0", "9.9.9", 1))
	if _, err := f.u.Check(ctx); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("清单被改应校验失败，得到 %v", err)
	}
	if f.u.Info().Available {
		t.Fatal("校验失败的清单不应被采用")
	}

	f = newFixture(t, "1.0.0")
	f.publish("1.1.0")
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	f.files["manifest.json.sig"] = Sign(other, f.files["manifest.json"])
	if _, err := f.u.Check(ctx); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("别的私钥签的清单应被拒绝，得到 %v", err)
	}

	f = newFixture(t, "1.0.0")
	f.publish("1.1.0")
	f.files[LocalAssetName()] = []byte("binary 6.6.6")
	if _, err := f.u.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.u.Download(ctx); !errors.Is(err, ErrBadFile) {
		t.Fatalf("程序文件被改应校验失败，得到 %v", err)
	}
	if f.u.Info().Staged || f.exe() != "binary 1.0.0" {
		t.Fatal("被改的文件不应进入待安装状态")
	}

	f = newFixture(t, "1.0.0")
	f.publish("1.1.0")
	f.u.Pub = nil
	if _, err := f.u.Check(ctx); !errors.Is(err, ErrNoPublicKey) {
		t.Fatalf("没有公钥时不应接受更新，得到 %v", err)
	}
}

// A16 第一层：新程序自检不过，不安装，这个版本不再重试。
func TestSelfTestFailure(t *testing.T) {
	f := newFixture(t, "1.0.0")
	f.publish("1.1.0")
	ctx := context.Background()
	f.u.Check(ctx)
	f.u.Download(ctx)
	f.selfTest = errors.New("exit status 2")
	if err := f.u.Apply(ctx); err == nil {
		t.Fatal("自检失败应报错")
	}
	if f.exe() != "binary 1.0.0" || f.restarts != 0 {
		t.Fatal("自检失败时不应替换程序")
	}
	f.selfTest = nil
	if info, _ := f.u.Check(ctx); info.Available {
		t.Fatal("坏版本不应再被提供")
	}
	// 之后发布的修复版本可以正常更新。
	f.publish("1.1.1")
	if info, _ := f.u.Check(ctx); !info.Available || info.Latest != "1.1.1" {
		t.Fatalf("%+v", info)
	}
}

// A16 第二层：装上以后新版本反复起不来，自动换回上一版。
func TestRollbackAfterCrashLoop(t *testing.T) {
	f := newFixture(t, "1.0.0")
	f.publish("1.1.0")
	ctx := context.Background()
	f.u.Check(ctx)
	f.u.Download(ctx)
	if err := f.u.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	// 新版本每次启动都在确认健康之前崩溃。
	f.u.Current = "1.1.0"
	for i := 0; i < maxStartAttempts; i++ {
		if err := f.u.Startup(); err != nil || f.exe() != "binary 1.1.0" {
			t.Fatalf("第 %d 次启动不应回滚", i+1)
		}
	}
	if err := f.u.Startup(); err != nil {
		t.Fatal(err)
	}
	if f.exe() != "binary 1.0.0" || f.restarts != 2 {
		t.Fatalf("应已回滚并重启: %q restarts=%d", f.exe(), f.restarts)
	}
	// 回到旧版本后：不再重试这个坏版本，并告知用户。
	f.u.Current = "1.0.0"
	if err := f.u.Startup(); err != nil {
		t.Fatal(err)
	}
	info, _ := f.u.Check(ctx)
	if info.Available || info.RolledBack != "1.1.0" {
		t.Fatalf("%+v", info)
	}
}

// waitTask 等任务满足条件，返回当时的任务（带全部日志）。
func (f *fixture) waitTask(ok func(*Task) bool) *Task {
	f.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if t := f.u.Snapshot(0).Task; t != nil && ok(t) {
			return t
		}
	}
	f.t.Fatalf("等不到预期的任务状态: %+v", f.u.Snapshot(0).Task)
	return nil
}

// reopen 模拟进程重启：同一个数据目录和程序文件，换一个更新器。
func (f *fixture) reopen(current string) {
	old := f.u
	f.u = &Updater{Current: current, BaseURL: old.BaseURL, DataDir: old.DataDir, Pub: old.Pub, HTTP: old.HTTP,
		ExePath: old.ExePath, Restart: old.Restart, SelfTest: old.SelfTest}
}

// 检查任务：进度来自真实的下载字节数，日志按序号增量读取，结束后新版本待安装。
func TestTaskCheckProgressAndLogs(t *testing.T) {
	f := newFixture(t, "1.0.0")
	f.publish("1.1.0")
	f.gate = make(chan struct{})
	if err := f.u.Start(TaskCheck); err != nil {
		t.Fatal(err)
	}
	if err := f.u.Start(TaskCheck); !errors.Is(err, ErrBusy) {
		t.Fatalf("同时只能有一个任务，得到 %v", err)
	}
	mid := f.waitTask(func(k *Task) bool { return k.Phase == PhaseDownload && k.BytesDone > 0 })
	if mid.State != StateRunning || mid.To != "1.1.0" || !mid.Cancelable || mid.Percent == nil || *mid.Percent <= 0 || *mid.Percent >= 100 {
		t.Fatalf("下载到一半的任务不对: %+v", mid)
	}
	if f.u.Info().Task.Logs != nil {
		t.Fatal("状态里的任务不带日志")
	}
	close(f.gate)
	f.u.Wait()
	done := f.u.Snapshot(0).Task
	if done.State != StateSucceeded || done.Percent == nil || *done.Percent != 100 || done.EndedAt.IsZero() || !f.u.Info().Staged {
		t.Fatalf("%+v", done)
	}
	for i, e := range done.Logs {
		if e.Seq != i+1 || e.Time.IsZero() || e.Msg == "" {
			t.Fatalf("日志序号应连续: %+v", done.Logs)
		}
	}
	rest := f.u.Snapshot(mid.LastSeq).Task.Logs
	if len(rest) != done.LastSeq-mid.LastSeq || rest[0].Seq != mid.LastSeq+1 {
		t.Fatalf("增量日志不对: 从 %d 起得到 %+v", mid.LastSeq, rest)
	}

	// 已是最新版本时任务直接成功，没有可算的下载进度以外的东西。
	f = newFixture(t, "1.1.0")
	f.publish("1.1.0")
	f.u.Start(TaskCheck)
	f.u.Wait()
	if k := f.u.Snapshot(0).Task; k.State != StateSucceeded || k.To != "" || f.u.Info().Staged {
		t.Fatalf("%+v", k)
	}
	if err := f.u.Start(TaskInstall); !errors.Is(err, ErrNotStaged) {
		t.Fatalf("没有下载好的版本不能安装，得到 %v", err)
	}
}

// 取消：下载中途取消不留下任何东西，也不算出错；之后可以重试。
func TestTaskCancelAndRetry(t *testing.T) {
	f := newFixture(t, "1.0.0")
	f.publish("1.1.0")
	f.gate = make(chan struct{})
	if err := f.u.Cancel(); !errors.Is(err, ErrNotCancelable) {
		t.Fatalf("没有任务时取消应报错，得到 %v", err)
	}
	f.u.Start(TaskCheck)
	f.waitTask(func(k *Task) bool { return k.Phase == PhaseDownload && k.BytesDone > 0 })
	if err := f.u.Cancel(); err != nil {
		t.Fatal(err)
	}
	f.u.Wait()
	info := f.u.Snapshot(0)
	if info.Task.State != StateCanceled || info.Task.Cancelable || info.Staged || info.Error != "" {
		t.Fatalf("%+v %+v", info, info.Task)
	}
	if _, err := os.Stat(filepath.Join(f.u.DataDir, "update")); !os.IsNotExist(err) {
		t.Fatal("取消后不应留下下载的文件")
	}
	close(f.gate)
	first := info.Task.ID
	if err := f.u.Start(TaskCheck); err != nil {
		t.Fatal(err)
	}
	f.u.Wait()
	if k := f.u.Snapshot(0).Task; k.ID == first || k.State != StateSucceeded || !f.u.Info().Staged {
		t.Fatalf("重试应成功: %+v", k)
	}
}

// 自检被取消打断时，不能把这个版本记成坏版本。
func TestTaskCancelDuringSelfTest(t *testing.T) {
	f := newFixture(t, "1.0.0")
	f.publish("1.1.0")
	f.u.Start(TaskCheck)
	f.u.Wait()
	f.u.SelfTest = func(ctx context.Context, _, _ string) error { <-ctx.Done(); return ctx.Err() }
	f.u.Start(TaskInstall)
	f.waitTask(func(k *Task) bool { return k.Phase == PhaseSelfTest && k.LastSeq > 0 })
	if err := f.u.Cancel(); err != nil {
		t.Fatal(err)
	}
	f.u.Wait()
	if k := f.u.Snapshot(0).Task; k.State != StateCanceled || f.exe() != "binary 1.0.0" || f.restarts != 0 {
		t.Fatalf("%+v", k)
	}
	if !f.u.Info().Staged || len(f.u.loadState().Bad) != 0 {
		t.Fatal("取消后新版本应仍待安装，且不进坏版本名单")
	}
}

// 安装任务跨一次重启：重启后的进程接着同一个任务，历史日志都在，确认健康后才算成功。
func TestTaskInstallAcrossRestart(t *testing.T) {
	f := newFixture(t, "1.0.0")
	f.publish("1.1.0")
	f.u.Start(TaskCheck)
	f.u.Wait()
	if err := f.u.Start(TaskInstall); err != nil {
		t.Fatal(err)
	}
	f.u.Wait()
	before := f.u.Snapshot(0).Task
	if before.State != StateRunning || before.Phase != PhaseRestart || before.Cancelable || before.Percent != nil || f.restarts != 1 {
		t.Fatalf("%+v", before)
	}
	if err := f.u.Cancel(); !errors.Is(err, ErrNotCancelable) {
		t.Fatal("开始改动程序之后不能取消")
	}

	f.reopen("1.1.0")
	if err := f.u.Startup(); err != nil {
		t.Fatal(err)
	}
	k := f.u.Snapshot(0).Task
	if k.ID != before.ID || k.State != StateRunning || k.Phase != PhaseConfirm || len(k.Logs) != before.LastSeq+1 {
		t.Fatalf("重启后应接着原来的任务: %+v", k)
	}
	if err := f.u.Start(TaskCheck); !errors.Is(err, ErrBusy) {
		t.Fatal("确认健康之前不能开始新任务")
	}
	f.u.Confirm()
	if k = f.u.Snapshot(0).Task; k.State != StateSucceeded || k.From != "1.0.0" || k.To != "1.1.0" {
		t.Fatalf("%+v", k)
	}
}

// 回滚：新版本反复起不来，任务以失败结束，回到旧版本后还能看到原因。
func TestTaskFailsOnRollback(t *testing.T) {
	f := newFixture(t, "1.0.0")
	f.publish("1.1.0")
	f.u.Start(TaskCheck)
	f.u.Wait()
	f.u.Start(TaskInstall)
	f.u.Wait()
	for i := 0; i <= maxStartAttempts; i++ {
		f.reopen("1.1.0")
		if err := f.u.Startup(); err != nil {
			t.Fatal(err)
		}
	}
	f.reopen("1.0.0")
	f.u.Startup()
	k := f.u.Snapshot(0).Task
	if k.State != StateFailed || !strings.Contains(k.Error, "回滚") || f.exe() != "binary 1.0.0" {
		t.Fatalf("%+v", k)
	}
	if last := k.Logs[len(k.Logs)-1]; last.Level != LevelError {
		t.Fatalf("最后一条应是错误日志: %+v", last)
	}
}

// 进程在下载途中退出：重新启动后任务标成失败，可以重试。
func TestTaskInterruptedByExit(t *testing.T) {
	f := newFixture(t, "1.0.0")
	f.publish("1.1.0")
	f.gate = make(chan struct{})
	f.u.Start(TaskCheck)
	f.waitTask(func(k *Task) bool { return k.Phase == PhaseDownload && k.BytesDone > 0 })
	old := f.u
	f.reopen("1.0.0")
	f.u.Startup()
	if k := f.u.Snapshot(0).Task; k.State != StateFailed {
		t.Fatalf("%+v", k)
	}
	old.Cancel()
	old.Wait()
}

// Relay 的 update 命令用同一个更新器取自己的程序：清单里另一个文件名，日志直接交给调用方。
func TestOtherAsset(t *testing.T) {
	f := newFixture(t, "1.0.0")
	f.publish("1.1.0")
	bin := []byte("relay 1.1.0")
	sum := sha256.Sum256(bin)
	var m Manifest
	json.Unmarshal(f.files["manifest.json"], &m)
	m.Files["webssh-relay-linux-amd64"] = File{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(bin))}
	data, _ := json.Marshal(m)
	f.files["manifest.json"] = data
	f.files["manifest.json.sig"] = Sign(f.priv, data)
	f.files["webssh-relay-linux-amd64"] = bin

	var logs []string
	f.u.Asset, f.u.Product = "webssh-relay-linux-amd64", "webssh-relay"
	f.u.Log = func(_, msg string) { logs = append(logs, msg) }
	if f.u.userAgent() != "webssh-relay/1.0.0" {
		t.Fatal(f.u.userAgent())
	}
	ctx := context.Background()
	if info, err := f.u.Check(ctx); err != nil || !info.Available {
		t.Fatalf("%+v %v", info, err)
	}
	if f.u.Staged() != "" {
		t.Fatal("还没下载")
	}
	if err := f.u.Download(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f.u.Staged())
	if string(got) != "relay 1.1.0" || filepath.Base(f.u.Staged()) != "webssh-relay-linux-amd64" {
		t.Fatalf("下载到的不是 Relay 的程序: %q %s", got, f.u.Staged())
	}
	if len(logs) == 0 {
		t.Fatal("没有任务在执行时，日志也应交给 Log")
	}

	// 清单里没有这个文件时报错，不去下别的。
	f.u.Asset = "webssh-relay-linux-riscv64"
	f.u.staged = ""
	if err := f.u.Download(ctx); err == nil {
		t.Fatal("清单里没有的文件应报错")
	}
}
