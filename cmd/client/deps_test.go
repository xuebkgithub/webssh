package main

import (
	"os/exec"
	"strings"
	"testing"
)

// 客户端是不带 Web 界面的轻量程序：依赖里不能有保险库、Web API、tsnet、节点和 tailscale。
func TestClientDeps(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	banned := []string{
		"github.com/xuebkgithub/webssh/internal/vault",
		"github.com/xuebkgithub/webssh/internal/webapi",
		"github.com/xuebkgithub/webssh/internal/tsnode",
		"github.com/xuebkgithub/webssh/internal/node",
		"tailscale.com",
	}
	for _, dep := range strings.Fields(string(out)) {
		for _, b := range banned {
			if dep == b || strings.HasPrefix(dep, b+"/") {
				t.Errorf("cmd/client 不应依赖 %s", dep)
			}
		}
	}
}
