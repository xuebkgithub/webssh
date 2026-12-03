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
)

// fixture 是一个假的更新源和一个假的"正在运行的程序"。
type fixture struct {
	t        *testing.T
	priv     ed25519.PrivateKey
	files    map[string][]byte
	u        *Updater
	restarts int
	selfTest error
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
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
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
