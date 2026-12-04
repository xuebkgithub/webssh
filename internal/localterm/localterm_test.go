//go:build !windows

package localterm

import (
	"os"
	"path/filepath"
	"testing"
)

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
