package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xuebkgithub/webssh/internal/files"
	"github.com/xuebkgithub/webssh/internal/resume"
	"github.com/xuebkgithub/webssh/internal/tunnel"
)

// cutConn 在已经向客户端写了 limit 字节之后关掉载体，模拟传输中途断线。limit 为 0 不断。
type cutConn struct {
	net.Conn
	limit   int64
	written atomic.Int64
	cut     *atomic.Bool
}

func (c *cutConn) Write(p []byte) (int, error) {
	if c.limit > 0 && c.written.Add(int64(len(p))) > c.limit {
		c.cut.Store(true)
		_ = c.Close()
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(p)
}

// filesRig 让 Gate 在文件通道上提供真的 SFTP（经续传协议），limit 字节之后断开载体。
func filesRig(t *testing.T, limit int64, scopes ...string) (*gateRig, string, *atomic.Bool) {
	t.Helper()
	r := newGateRig(t)
	dir := t.TempDir()
	var cut atomic.Bool
	r.g.Proxy = func(ctx context.Context, req tunnel.ProxyRequest) (func(net.Conn), error) {
		if !req.Files {
			return nil, errors.New("只提供文件")
		}
		return func(c net.Conn) {
			if c == nil {
				return
			}
			rc := resume.NewAcceptor("f-1")
			go func() {
				_ = rc.Serve(&cutConn{Conn: c, limit: limit, cut: &cut})
				_ = rc.Close() // 没有续传通道可接回：载体断了这条流就结束
			}()
			_ = files.Serve(rc, nil)
		}, nil
	}
	r.joinWith(t, dir, scopes...)
	return r, dir, &cut
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestFilesLs(t *testing.T) {
	_, dir, _ := filesRig(t, 0, "files")
	remote := t.TempDir()
	if err := os.WriteFile(filepath.Join(remote, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(remote, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCmd("files", "ls", "-data", dir, remote)
	if code != 0 || !strings.Contains(out, "a.txt") || !strings.Contains(out, "sub/") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
}

func TestFilesGet(t *testing.T) {
	_, dir, _ := filesRig(t, 0, "files")
	remote, local := t.TempDir(), t.TempDir()
	want := randomBytes(t, 3<<20+123)
	src := filepath.Join(remote, "data.bin")
	if err := os.WriteFile(src, want, 0o640); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(local, "out.bin")
	code, out, errs := runCmd("files", "get", "-data", dir, src, dst)
	if code != 0 {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("内容不一致: %v", err)
	}
	if names := dirNames(t, local); len(names) != 1 {
		t.Fatalf("目录里不该有临时文件: %v", names)
	}
	// 目标是已有目录时，用远端的文件名。
	code, _, errs = runCmd("files", "get", "-data", dir, src, local)
	if code != 0 {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	if got, err := os.ReadFile(filepath.Join(local, "data.bin")); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("目录目标: %v", err)
	}
}

func TestFilesGetInterruptedLeavesNoPartial(t *testing.T) {
	_, dir, cut := filesRig(t, 700<<10, "files")
	remote, local := t.TempDir(), t.TempDir()
	src := filepath.Join(remote, "big.bin")
	if err := os.WriteFile(src, randomBytes(t, 4<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(local, "big.bin")
	code, out, errs := runCmd("files", "get", "-data", dir, src, dst)
	if !cut.Load() {
		t.Fatal("载体没有在传输中被关掉，测试没有测到中断")
	}
	if code != 1 {
		t.Fatalf("中断应以 1 退出: code=%d out=%q err=%q", code, out, errs)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("目标不应存在: %v", err)
	}
	if _, err := os.Stat(filepath.Join(local, ".big.bin"+files.PartSuffix)); !os.IsNotExist(err) {
		t.Fatalf("临时文件应已删除: %v", err)
	}
	if names := dirNames(t, local); len(names) != 0 {
		t.Fatalf("目录应为空: %v", names)
	}
}

func TestFilesGetKeepsExistingOnFailure(t *testing.T) {
	_, dir, cut := filesRig(t, 700<<10, "files")
	remote, local := t.TempDir(), t.TempDir()
	src := filepath.Join(remote, "big.bin")
	if err := os.WriteFile(src, randomBytes(t, 4<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(local, "big.bin")
	if err := os.WriteFile(dst, []byte("原有内容"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, errs := runCmd("files", "get", "-data", dir, src, dst)
	if !cut.Load() || code != 1 {
		t.Fatalf("cut=%v code=%d err=%q", cut.Load(), code, errs)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "原有内容" {
		t.Fatalf("原有文件被改动: %q %v", got, err)
	}
	if names := dirNames(t, local); len(names) != 1 {
		t.Fatalf("不应留下临时文件: %v", names)
	}
	// 远端不存在时同样不动本地。
	code, _, _ = runCmd("files", "get", "-data", dir, filepath.Join(remote, "none"), dst)
	if code != 1 {
		t.Fatalf("code=%d", code)
	}
	if got, _ := os.ReadFile(dst); string(got) != "原有内容" {
		t.Fatalf("原有文件被改动: %q", got)
	}
}

func TestFilesPut(t *testing.T) {
	_, dir, _ := filesRig(t, 0, "files")
	remote, local := t.TempDir(), t.TempDir()
	want := randomBytes(t, 2<<20+7)
	src := filepath.Join(local, "up.bin")
	if err := os.WriteFile(src, want, 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.ToSlash(filepath.Join(remote, "up.bin"))
	// 远端已有同名文件：传完之前原文件不变，传完替换。
	if err := os.WriteFile(dst, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCmd("files", "put", "-data", dir, src, dst)
	if code != 0 {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("远端内容不一致: %v", err)
	}
	if names := dirNames(t, remote); len(names) != 1 {
		t.Fatalf("远端不该留下临时文件: %v", names)
	}
}

func TestFilesPutInterruptedCleansRemote(t *testing.T) {
	// 载体在客户端上传到一半时断开（只数服务端写出的字节，所以用很小的限额）。
	_, dir, cut := filesRig(t, 4<<10, "files")
	remote, local := t.TempDir(), t.TempDir()
	src := filepath.Join(local, "up.bin")
	if err := os.WriteFile(src, randomBytes(t, 8<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.ToSlash(filepath.Join(remote, "up.bin"))
	code, _, errs := runCmd("files", "put", "-data", dir, src, dst)
	if !cut.Load() || code != 1 {
		t.Fatalf("cut=%v code=%d err=%q", cut.Load(), code, errs)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("远端不应出现正式文件: %v", err)
	}
}

func TestFilesNoScope(t *testing.T) {
	_, dir, _ := filesRig(t, 0, "node", "config") // 没有 files
	remote := t.TempDir()
	want := "这个令牌没有文件权限，请在 Agent 上重新签发"
	for _, args := range [][]string{
		{"files", "ls", "-data", dir, remote},
		{"files", "get", "-data", dir, filepath.Join(remote, "x"), filepath.Join(t.TempDir(), "y")},
		{"files", "put", "-data", dir, os.Args[0], filepath.ToSlash(filepath.Join(remote, "z"))},
	} {
		code, out, errs := runCmd(args...)
		if code != 1 || !strings.Contains(errs, want) {
			t.Fatalf("%v: code=%d out=%q err=%q", args, code, out, errs)
		}
	}
}

func TestFilesUsage(t *testing.T) {
	for _, args := range [][]string{{"files"}, {"files", "bogus"}, {"files", "get", "onlyone"}, {"files", "put"}} {
		if code, _, _ := runCmd(args...); code != 2 {
			t.Fatalf("%v: code=%d", args, code)
		}
	}
}

// 本地临时文件的位置被人预先放了符号链接：下载不能顺着它去写别处的文件。
func TestFilesGetDoesNotFollowPlantedPartSymlink(t *testing.T) {
	_, dir, _ := filesRig(t, 0, "files")
	remote, local, victimDir := t.TempDir(), t.TempDir(), t.TempDir()
	want := randomBytes(t, 4096)
	src := filepath.Join(remote, "data.bin")
	if err := os.WriteFile(src, want, 0o644); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(victimDir, "victim.txt")
	if err := os.WriteFile(victim, []byte("原有内容"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(local, ".out.bin"+files.PartSuffix)); err != nil {
		t.Fatalf("不能建符号链接: %v", err)
	}
	dst := filepath.Join(local, "out.bin")
	code, out, errs := runCmd("files", "get", "-data", dir, src, dst)
	if code != 0 {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	if b, _ := os.ReadFile(victim); string(b) != "原有内容" {
		t.Fatalf("符号链接指向的文件被改写了（%d 字节）", len(b))
	}
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("内容不一致: %v", err)
	}
}
