//go:build !windows

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

const testToken = "SECRET-TOKEN-0123456789"

// fakeProgram 是假的客户端：把参数和标准输入记到标记目录，不碰系统。
func fakeProgram(marks string) []byte {
	return []byte(fmt.Sprintf(`#!/bin/sh
d=%q
echo "$@" >> "$d/args.log"
case "$1" in
join) cat > "$d/join.stdin" ;;
esac
exit 0
`, marks))
}

type release struct {
	srv   *httptest.Server
	mu    sync.Mutex
	paths []string
}

func (r *release) hits() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.paths...)
}

// newRelease 起一个发布源：/rel/ 下放清单和程序；/bad/ 一律 502；/m2/<原始地址> 是第二个加速前缀。
func newRelease(t *testing.T, prog []byte, digest string) *release {
	t.Helper()
	asset := fmt.Sprintf("webssh-client-%s-%s", runtime.GOOS, runtime.GOARCH)
	manifest := fmt.Sprintf("{\n  \"version\": \"1.0.0\",\n  \"files\": {\n    %q: {\n      \"sha256\": %q,\n      \"size\": %d\n    }\n  }\n}\n", asset, digest, len(prog))
	r := &release{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.paths = append(r.paths, req.URL.Path)
		r.mu.Unlock()
		p := req.URL.Path
		if strings.HasPrefix(p, "/bad/") {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		if strings.HasPrefix(p, "/m2/") { // 前缀 + 原始地址
			p = strings.TrimPrefix(p, "/m2/")
			if i := strings.Index(p, "/rel/"); i >= 0 {
				p = p[i:]
			}
		}
		switch p {
		case "/rel/manifest.json":
			_, _ = w.Write([]byte(manifest))
		case "/rel/" + asset:
			_, _ = w.Write(prog)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func runScript(t *testing.T, marks string, env []string, args ...string) (string, int) {
	t.Helper()
	return runScriptSh(t, nil, env, args...)
}

// runScriptSh 和 runScript 一样，shFlags 是传给 sh 的选项（如 -x）。
func runScriptSh(t *testing.T, shFlags []string, env []string, args ...string) (string, int) {
	t.Helper()
	script, err := filepath.Abs("../../scripts/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", append(append(append([]string{}, shFlags...), script), args...)...)
	cmd.Env = append(os.Environ(), append([]string{"WEBSSH_INSTALL_SUDO=", "WEBSSH_CLIENT_TOKEN=", "TMPDIR=" + t.TempDir()}, env...)...)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

func readOr(p string) string {
	b, _ := os.ReadFile(p)
	return string(b)
}

func TestScriptSyntax(t *testing.T) {
	if out, err := exec.Command("sh", "-n", "../../scripts/install.sh").CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
}

func TestScriptDigestMismatch(t *testing.T) {
	marks := t.TempDir()
	prog := fakeProgram(marks)
	r := newRelease(t, prog, sum([]byte("别的内容")))
	out, code := runScript(t, marks, nil, "--base", r.srv.URL+"/rel", "--token", testToken)
	if code != 1 {
		t.Errorf("退出码 = %d，应为 1\n%s", code, out)
	}
	if !strings.Contains(out, "校验") {
		t.Errorf("输出里没有\"校验\":\n%s", out)
	}
	if strings.Contains(out, testToken) {
		t.Error("输出里出现了令牌")
	}
	if _, err := os.Stat(filepath.Join(marks, "args.log")); err == nil {
		t.Error("摘要不符时不该执行下载的程序")
	}
}

func TestScriptInstalls(t *testing.T) {
	marks := t.TempDir()
	prog := fakeProgram(marks)
	r := newRelease(t, prog, sum(prog))

	out, code := runScript(t, marks, []string{"WEBSSH_CLIENT_TOKEN=" + testToken}, "--base", r.srv.URL+"/rel", "--agent", "10.0.0.1:2222")
	if code != 0 {
		t.Fatalf("退出码 = %d\n%s", code, out)
	}
	args := readOr(filepath.Join(marks, "args.log"))
	lines := strings.Split(strings.TrimSpace(args), "\n")
	if len(lines) != 2 || lines[0] != "install" || !strings.HasPrefix(lines[1], "join") {
		t.Fatalf("执行记录不对: %q", args)
	}
	if !strings.Contains(lines[1], "-agent 10.0.0.1:2222") {
		t.Errorf("join 没带 -agent: %q", lines[1])
	}
	if strings.Contains(args, testToken) {
		t.Errorf("令牌出现在命令行参数里: %q", args)
	}
	if got := strings.TrimSpace(readOr(filepath.Join(marks, "join.stdin"))); got != testToken {
		t.Errorf("标准输入里的令牌 = %q", got)
	}
	if strings.Contains(out, testToken) {
		t.Error("输出里出现了令牌")
	}
}

func TestScriptInstallsWithoutToken(t *testing.T) {
	marks := t.TempDir()
	prog := fakeProgram(marks)
	r := newRelease(t, prog, sum(prog))
	if out, code := runScript(t, marks, nil, "--base", r.srv.URL+"/rel"); code != 0 {
		t.Fatalf("退出码 = %d\n%s", code, out)
	}
	if got := strings.TrimSpace(readOr(filepath.Join(marks, "args.log"))); got != "install" {
		t.Errorf("没给令牌时只该执行 install，实际 %q", got)
	}
}

func TestScriptMirror(t *testing.T) {
	marks := t.TempDir()
	prog := fakeProgram(marks)
	r := newRelease(t, prog, sum(prog))
	out, code := runScript(t, marks, nil, "--base", r.srv.URL+"/rel",
		"--mirror", r.srv.URL+"/bad/", "--mirror", r.srv.URL+"/m2/")
	if code != 0 {
		t.Fatalf("退出码 = %d\n%s", code, out)
	}
	var bad, m2, direct int
	for _, p := range r.hits() {
		switch {
		case strings.HasPrefix(p, "/bad/"):
			bad++
		case strings.HasPrefix(p, "/m2/"):
			m2++
		default:
			direct++
		}
	}
	if bad == 0 || m2 < 2 || direct != 0 {
		t.Errorf("请求分布 bad=%d m2=%d direct=%d: %v", bad, m2, direct, r.hits())
	}
	if !strings.Contains(out, "校验通过") {
		t.Errorf("经前缀下载仍应校验:\n%s", out)
	}
	if !strings.Contains(out, "经加速前缀下载，已按清单摘要校验") {
		t.Errorf("经前缀下载应有警告:\n%s", out)
	}
}

func TestScriptMirrorStillVerified(t *testing.T) {
	marks := t.TempDir()
	prog := fakeProgram(marks)
	r := newRelease(t, prog, sum([]byte("不是这个")))
	out, code := runScript(t, marks, nil, "--base", r.srv.URL+"/rel", "--mirror", r.srv.URL+"/m2/")
	if code != 1 || !strings.Contains(out, "校验") {
		t.Errorf("退出码 %d，输出:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(marks, "args.log")); err == nil {
		t.Error("不该执行程序")
	}
}

func TestScriptArgErrors(t *testing.T) {
	for _, args := range [][]string{{"--bogus"}, {"--mirror"}, {"--base", "x", "--version", "1.0.0"}, {"--version", "abc"}} {
		out, code := runScript(t, t.TempDir(), nil, args...)
		if code != 2 {
			t.Errorf("%v 退出码 = %d，应为 2\n%s", args, code, out)
		}
	}
}

func TestScriptDownloadFailure(t *testing.T) {
	marks := t.TempDir()
	r := newRelease(t, []byte("x"), sum([]byte("x")))
	out, code := runScript(t, marks, nil, "--base", r.srv.URL+"/nothing")
	if code != 1 {
		t.Errorf("退出码 = %d\n%s", code, out)
	}
}

// sh -x 会把展开后的命令打到标准错误：脚本必须先关掉 xtrace，令牌不能出现在任何输出里。
func TestScriptXtraceDoesNotLeakToken(t *testing.T) {
	for _, viaArg := range []bool{false, true} {
		marks := t.TempDir()
		prog := fakeProgram(marks)
		r := newRelease(t, prog, sum(prog))
		var env []string
		args := []string{"--base", r.srv.URL + "/rel"}
		if viaArg {
			args = append(args, "--token", testToken)
		} else {
			env = []string{"WEBSSH_CLIENT_TOKEN=" + testToken}
		}
		out, code := runScriptSh(t, []string{"-x"}, env, args...)
		if code != 0 {
			t.Fatalf("viaArg=%v 退出码 = %d\n%s", viaArg, code, out)
		}
		if strings.Contains(out, testToken) {
			t.Errorf("viaArg=%v: sh -x 的输出里出现了令牌:\n%s", viaArg, out)
		}
		if got := strings.TrimSpace(readOr(filepath.Join(marks, "join.stdin"))); got != testToken {
			t.Errorf("viaArg=%v: 标准输入里的令牌 = %q", viaArg, got)
		}
		if viaArg && !strings.Contains(out, "进程列表") {
			t.Errorf("用 --token 时应警告:\n%s", out)
		}
	}
}

func TestScriptHelp(t *testing.T) {
	out, code := runScript(t, t.TempDir(), nil, "--help")
	if code != 0 || !strings.Contains(out, "用法") {
		t.Errorf("退出码 %d，输出:\n%s", code, out)
	}
}
