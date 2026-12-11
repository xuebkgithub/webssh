package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSvc 是 serviceOps 的替身：不碰系统的自启注册。
type fakeSvc struct {
	program   string
	calls     []string
	installed string
}

func (f *fakeSvc) ProgramPath() (string, error) { return f.program, nil }
func (f *fakeSvc) Stop()                        { f.calls = append(f.calls, "stop") }
func (f *fakeSvc) Install(exe, dataDir string) (string, error) {
	f.calls = append(f.calls, "install")
	f.installed = exe
	return "已注册自启 " + exe, nil
}
func (f *fakeSvc) Uninstall() (string, error) {
	f.calls = append(f.calls, "uninstall")
	return "已移除自启", nil
}

func withFake(t *testing.T) *fakeSvc {
	t.Helper()
	f := &fakeSvc{program: filepath.Join(t.TempDir(), "bin", "webssh-client")}
	oldSvc, oldPre := svc, precheck
	svc, precheck = f, func() error { return nil }
	t.Cleanup(func() { svc, precheck = oldSvc, oldPre })
	return f
}

func runCmd(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestSelftest(t *testing.T) {
	data := t.TempDir()
	code, out, errs := runCmd("-selftest", "-data", data)
	if code != 0 || strings.TrimSpace(out) != "selftest ok "+version {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	// WEBSSH_DATA 覆盖默认目录。
	t.Setenv("WEBSSH_DATA", data)
	if code, out, _ := runCmd("-selftest"); code != 0 || !strings.HasPrefix(out, "selftest ok") {
		t.Fatalf("env: code=%d out=%q", code, out)
	}
	// 配置损坏时自检失败。
	bad := t.TempDir()
	mustWrite(t, filepath.Join(bad, "client.json"), "{oops")
	if code, _, _ := runCmd("-selftest", "-data", bad); code == 0 {
		t.Fatal("损坏的配置应自检失败")
	}
}

func TestVersion(t *testing.T) {
	for _, a := range []string{"version", "-version"} {
		if code, out, _ := runCmd(a); code != 0 || strings.TrimSpace(out) != version {
			t.Fatalf("%s: code=%d out=%q", a, code, out)
		}
	}
}

func TestUnknownCommand(t *testing.T) {
	code, _, errs := runCmd("nonesuch")
	if code != 2 || !strings.Contains(errs, "nonesuch") {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	if code, _, _ := runCmd(); code != 2 {
		t.Fatalf("无参数应退出 2，得到 %d", code)
	}
	if code, out, _ := runCmd("help"); code != 0 || !strings.Contains(out, "install") {
		t.Fatalf("help: code=%d out=%q", code, out)
	}
}

func TestInstallOutputNoBrowser(t *testing.T) {
	f := withFake(t)
	data := filepath.Join(t.TempDir(), "d")
	code, out, errs := runCmd("install", "-data", data)
	if code != 0 {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	if strings.Contains(out+errs, "浏览器") || strings.Contains(out+errs, "http://") {
		t.Fatalf("输出不应提到浏览器: %q", out)
	}
	if !strings.Contains(out, "webssh-client join") {
		t.Fatalf("应提示下一步 join: %q", out)
	}
	if strings.Join(f.calls, ",") != "stop,install" {
		t.Fatalf("调用顺序: %v", f.calls)
	}
	if f.installed != f.program {
		t.Fatalf("应注册固定位置的程序: %q", f.installed)
	}
	if _, err := os.Stat(f.program); err != nil {
		t.Fatalf("程序应被复制到固定位置: %v", err)
	}
	if fi, err := os.Stat(data); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("数据目录: %v %v", fi, err)
	}
}

func TestUninstallKeepsData(t *testing.T) {
	f := withFake(t)
	data := t.TempDir()
	marker := filepath.Join(data, "client.json")
	mustWrite(t, marker, "{}")
	if err := os.MkdirAll(filepath.Dir(f.program), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, f.program, "x")

	code, out, errs := runCmd("uninstall", "-data", data)
	if code != 0 {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	if _, err := os.Stat(f.program); !os.IsNotExist(err) {
		t.Fatal("程序文件应被移除")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("数据目录应保留")
	}
	if !strings.Contains(out, "数据目录保留") {
		t.Fatalf("out=%q", out)
	}
}

func TestInstallPrecheckFails(t *testing.T) {
	f := withFake(t)
	precheck = func() error { return os.ErrPermission }
	if code, _, _ := runCmd("install", "-data", t.TempDir()); code != 1 {
		t.Fatalf("code=%d", code)
	}
	if len(f.calls) != 0 {
		t.Fatalf("预检失败不应动系统: %v", f.calls)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
