package tsnode

import (
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	in := `tshttpproxy: using proxy "http://user:s3cret@127.0.0.1:8787" for URL: "https://controlplane.tailscale.com/" (auth "Basic dXNlcjpzM2NyZXQ=...(22 total bytes)")`
	out := redact(in)
	for _, leak := range []string{"user:", "s3cret", "dXNlcjpzM2NyZXQ"} {
		if strings.Contains(out, leak) {
			t.Fatalf("凭据没有抹掉（%s）: %s", leak, out)
		}
	}
	if !strings.Contains(out, "127.0.0.1:8787") || !strings.Contains(out, "controlplane.tailscale.com") {
		t.Fatalf("不该抹掉的也没了: %s", out)
	}
}

func TestHostname(t *testing.T) {
	h := hostname()
	if !strings.HasPrefix(h, "webssh") || strings.ContainsAny(h, "._ ") || len(h) > 63 {
		t.Fatalf("节点名不合法: %q", h)
	}
}
