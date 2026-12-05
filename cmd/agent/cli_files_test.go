//go:build !windows

package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/sshx"
	"github.com/xuebkgithub/webssh/internal/sshx/sshtest"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// 命令行的 ls 和 cp：本机、主机、主机之间；第一次连接确认指纹；目录要 -r；同名文件的
// 几种处理；用完不留会话。本机终端的开关关着也能用本机的路径。
func TestCLIFiles(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 命令行文件"
	email := vaulttest.Register(t, base, password)
	a := newAgentProc(t, "clif")
	a.start()
	a.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
	a.must("POST", "/login", map[string]any{"password": password})

	host := func(name string, known bool) (string, string) {
		sshd := sshtest.Start(t, "host-pw", nil)
		home := t.TempDir()
		if real, err := filepath.EvalSymlinks(home); err == nil {
			home = real
		}
		sshd.ServeSFTP(home)
		h, portStr, _ := strings.Cut(sshd.Addr, ":")
		port, _ := strconv.Atoi(portStr)
		body := map[string]any{"name": name, "host": h, "port": port, "username": "u", "password": "host-pw"}
		if known {
			body["hostKey"] = sshx.FormatHostKey(sshd.HostKey.PublicKey())
		}
		a.must("POST", "/assets", body)
		return home, ssh.FingerprintSHA256(sshd.HostKey.PublicKey())
	}
	homeA, fpA := host("甲", false)
	homeB, _ := host("乙", true)
	local := t.TempDir()
	if real, err := filepath.EvalSymlinks(local); err == nil {
		local = real
	}
	big := make([]byte, 6<<20)
	rand.Read(big)
	os.MkdirAll(filepath.Join(local, "site", "sub"), 0o755)
	os.WriteFile(filepath.Join(local, "site", "a.txt"), []byte("本机的文件"), 0o644)
	os.WriteFile(filepath.Join(local, "site", "sub", "big.bin"), big, 0o644)
	os.WriteFile(filepath.Join(local, "one.txt"), []byte("one"), 0o644)
	same := func(x, y string) {
		t.Helper()
		p, err1 := os.ReadFile(x)
		q, err2 := os.ReadFile(y)
		if err1 != nil || err2 != nil || !bytes.Equal(p, q) {
			t.Fatalf("内容不一致: %s %s (%v %v)", x, y, err1, err2)
		}
	}

	// ---- ls ----
	// 本机的路径：本机终端的开关关着也行（命令行就是运行 Agent 的那个用户）。
	out, errs, code := a.cli("", "ls", local)
	if code != exitOK || !strings.Contains(out, "site/") || !strings.Contains(out, "one.txt") || !strings.Contains(out, "3 B") {
		t.Fatalf("ls 本机: %d %q %q", code, out, errs)
	}
	if out, errs, code := a.cli("", "ls", filepath.Join(local, "one.txt")); code != exitOK || !strings.Contains(out, "-rw-r--r--") {
		t.Fatalf("ls 单个文件: %d %q %q", code, out, errs)
	}
	// 第一次连接的主机：要确认指纹。
	if _, errs, code := a.cli("no\n", "ls", "甲:"); code != exitFailed || !strings.Contains(errs, fpA) || !strings.Contains(errs, "没有确认") {
		t.Fatalf("不确认指纹: %d %q", code, errs)
	}
	if _, errs, code := a.cli("", "ls", "甲:", "-accept-hostkey", "SHA256:wrong"); code != exitFailed || !strings.Contains(errs, "不一样") {
		t.Fatalf("指纹不对: %d %q", code, errs)
	}
	if out, errs, code := a.cli("yes\n", "ls", "甲:"); code != exitOK || strings.TrimSpace(out) != "" {
		t.Fatalf("确认指纹后 ls 空目录: %d %q %q", code, out, errs)
	}
	if _, errs, code := a.cli("", "ls", "没有这台:/tmp"); code != exitFailed || !strings.Contains(errs, "没有叫") {
		t.Fatalf("不认识的机器: %d %q", code, errs)
	}
	if _, errs, code := a.cli("", "ls", "甲:nope"); code != exitFailed || !strings.Contains(errs, "FILE_NOT_FOUND") {
		t.Fatalf("不存在的路径: %d %q", code, errs)
	}

	// ---- cp：本机 → 主机 ----
	if _, errs, code := a.cli("", "cp", filepath.Join(local, "site"), "甲:"); code != exitFailed || !strings.Contains(errs, "-r") {
		t.Fatalf("目录不加 -r: %d %q", code, errs)
	}
	if out, errs, code := a.cli("", "cp", "-r", filepath.Join(local, "site"), filepath.Join(local, "one.txt"), "甲:"); code != exitOK || !strings.Contains(out, "已复制 3 个文件") {
		t.Fatalf("本机到甲: %d %q %q", code, out, errs)
	}
	same(filepath.Join(local, "site", "sub", "big.bin"), filepath.Join(homeA, "site", "sub", "big.bin"))
	same(filepath.Join(local, "one.txt"), filepath.Join(homeA, "one.txt"))
	if _, errs, code := a.cli("", "cp", filepath.Join(local, "one.txt"), "甲:one.txt"); code != exitFailed || !strings.Contains(errs, "不是目录") {
		t.Fatalf("目的地不是目录: %d %q", code, errs)
	}
	if _, errs, code := a.cli("", "cp", filepath.Join(local, "one.txt"), "甲:site/a.txt", "乙:"); code != exitFailed || !strings.Contains(errs, "同一台机器") {
		t.Fatalf("源在不同机器: %d %q", code, errs)
	}

	// ---- 同名的文件 ----
	os.WriteFile(filepath.Join(local, "one.txt"), []byte("one, changed"), 0o644)
	if _, errs, code := a.cli("", "cp", filepath.Join(local, "one.txt"), "甲:"); code != exitFailed || !strings.Contains(errs, "同名") {
		t.Fatalf("同名时没有回答: %d %q", code, errs)
	}
	if out, errs, code := a.cli("s\n", "cp", filepath.Join(local, "one.txt"), "甲:"); code != exitOK || !strings.Contains(out, "跳过 1 个") {
		t.Fatalf("同名时跳过: %d %q %q", code, out, errs)
	}
	if b, _ := os.ReadFile(filepath.Join(homeA, "one.txt")); string(b) != "one" {
		t.Fatalf("跳过后不该变: %q", b)
	}
	if out, errs, code := a.cli("", "cp", "-n", filepath.Join(local, "one.txt"), "甲:"); code != exitOK || !strings.Contains(out, "跳过 1 个") {
		t.Fatalf("-n: %d %q %q", code, out, errs)
	}
	if out, errs, code := a.cli("", "cp", "-f", filepath.Join(local, "one.txt"), "甲:"); code != exitOK {
		t.Fatalf("-f: %d %q %q", code, out, errs)
	}
	same(filepath.Join(local, "one.txt"), filepath.Join(homeA, "one.txt"))
	if entries, _ := os.ReadDir(homeA); len(entries) != 2 {
		t.Fatalf("甲的主目录里应只有 site 和 one.txt: %v", entries)
	}

	// ---- 主机 → 主机，主机 → 本机，同一台主机内 ----
	out, errs, code = a.cli("", "cp", "-r", "-json", "甲:site", "乙:")
	var job map[string]any
	if code != exitOK || json.Unmarshal([]byte(out), &job) != nil || job["state"] != "done" || job["fromName"] != "甲" {
		t.Fatalf("甲到乙: %d %q %q", code, out, errs)
	}
	same(filepath.Join(local, "site", "sub", "big.bin"), filepath.Join(homeB, "site", "sub", "big.bin"))
	back := filepath.Join(local, "back")
	os.Mkdir(back, 0o755)
	if out, errs, code := a.cli("", "cp", "乙:site/sub/big.bin", "乙:site/a.txt", back); code != exitOK {
		t.Fatalf("乙到本机: %d %q %q", code, out, errs)
	}
	same(filepath.Join(local, "site", "sub", "big.bin"), filepath.Join(back, "big.bin"))
	if out, errs, code := a.cli("", "cp", "乙:site/a.txt", "乙:site/sub"); code != exitOK {
		t.Fatalf("乙内部: %d %q %q", code, out, errs)
	}
	same(filepath.Join(local, "site", "a.txt"), filepath.Join(homeB, "site", "sub", "a.txt"))
	if out, _, code := a.cli("", "ls", "乙:site/sub"); code != exitOK || !strings.Contains(out, "big.bin") || !strings.Contains(out, "6.0 MB") {
		t.Fatalf("ls 乙: %d %q", code, out)
	}

	// 用完不留会话，日志里记着是命令行做的。
	if out, _, _ := a.cli("", "sessions"); !strings.Contains(out, "没有会话") {
		t.Fatalf("命令行用完不该留会话: %q", out)
	}
	if n := len(a.holders()); n != 0 {
		t.Fatalf("不该留会话进程: %d", n)
	}
	if out, _, _ := a.cli("", "logs", "-files", "-n", "500"); !strings.Contains(out, "复制完成") || !strings.Contains(out, "from=cli") {
		t.Fatalf("文件日志里应有命令行的操作: %q", out)
	}
}
