package main

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xuebkgithub/webssh/internal/relay"
)

// 更换令牌只动 token 那一行；令牌来自环境变量时拒绝。
func TestRotateToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "relay.toml")
	const before = "# 说明\ntoken = \"old-token-0123456789\"\n# token = \"注释里的不算\"\nidle_minutes = 7\n"
	os.WriteFile(path, []byte(before), 0o600)
	token, err := rotateToken(dir)
	if err != nil || len(token) < 16 {
		t.Fatal(token, err)
	}
	b, _ := os.ReadFile(path)
	want := strings.Replace(before, "old-token-0123456789", token, 1)
	if string(b) != want {
		t.Fatalf("文件内容不对:\n%s", b)
	}
	s, src, created, err := loadFrom(dir, false)
	if err != nil || created || s.Token != token || s.IdleMinutes != 7 || src["token"] != srcFile || src["listen"] != srcDefault {
		t.Fatalf("读回来不对: %+v %v %v", s, src, err)
	}

	t.Setenv("WEBSSH_RELAY_TOKEN", "env-token-0123456789abc")
	if _, err := rotateToken(dir); err == nil {
		t.Fatal("令牌来自环境变量时应拒绝更换")
	}
	if s, src, _, _ := loadFrom(dir, false); s.Token != "env-token-0123456789abc" || src["token"] != srcEnv {
		t.Fatalf("环境变量应优先: %+v %v", s, src)
	}
}

// 管理命令不在数据目录里生成配置文件；没有 token 一行的文件，更换时补上。
func TestLoadWithoutCreate(t *testing.T) {
	dir := t.TempDir()
	if _, _, _, err := loadFrom(dir, false); err == nil {
		t.Fatal("没有令牌应报错")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("不应生成文件: %v", entries)
	}
	os.WriteFile(filepath.Join(dir, "relay.toml"), []byte("idle_minutes = 3\n"), 0o600)
	token, err := rotateToken(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s, _, _, err := loadFrom(dir, false); err != nil || s.Token != token || s.IdleMinutes != 3 {
		t.Fatalf("%+v %v", s, err)
	}
}

// 管理接口：状态、查看令牌、更换令牌后服务端立即换用新的。
func TestAdminSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "wr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	s, _, _, err := loadFrom(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	srv := relay.New(relay.Config{Token: s.Token}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv.Version = "test"
	stop, err := serveAdmin(dir, srv, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	c := &relayCLI{dataDir: dir, out: io.Discard}
	var st relay.Stats
	if err := c.call("GET", "/status", &st); err != nil || st.Version != "test" || st.MaxConnections != 64 {
		t.Fatalf("%+v %v", st, err)
	}
	var out struct{ Token string }
	if err := c.call("POST", "/token/rotate", &out); err != nil || out.Token == s.Token || srv.Token() != out.Token {
		t.Fatalf("更换令牌: %v", err)
	}
	if s2, _, _, _ := loadFrom(dir, false); s2.Token != out.Token {
		t.Fatal("新令牌没有写回 relay.toml")
	}
	stop()
	if err := c.call("GET", "/status", &st); err != errNotRunning {
		t.Fatalf("停止后应连不上: %v", err)
	}
}
