package main

import (
	"os"
	"path/filepath"
	"testing"
)

// 清单要同时收 Agent、客户端和 Relay 的程序，客户端的才能被安装脚本核对摘要。
func TestReleaseManifestIncludesClient(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("webssh-agent-linux-amd64", "agent")
	write("webssh-client-linux-amd64", "client")
	write("webssh-client-windows-amd64.exe", "client-win")
	write("relay/webssh-relay-linux-amd64", "relay")

	m, err := buildManifest("1.2.3", dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"webssh-agent-linux-amd64", "webssh-client-linux-amd64", "webssh-client-windows-amd64.exe", "webssh-relay-linux-amd64"} {
		f, ok := m.Files[name]
		if !ok || f.SHA256 == "" || f.Size == 0 {
			t.Errorf("清单缺少 %s: %+v", name, f)
		}
	}
	if len(m.Files) != 4 {
		t.Errorf("文件数 = %d，应为 4", len(m.Files))
	}
}

func TestReleaseManifestNeedsAgent(t *testing.T) {
	if _, err := buildManifest("1.2.3", t.TempDir(), 1); err == nil {
		t.Error("空目录应报错")
	}
}
