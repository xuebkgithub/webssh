package webapi

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/sshx/sshtest"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// 日志按机器查：连接和会话的日志记着是关于哪台资产的，接口可以按机器的 ID 或名称筛选。
func TestLogsByMachine(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 按机器查日志"
	email := vaulttest.Register(t, base, password)
	file := filepath.Join(t.TempDir(), "agent.log")
	logs, err := logx.Open(file, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(logs.Close)
	h := newHarnessWithLogs(t, logs)
	h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
	h.must("POST", "/login", map[string]any{"password": password})

	// 两台主机，各连一次。
	ids := map[string]string{}
	for _, name := range []string{"甲机", "乙机"} {
		sshd := sshtest.Start(t, "host-pw", nil)
		host, port, _ := strings.Cut(sshd.Addr, ":")
		p, _ := strconv.Atoi(port)
		created := h.must("POST", "/assets", map[string]any{"name": name, "host": host, "port": p, "username": "u", "password": "host-pw"})
		id := created["id"].(string)
		ids[name] = id
		res := h.must("POST", "/sessions", map[string]any{"assetId": id, "cols": 80, "rows": 24,
			"acceptHostKey": ssh.FingerprintSHA256(sshd.HostKey.PublicKey())})
		h.must("DELETE", "/sessions/"+res["session"].(map[string]any)["id"].(string), nil)
	}

	all := h.must("GET", "/logs", nil)
	machines := map[string]string{}
	for _, m := range all["machines"].([]any) {
		mm := m.(map[string]any)
		machines[mm["id"].(string)] = mm["name"].(string)
	}
	if machines[ids["甲机"]] != "甲机" || machines[ids["乙机"]] != "乙机" || len(machines) != 2 {
		t.Fatalf("机器列表不对: %v", machines)
	}
	unrelated := 0
	for _, e := range all["entries"].([]any) {
		if e.(map[string]any)["machine"] == nil {
			unrelated++
		}
	}
	if unrelated == 0 {
		t.Fatal("登录这类日志不该带机器")
	}

	// 按 ID 和按名称筛选，结果一样：只有这台机器的，连接和会话的日志都在。
	for _, key := range []string{ids["甲机"], "甲机"} {
		out := h.must("GET", "/logs?machine="+key, nil)
		seen := map[string]bool{}
		for _, e := range out["entries"].([]any) {
			m := e.(map[string]any)
			if m["machine"] != ids["甲机"] || m["machineName"] != "甲机" {
				t.Fatalf("按 %q 筛选出了别的机器的日志: %v", key, m)
			}
			seen[m["component"].(string)+":"+strings.Fields(m["msg"].(string))[0]] = true
		}
		for _, want := range []string{"connect:开始连接", "connect:连接成功", "session:会话已创建", "session:会话已关闭"} {
			if !seen[want] {
				t.Fatalf("按 %q 筛选少了 %s: %v", key, want, seen)
			}
		}
	}
	if out := h.must("GET", "/logs?machine=没有这台", nil); len(out["entries"].([]any)) != 0 {
		t.Fatalf("不存在的机器不应有日志: %v", out["entries"])
	}
	// 和机器筛选一起用模块筛选。
	out := h.must("GET", "/logs?machine=乙机&component=session", nil)
	if n := len(out["entries"].([]any)); n == 0 {
		t.Fatal("乙机应有会话日志")
	}
	for _, e := range out["entries"].([]any) {
		if m := e.(map[string]any); m["component"] != "session" || m["machine"] != ids["乙机"] {
			t.Fatalf("筛选不对: %v", m)
		}
	}

	// 日志文件里机器接在每行后面，能直接搜。
	raw, _ := os.ReadFile(file)
	if !strings.Contains(string(raw), "连接成功") || !strings.Contains(string(raw), "machine="+ids["甲机"]+" machineName=甲机") {
		t.Fatalf("日志文件里没有机器: %s", raw)
	}
	if strings.Contains(string(raw), "host-pw") || strings.Contains(string(raw), password) {
		t.Fatal("日志文件里出现了密码")
	}
}
