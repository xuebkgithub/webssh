package webapi

import (
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// 日志接口：增量读取、按模块筛选、详细日志开关；网络诊断：探测结果、节点路径、手动探测。
func TestLogsAndDiag(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 日志"
	email := vaulttest.Register(t, base, password)

	logs, err := logx.Open("", nil)
	if err != nil {
		t.Fatal(err)
	}
	fnet := newFakeNet()
	homeNet, awayNet := &fakeTailnet{net: fnet, addr: "100.64.0.1"}, &fakeTailnet{net: fnet, addr: "100.64.0.2"}
	home := tailnetHarness(t, t.TempDir(), homeNet)
	// away 的日志写进 logs，其余和 harnessBuild 相同。
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	api := New(cfg, nil, logs.Logger())
	api.Version, api.Logs = "test", logs
	api.setTailnet(awayNet)
	api.Start()
	ts := httptest.NewServer(api.Handler())
	t.Cleanup(func() { ts.Close(); api.Close() })
	jar, _ := cookiejar.New(nil)
	away := &harness{t: t, api: api, ts: ts, http: &http.Client{Jar: jar, Timeout: 60 * time.Second}}

	// 没登录时读不到日志。
	away.expect("GET", "/logs", nil, 401, "UNAUTHORIZED")
	for _, h := range []*harness{home, away} {
		h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
		h.must("POST", "/login", map[string]any{"password": password})
	}

	out := away.must("GET", "/logs", nil)
	entries := out["entries"].([]any)
	found := false
	for _, e := range entries {
		m := e.(map[string]any)
		if m["component"] == "auth" && strings.HasPrefix(m["msg"].(string), "登录成功") {
			found = true
		}
		if strings.Contains(m["msg"].(string), password) {
			t.Fatalf("日志里出现了主密码: %v", m)
		}
	}
	if !found {
		t.Fatalf("没有登录成功的日志: %v", entries)
	}
	last := out["last"].(float64)

	// 增量：之后没有新日志时返回空；按模块筛选只返回那个模块的。
	if again := away.must("GET", fmt.Sprintf("/logs?after=%d", int64(last)), nil); len(again["entries"].([]any)) != 0 {
		t.Fatalf("增量读取应为空: %v", again["entries"])
	}
	for _, e := range away.must("GET", "/logs?component=auth", nil)["entries"].([]any) {
		if e.(map[string]any)["component"] != "auth" {
			t.Fatalf("筛选没有生效: %v", e)
		}
	}

	// 详细日志开关。
	if out["verbose"] != false {
		t.Fatalf("详细日志默认应关闭: %v", out["verbose"])
	}
	if v := away.must("PUT", "/logs/verbose", map[string]any{"on": true}); v["verbose"] != true || !logs.Verbose() {
		t.Fatalf("打开详细日志: %v", v)
	}

	// 网络诊断：没加入时只有状态。
	if d := away.must("GET", "/tailnet/diag", nil); d["diag"] != nil || d["status"].(map[string]any)["state"] != "off" {
		t.Fatalf("未加入时的诊断: %v", d)
	}
	home.must("POST", "/tailnet/join", nil)
	away.must("POST", "/tailnet/join", nil)
	home.must("POST", "/nodes/enroll", map[string]any{"name": "家里"})
	away.must("POST", "/sync", nil)

	d := away.must("GET", "/tailnet/diag", nil)
	if diag := d["diag"].(map[string]any); diag["nat"] != "hard" || diag["derp"] != "tok" {
		t.Fatalf("探测结果: %v", diag)
	}
	nodes := d["nodes"].([]any)
	if len(nodes) != 1 {
		t.Fatalf("节点: %v", nodes)
	}
	if n := nodes[0].(map[string]any); n["name"] != "家里" || n["addr"] != "100.64.0.1" || n["online"] != true || n["path"] != "derp:tok" {
		t.Fatalf("节点: %v", n)
	}

	if p := away.must("POST", "/tailnet/ping", map[string]any{"addr": "100.64.0.1"}); p["path"] != "derp:tok" {
		t.Fatalf("探测: %v", p)
	}
	away.expect("POST", "/tailnet/ping", map[string]any{"addr": "100.64.0.99"}, 400, "BAD_REQUEST")
}
