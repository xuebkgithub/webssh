//go:build !windows

package localterm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readUntil(t *testing.T, term Term, want string) string {
	t.Helper()
	got := make(chan string, 1)
	go func() {
		var all strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := term.Read(buf)
			all.Write(buf[:n])
			if strings.Contains(all.String(), want) || err != nil {
				got <- all.String()
				return
			}
		}
	}()
	select {
	case s := <-got:
		if !strings.Contains(s, want) {
			t.Fatalf("输出里没有 %q: %q", want, s)
		}
		return s
	case <-time.After(15 * time.Second):
		t.Fatalf("等 %q 超时", want)
	}
	return ""
}

func TestShellRunsAndExits(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("WEBSSH_SESSION_DETACHED", "1")
	term, err := Start(100, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer term.Close()
	// 拆开写，免得回显的命令本身就匹配上。
	term.Write([]byte("echo mark-$((40+2)); echo \"env=[$WEBSSH_SESSION_DETACHED]\"; stty size\n"))
	out := readUntil(t, term, "30 100")
	if !strings.Contains(out, "mark-42") || !strings.Contains(out, "env=[]") {
		t.Fatalf("输出不对: %q", out)
	}
	if err := term.Resize(120, 40); err != nil {
		t.Fatal(err)
	}
	term.Write([]byte("stty size\n"))
	readUntil(t, term, "40 120")
	term.Write([]byte("exit 7\n"))
	for buf := make([]byte, 4096); ; {
		if _, err := term.Read(buf); err != nil {
			break
		}
	}
	if code, err := term.Wait(); code != 7 || err != nil {
		t.Fatalf("退出码 %d %v", code, err)
	}
}

func TestCloseKillsShell(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	term, err := Start(80, 24)
	if err != nil {
		t.Fatal(err)
	}
	term.Write([]byte("sleep 600\n"))
	time.Sleep(200 * time.Millisecond)
	term.Close()
	done := make(chan struct{})
	go func() { term.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("关闭后 shell 没有结束")
	}
}

func TestPasswdShell(t *testing.T) {
	p := filepath.Join(t.TempDir(), "passwd")
	os.WriteFile(p, []byte("root:x:0:0:root:/root:/bin/bash\n# c\nevan:x:1000:1000:Evan,,,:/home/evan:/usr/bin/zsh\n"), 0o600)
	if got := passwdShell(p, "1000"); got != "/usr/bin/zsh" {
		t.Fatalf("%q", got)
	}
	if got := passwdShell(p, "42"); got != "" {
		t.Fatalf("%q", got)
	}
}
