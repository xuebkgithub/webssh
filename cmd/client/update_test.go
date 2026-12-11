package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xuebkgithub/webssh/internal/clientcfg"
	"github.com/xuebkgithub/webssh/internal/update"
)

// updRig 是假的发布源加一个假的"已安装的客户端程序"。程序是 shell 脚本，记录 install 调用。
type updRig struct {
	t     *testing.T
	priv  ed25519.PrivateKey
	files map[string][]byte
	srv   *httptest.Server
	dir   string // 数据目录
	prog  string // 已安装的程序
	log   string // 脚本记录 install 调用的文件
	hits  atomic.Int32
}

func script(ver, log string, installOK bool) []byte {
	code := "0"
	if !installOK {
		code = "1"
	}
	return []byte("#!/bin/sh\ncase \"$1\" in\n-version) echo " + ver + " ;;\n-selftest) echo selftest ok ;;\n" +
		"install) echo \"" + ver + " $*\" >> '" + log + "'; exit " + code + " ;;\nesac\n")
}

func newUpdRig(t *testing.T) *updRig {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	r := &updRig{t: t, priv: priv, files: map[string][]byte{}, dir: t.TempDir()}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		r.hits.Add(1)
		b, ok := r.files[strings.TrimPrefix(q.URL.Path, "/")]
		if !ok {
			http.NotFound(w, q)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(r.srv.Close)
	f := withFake(t)
	r.prog, r.log = f.program, filepath.Join(t.TempDir(), "calls.log")
	if err := os.MkdirAll(filepath.Dir(r.prog), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.prog, script("1.0.0", r.log, true), 0o755); err != nil {
		t.Fatal(err)
	}
	oldVer, oldTune := version, tuneUpdater
	version = "1.0.0"
	tuneUpdater = func(u *update.Updater) { u.Pub = pub }
	t.Cleanup(func() { version, tuneUpdater = oldVer, oldTune })
	return r
}

// publish 发布 ver，程序内容是 body；digest 非空时清单里写这个摘要（造不符）。
func (r *updRig) publish(ver string, body []byte, digest string) {
	sum := sha256.Sum256(body)
	if digest == "" {
		digest = hex.EncodeToString(sum[:])
	}
	m := update.Manifest{Version: ver, Protocol: 1, Files: map[string]update.File{
		clientAssetName(): {SHA256: digest, Size: int64(len(body))}}}
	data, _ := json.Marshal(m)
	r.files["manifest.json"] = data
	r.files["manifest.json.sig"] = update.Sign(r.priv, data)
	r.files[clientAssetName()] = body
}

func (r *updRig) do(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(append([]string{"update"}, args...), &out, &errb)
	return code, out.String(), errb.String()
}

func (r *updRig) prog0(t *testing.T) string {
	b, err := os.ReadFile(r.prog)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUpdateAssetName(t *testing.T) {
	if got := clientAssetName(); !strings.HasPrefix(got, "webssh-client-") || strings.Contains(got, "agent") {
		t.Errorf("asset=%q", got)
	}
}

func TestUpdateStatus(t *testing.T) {
	r := newUpdRig(t)
	code, out, errb := r.do("status", "-data", r.dir)
	if code != 0 || !strings.Contains(out, "1.0.0") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	if r.hits.Load() != 0 {
		t.Error("status 不应联网")
	}
}

func TestUpdateCheckBasic(t *testing.T) {
	r := newUpdRig(t)
	r.publish("1.1.0", script("1.1.0", r.log, true), "")
	code, out, errb := r.do("check", "-data", r.dir, "-url", r.srv.URL)
	if code != 0 || !strings.Contains(out, "1.1.0") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
}

// 配置了更新代理时，请求经该代理：目标主机名解析不了，只有经代理才可能成功。
func TestUpdateCheckUsesProxy(t *testing.T) {
	r := newUpdRig(t)
	r.publish("1.1.0", script("1.1.0", r.log, true), "")
	var viaProxy atomic.Int32
	px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		viaProxy.Add(1)
		if q.URL.Host != "update.invalid:9" {
			t.Errorf("代理收到的目标 %q", q.URL.Host)
		}
		b, ok := r.files[strings.TrimPrefix(q.URL.Path, "/")]
		if !ok {
			http.NotFound(w, q)
			return
		}
		_, _ = w.Write(b)
	}))
	defer px.Close()
	cfg := clientcfg.New()
	cfg.Update.Proxy = px.URL
	if err := cfg.Save(r.dir); err != nil {
		t.Fatal(err)
	}
	code, out, errb := r.do("check", "-data", r.dir, "-url", "http://update.invalid:9")
	if code != 0 || !strings.Contains(out, "1.1.0") || viaProxy.Load() < 2 {
		t.Fatalf("code=%d via=%d out=%q err=%q", code, viaProxy.Load(), out, errb)
	}
}

// 没配代理时不读 HTTPS_PROXY 等环境变量。目标是非回环主机（Go 对回环地址本来就不走环境代理），
// 环境里指向一个计数的代理；客户端直连解析不了，失败，而计数代理一个请求也收不到。
func TestUpdateIgnoresEnvProxy(t *testing.T) {
	r := newUpdRig(t)
	var hits atomic.Int32
	px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		hits.Add(1)
		http.Error(w, "no", http.StatusBadGateway)
	}))
	defer px.Close()
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "https_proxy", "http_proxy", "all_proxy"} {
		t.Setenv(k, px.URL)
	}
	t.Setenv("NO_PROXY", "")
	code, _, _ := r.do("check", "-data", r.dir, "-url", "http://update.invalid:9")
	if code == 0 {
		t.Error("没有可用的直连，检查应当失败")
	}
	if hits.Load() != 0 {
		t.Fatalf("环境变量里的代理收到了 %d 个请求", hits.Load())
	}
	// 确定性断言：交给更新器的网络设置要求不读环境变量（传输层 Proxy 为 nil 由
	// internal/update 的 TestNewClientNoEnvProxy 验证）。
	if !clientcfg.New().UpdateNet().NoEnvProxy {
		t.Error("UpdateNet 应设 NoEnvProxy")
	}
}

func TestUpdateDigestMismatch(t *testing.T) {
	r := newUpdRig(t)
	r.publish("1.1.0", script("1.1.0", r.log, true), strings.Repeat("0", 64))
	before := r.prog0(t)
	code, _, errb := r.do("apply", "-data", r.dir, "-url", r.srv.URL)
	if code == 0 || errb == "" {
		t.Fatalf("摘要不符应失败: %d %q", code, errb)
	}
	if r.prog0(t) != before {
		t.Error("程序文件被改了")
	}
	if _, err := os.Stat(r.log); err == nil {
		t.Error("不应运行任何 install")
	}
	if _, err := os.Stat(r.prog + ".previous"); err == nil {
		t.Error("校验失败时不应留下 .previous")
	}
}

func TestUpdateBadSignature(t *testing.T) {
	r := newUpdRig(t)
	r.publish("1.1.0", script("1.1.0", r.log, true), "")
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	r.files["manifest.json.sig"] = update.Sign(other, r.files["manifest.json"])
	before := r.prog0(t)
	for _, sub := range []string{"check", "apply"} {
		code, _, errb := r.do(sub, "-data", r.dir, "-url", r.srv.URL)
		if code == 0 || errb == "" {
			t.Fatalf("%s: 签名不对应失败: %d %q", sub, code, errb)
		}
	}
	if r.prog0(t) != before {
		t.Error("程序文件被改了")
	}
}

func TestUpdateApplySuccess(t *testing.T) {
	r := newUpdRig(t)
	r.publish("1.1.0", script("1.1.0", r.log, true), "")
	code, out, errb := r.do("apply", "-data", r.dir, "-url", r.srv.URL)
	if code != 0 {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	b, _ := os.ReadFile(r.log)
	if !strings.HasPrefix(string(b), "1.1.0 install -data ") {
		t.Errorf("应运行新程序的 install -data: %q", b)
	}
	if prev, err := os.ReadFile(r.prog + ".previous"); err != nil || !strings.Contains(string(prev), "echo 1.0.0") {
		t.Errorf(".previous 应是旧程序: %v", err)
	}
}

func TestUpdateApplyNothingNew(t *testing.T) {
	r := newUpdRig(t)
	r.publish("1.0.0", script("1.0.0", r.log, true), "")
	code, out, errb := r.do("apply", "-data", r.dir, "-url", r.srv.URL)
	if code != 0 || !strings.Contains(out, "最新") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	if _, err := os.Stat(r.log); err == nil {
		t.Error("不应运行 install")
	}
}

// 新程序 install 失败：用旧程序的 install -data 换回，非零退出，旧程序仍在原位。
func TestUpdateRollback(t *testing.T) {
	r := newUpdRig(t)
	r.publish("1.1.0", script("1.1.0", r.log, false), "")
	before := r.prog0(t)
	code, _, errb := r.do("apply", "-data", r.dir, "-url", r.srv.URL)
	if code == 0 {
		t.Fatalf("应非零退出: %q", errb)
	}
	b, _ := os.ReadFile(r.log)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "1.1.0 install -data ") || !strings.HasPrefix(lines[1], "1.0.0 install -data ") {
		t.Fatalf("应先新后旧各 install 一次: %q", b)
	}
	if r.prog0(t) != before {
		t.Error("旧程序应仍在原位")
	}
}
