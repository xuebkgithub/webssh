package files

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pkg/sftp"
)

// lockedBuf 让日志和断言不抢同一个缓冲。
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// trickle 每次只读出几个字节，让包头和参数落在不同的读里。
type trickle struct {
	net.Conn
	n int
}

func (t *trickle) Read(p []byte) (int, error) {
	t.n = t.n%7 + 1
	if len(p) > t.n {
		p = p[:t.n]
	}
	return t.Conn.Read(p)
}

// 提供本机磁盘的一方把对方做的操作记下来：写、读、建目录、改名、删除，不记内容。
func TestServeLogsOperations(t *testing.T) {
	dir := t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	a, b := net.Pipe()
	var logs lockedBuf
	done := make(chan error, 1)
	go func() { done <- Serve(&trickle{Conn: b}, slog.New(slog.NewTextHandler(&logs, nil))) }()
	c, err := sftp.NewClientPipe(a, a)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Mkdir(filepath.Join(dir, "新目录")); err != nil {
		t.Fatal(err)
	}
	secret := strings.Repeat("不该出现在日志里的内容", 20000) // 比留下来看的那一段长得多
	f, err := c.Create(filepath.Join(dir, "新目录", "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(f, strings.NewReader(secret)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := c.PosixRename(filepath.Join(dir, "新目录", "a.txt"), filepath.Join(dir, "b.txt")); err != nil {
		t.Fatal(err)
	}
	r, err := c.Open(filepath.Join(dir, "b.txt"))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	r.Close()
	if string(got) != secret {
		t.Fatal("经服务端读回来的内容不一致")
	}
	c.Chmod(filepath.Join(dir, "b.txt"), 0o600)
	c.ReadDir(dir) // 列目录不记
	if err := c.Remove(filepath.Join(dir, "b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveDirectory(filepath.Join(dir, "新目录")); err != nil {
		t.Fatal(err)
	}
	c.Close()
	if err := <-done; err != nil {
		t.Fatalf("对方正常断开不算错: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.txt")); err == nil {
		t.Fatal("文件应已删除")
	}
	text := logs.String()
	for _, want := range []string{"新建目录", "写入文件", "truncate=true", "改名或移动", "读取文件", "改属性", "msg=删除 ", "删除目录", "b.txt"} {
		if !strings.Contains(text, want) {
			t.Fatalf("日志里缺 %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "不该出现") || strings.Count(text, "\n") > 12 {
		t.Fatalf("日志里不该有内容，也不该逐块记:\n%s", text)
	}
}
