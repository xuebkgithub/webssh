package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// install 往 relay.toml 里写监听地址时，别的行（注释、令牌）要原样留着；重复写不会多出一行。
func TestSetKey(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WEBSSH_RELAY_TOKEN", "")
	t.Setenv("WEBSSH_RELAY_LISTEN", "")
	t.Setenv("WEBSSH_RELAY_TRUSTED_PROXY", "")
	before, _, created, err := loadFrom(dir, true)
	if err != nil || !created {
		t.Fatalf("生成配置: %v", err)
	}
	path := filepath.Join(dir, "relay.toml")
	for _, addr := range []string{`"0.0.0.0:9000"`, `"0.0.0.0:8080"`} {
		if err := setKey(path, "listen", addr); err != nil {
			t.Fatal(err)
		}
	}
	if err := setKey(path, "trusted_proxy", "true"); err != nil {
		t.Fatal(err)
	}
	after, src, _, err := loadFrom(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if after.Listen != "0.0.0.0:8080" || !after.TrustedProxy || after.Token != before.Token || src["listen"] != srcFile {
		t.Fatalf("写完后的配置不对: %+v", after)
	}
	b, _ := os.ReadFile(path)
	if strings.Count(string(b), "listen =") != 1 || !strings.Contains(string(b), "# WebSSH Relay 配置") {
		t.Fatalf("文件内容不对:\n%s", b)
	}
}

func TestSystemdUnit(t *testing.T) {
	u := systemdUnit("/usr/local/bin/webssh-relay", "/srv/relay data")
	for _, want := range []string{
		`ExecStart="/usr/local/bin/webssh-relay" -data "/srv/relay data"`,
		"User=webssh-relay", `ReadWritePaths="/srv/relay data"`, "WantedBy=multi-user.target",
	} {
		if !strings.Contains(u, want) {
			t.Fatalf("服务配置里应有 %q:\n%s", want, u)
		}
	}
}
