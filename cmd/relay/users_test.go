package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/xuebkgithub/webssh/internal/relay"
)

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

// shared_token 默认开，可以从 relay.toml、环境变量、install 的参数给。
func TestSharedTokenSetting(t *testing.T) {
	clearEnv(t)
	if !defaults().SharedToken {
		t.Fatal("shared_token 默认应是开")
	}
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "relay.toml"), []byte("token = \"tok-0123456789abcdef\"\n"), 0o600)
	if s, src, _, err := loadFrom(dir, false); err != nil || !s.SharedToken || src["shared_token"] != srcDefault {
		t.Fatalf("不写时: %+v %v %v", s, src, err)
	}
	_ = os.WriteFile(filepath.Join(dir, "relay.toml"), []byte("token = \"tok-0123456789abcdef\"\nshared_token = false\n"), 0o600)
	if s, src, _, err := loadFrom(dir, false); err != nil || s.SharedToken || src["shared_token"] != srcFile {
		t.Fatalf("relay.toml 里关掉: %+v %v %v", s, src, err)
	}
	t.Setenv("WEBSSH_RELAY_SHARED_TOKEN", "true")
	if s, src, _, err := loadFrom(dir, false); err != nil || !s.SharedToken || src["shared_token"] != srcEnv {
		t.Fatalf("环境变量应优先: %+v %v %v", s, src, err)
	}
	t.Setenv("WEBSSH_RELAY_SHARED_TOKEN", "不是开关")
	if _, _, _, err := loadFrom(dir, false); err == nil {
		t.Fatal("写法不对的值应报错")
	}
	t.Setenv("WEBSSH_RELAY_SHARED_TOKEN", "")

	// install -shared-token=false
	body, changed, s, err := planConfig("", false, "", installOpts{values: map[string]string{"shared_token": "false"}})
	if err != nil || s.SharedToken || len(changed) != 1 || changed[0] != "shared_token" || !strings.Contains(body, "\nshared_token = false\n") {
		t.Fatalf("install 的参数: %v %v %+v\n%s", err, changed, s, body)
	}
	if flagName("shared_token") != "shared-token" || !boolKeys["shared_token"] {
		t.Fatal("-shared-token 应是一个开关参数")
	}

	// config check 列出它的值和来源。
	var out bytes.Buffer
	c := &relayCLI{dataDir: dir, out: &out}
	if err := c.configCheck(); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(out.String(), "\n") {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "shared_token" && f[1] == "false" && f[2] == srcFile {
			found = true
		}
	}
	if !found {
		t.Fatalf("config check 没有列出 shared_token:\n%s", out.String())
	}
}

// 启动时加载用户表；损坏的用户表让启动失败，不当作空表。
func TestNewServerLoadsUsers(t *testing.T) {
	dir := t.TempDir()
	s := defaults()
	s.Token = "tok-0123456789abcdef"
	srv, err := newServer(dir, s, discard)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := srv.AddUser("alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "users.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("users.json: %v %v", fi, err)
	}
	// 用同一个数据目录再起一个：用户还在，令牌还能用。
	s.SharedToken = false
	srv2, err := newServer(dir, s, discard)
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv2.Handler())
	defer hs.Close()
	if code := nodesCode(t, hs.URL, token); code != 200 {
		t.Fatalf("重启后用户令牌: %d", code)
	}
	if code := nodesCode(t, hs.URL, s.Token); code != 401 {
		t.Fatalf("shared_token 关掉后共享令牌: %d", code)
	}

	_ = os.WriteFile(filepath.Join(dir, "users.json"), []byte("{坏的"), 0o600)
	if _, err := newServer(dir, s, discard); err == nil || !strings.Contains(err.Error(), "users.json") {
		t.Fatalf("损坏的用户表应让启动失败并指出文件: %v", err)
	}
}

// 『子令牌的保存』：subtokens.json 读不了时不启动，错误指出文件；好的子令牌表重启后仍然有效。
func TestNewServerLoadsSubtokens(t *testing.T) {
	dir := t.TempDir()
	s := defaults()
	s.Token = "tok-0123456789abcdef"
	srv, err := newServer(dir, s, discard)
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler())
	defer hs.Close()
	req, _ := http.NewRequest("POST", hs.URL+"/v1/subtokens", strings.NewReader(`{"node":"n-client01","ttlSeconds":3600}`))
	req.Header.Set("Authorization", "Bearer "+s.Token)
	req.Header.Set(relay.HeaderProto, "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Token string }
	_ = json.NewDecoder(resp.Body).Decode(&out)
	_ = resp.Body.Close()
	if resp.StatusCode != 201 || out.Token == "" {
		t.Fatalf("签发 = %d", resp.StatusCode)
	}
	path := filepath.Join(dir, "subtokens.json")
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("subtokens.json: %v %v", fi, err)
	}
	if raw, _ := os.ReadFile(path); strings.Contains(string(raw), out.Token) {
		t.Fatal("文件里不该有令牌原文")
	}
	srv2, err := newServer(dir, s, discard)
	if err != nil {
		t.Fatal(err)
	}
	hs2 := httptest.NewServer(srv2.Handler())
	defer hs2.Close()
	if code := nodesCode(t, hs2.URL, out.Token); code != 200 {
		t.Fatalf("重启后子令牌: %d", code)
	}
	_ = os.WriteFile(path, []byte("{坏的"), 0o600)
	if _, err := newServer(dir, s, discard); err == nil || !strings.Contains(err.Error(), "subtokens.json") {
		t.Fatalf("损坏的子令牌表应让启动失败并指出文件: %v", err)
	}
}

func nodesCode(t *testing.T, url, token string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url+"/v1/nodes", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(relay.HeaderProto, "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// adminEnv 起一个带管理接口的 Relay，返回它、它的中继地址和数据目录。
func adminEnv(t *testing.T) (*relay.Server, string, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "wr") // 套接字路径有长度限制，t.TempDir 太长
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	s := defaults()
	s.Token = "tok-0123456789abcdef"
	srv, err := newServer(dir, s, discard)
	if err != nil {
		t.Fatal(err)
	}
	srv.Version = "test"
	stop, err := serveAdmin(dir, srv, discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	return srv, hs.URL, dir
}

// adminDo 直接向管理接口发请求，返回状态码和 JSON 应答。
func adminDo(t *testing.T, dir, method, path, body string) (int, map[string]any, string) {
	t.Helper()
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath(dir))
		},
	}}
	req, _ := http.NewRequest(method, "http://relay"+path, strings.NewReader(body))
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, string(raw)
}

func controlConn(t *testing.T, url, token, node string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	h.Set(relay.HeaderProto, "1")
	h.Set(relay.HeaderNode, node)
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http")+"/v1/control", &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	if _, _, err := c.Read(ctx); err != nil { // hello
		t.Fatal(err)
	}
	return c
}

// 『用户管理接口』
func TestAdminUsers(t *testing.T) {
	_, url, dir := adminEnv(t)

	code, m, _ := adminDo(t, dir, "POST", "/users", `{"email":"Alice@Example.com","note":"测试"}`)
	t1, _ := m["token"].(string)
	if code != 201 || m["email"] != "alice@example.com" || !strings.HasPrefix(t1, relay.TokenPrefix) {
		t.Fatalf("创建: %d %v", code, m)
	}
	if c := nodesCode(t, url, t1); c != 200 {
		t.Fatalf("新令牌访问中继端口: %d", c)
	}

	if code, m, _ := adminDo(t, dir, "POST", "/users", `{"email":"alice@example.com"}`); code != 409 || m["code"] != "USER_EXISTS" {
		t.Fatalf("重复: %d %v", code, m)
	}
	if c := nodesCode(t, url, t1); c != 200 {
		t.Fatalf("重复创建之后原来的令牌: %d", c)
	}
	for _, body := range []string{`{"email":"not-an-email"}`, `{"email":"a b@example.com"}`, `{"email":"` + strings.Repeat("a", 253) + `@b"}`, `不是 JSON`, `{}`} {
		if code, m, _ := adminDo(t, dir, "POST", "/users", body); code != 400 || m["code"] != "BAD_REQUEST" {
			t.Fatalf("无效的创建请求 %.40s: %d %v", body, code, m)
		}
	}

	// 列表：有在线节点数，没有令牌和哈希。
	controlConn(t, url, t1, "n-aaaa1111")
	code, m, raw := adminDo(t, dir, "GET", "/users", "")
	users, _ := m["users"].([]any)
	if code != 200 || len(users) != 1 {
		t.Fatalf("列表: %d %s", code, raw)
	}
	u := users[0].(map[string]any)
	if u["email"] != "alice@example.com" || u["disabled"] != false || u["note"] != "测试" || u["nodes"] != float64(1) || u["created"] == nil {
		t.Fatalf("列表里的项: %v", u)
	}
	if len(u) != 5 || strings.Contains(raw, t1) || strings.Contains(strings.ToLower(raw), "sha") || strings.Contains(strings.ToLower(raw), "token") {
		t.Fatalf("列表里不该有令牌或哈希: %s", raw)
	}

	// 不存在的用户。
	for _, c := range [][2]string{{"POST", "/users/nobody@example.com/disable"}, {"POST", "/users/nobody@example.com/enable"},
		{"POST", "/users/nobody@example.com/reset"}, {"DELETE", "/users/nobody@example.com"}} {
		if code, m, _ := adminDo(t, dir, c[0], c[1], ""); code != 404 || m["code"] != "NOT_FOUND" {
			t.Fatalf("%s %s: %d %v", c[0], c[1], code, m)
		}
	}

	// 停用、启用；路径里的邮箱不分大小写。
	if code, m, _ := adminDo(t, dir, "POST", "/users/ALICE@example.com/disable", ""); code != 200 {
		t.Fatalf("停用: %d %v", code, m)
	}
	if c := nodesCode(t, url, t1); c != 403 {
		t.Fatalf("停用后: %d", c)
	}
	if code, _, _ := adminDo(t, dir, "POST", "/users/alice@example.com/enable", ""); code != 200 {
		t.Fatalf("启用: %d", code)
	}
	if c := nodesCode(t, url, t1); c != 200 {
		t.Fatalf("启用后: %d", c)
	}

	// 重置。
	code, m, _ = adminDo(t, dir, "POST", "/users/alice@example.com/reset", "")
	t2, _ := m["token"].(string)
	if code != 200 || t2 == "" || t2 == t1 {
		t.Fatalf("重置: %d %v", code, m)
	}
	if c := nodesCode(t, url, t1); c != 401 {
		t.Fatalf("重置后旧令牌: %d", c)
	}
	if c := nodesCode(t, url, t2); c != 200 {
		t.Fatalf("重置后新令牌: %d", c)
	}

	// 删除。
	if code, _, _ := adminDo(t, dir, "DELETE", "/users/alice@example.com", ""); code != 200 {
		t.Fatalf("删除: %d", code)
	}
	if c := nodesCode(t, url, t2); c != 401 {
		t.Fatalf("删除后: %d", c)
	}
	if _, m, _ := adminDo(t, dir, "GET", "/users", ""); len(m["users"].([]any)) != 0 {
		t.Fatalf("删除后列表: %v", m)
	}
}

// 『状态里的用户信息』经管理接口看到的样子，以及 status 命令的输出。
func TestStatusShowsUsers(t *testing.T) {
	srv, url, dir := adminEnv(t)
	_, token, _ := srv.AddUser("alice@example.com", "")
	controlConn(t, url, token, "n-aaaa1111")
	controlConn(t, url, "tok-0123456789abcdef", "n-cccc3333")

	_, m, _ := adminDo(t, dir, "GET", "/status", "")
	if m["users"] != float64(1) || m["sharedToken"] != true {
		t.Fatalf("/status: %v", m)
	}
	got := map[string]any{}
	for _, n := range m["nodes"].([]any) {
		got[n.(map[string]any)["id"].(string)] = n.(map[string]any)["user"]
	}
	if got["n-aaaa1111"] != "alice@example.com" || got["n-cccc3333"] != "" {
		t.Fatalf("节点的 user: %v", got)
	}

	var out bytes.Buffer
	c := &relayCLI{dataDir: dir, out: &out}
	if err := c.status(); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	var userLine, sharedLine, aliceNode, sharedNode bool
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) == 2 && f[0] == "用户" && f[1] == "1":
			userLine = true
		case len(f) == 2 && f[0] == "共享令牌" && f[1] == "接受":
			sharedLine = true
		case len(f) > 1 && f[0] == "n-aaaa1111" && f[1] == "alice@example.com":
			aliceNode = true
		case len(f) > 1 && f[0] == "n-cccc3333" && f[1] == "共享令牌":
			sharedNode = true
		}
	}
	if !userLine || !sharedLine || !aliceNode || !sharedNode || !strings.Contains(text, "节点") {
		t.Fatalf("status 的输出不对（%v %v %v %v）:\n%s", userLine, sharedLine, aliceNode, sharedNode, text)
	}
}

// 『用户管理命令』
func TestUserCommands(t *testing.T) {
	srv, url, dir := adminEnv(t)
	var out, hint bytes.Buffer
	c := &relayCLI{dataDir: dir, out: &out, errOut: &hint, note: "办公室"}

	if err := c.userCmd([]string{"add", "Alice@Example.com"}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	token := lines[0]
	if len(lines) != 1 || !strings.HasPrefix(token, relay.TokenPrefix) {
		t.Fatalf("add 的标准输出应只有令牌一行: %q", out.String())
	}
	if !strings.Contains(hint.String(), "只显示这一次") {
		t.Fatalf("add 应说明令牌只显示这一次: %q", hint.String())
	}
	if c := nodesCode(t, url, token); c != 200 {
		t.Fatalf("add 给的令牌: %d", c)
	}
	if l := srv.ListUsers(); len(l) != 1 || l[0].Note != "办公室" {
		t.Fatalf("-note 没有生效: %+v", l)
	}
	c.note = ""
	c.out = io.Discard
	if err := c.userCmd([]string{"add", "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := c.userCmd([]string{"disable", "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	controlConn(t, url, token, "n-aaaa1111")

	// list：两个邮箱、状态、在线节点数，没有令牌。
	out.Reset()
	c.out = &out
	if err := c.userCmd([]string{"list"}); err != nil {
		t.Fatal(err)
	}
	var alice, bob bool
	for _, line := range strings.Split(out.String(), "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[0] == "alice@example.com" && f[1] == "启用" && f[2] == "1" {
			alice = true
		}
		if len(f) >= 3 && f[0] == "bob@example.com" && f[1] == "停用" && f[2] == "0" {
			bob = true
		}
	}
	if !alice || !bob || strings.Contains(out.String(), token) {
		t.Fatalf("list 的输出不对:\n%s", out.String())
	}

	// list -json
	out.Reset()
	c.asJSON = true
	if err := c.userCmd([]string{"list"}); err != nil {
		t.Fatal(err)
	}
	var listed struct {
		Users []relay.UserStat `json:"users"`
	}
	if err := json.Unmarshal(out.Bytes(), &listed); err != nil || len(listed.Users) != 2 || listed.Users[0].Nodes != 1 || !listed.Users[1].Disabled {
		t.Fatalf("list -json: %v\n%s", err, out.String())
	}

	// reset -json 给出新令牌；enable、remove。
	out.Reset()
	if err := c.userCmd([]string{"reset", "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	var reset struct{ Email, Token string }
	if err := json.Unmarshal(out.Bytes(), &reset); err != nil || reset.Email != "alice@example.com" || reset.Token == token || nodesCode(t, url, reset.Token) != 200 {
		t.Fatalf("reset -json: %v %s", err, out.String())
	}
	c.asJSON = false
	if err := c.userCmd([]string{"enable", "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := c.userCmd([]string{"remove", "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	if l := srv.ListUsers(); len(l) != 1 {
		t.Fatalf("remove 之后: %+v", l)
	}

	// 错误带回管理接口的说明；写法不对的命令报错。
	if err := c.userCmd([]string{"disable", "nobody@example.com"}); err == nil || !strings.Contains(err.Error(), "没有这个用户") {
		t.Fatalf("不存在的用户: %v", err)
	}
	for _, bad := range [][]string{{}, {"add"}, {"list", "多余"}, {"frobnicate", "a@b.io"}, {"add", "a@b.io", "多余"}} {
		if err := c.userCmd(bad); !errors.Is(err, errUsage) {
			t.Fatalf("写法不对的命令 %v: %v", bad, err)
		}
	}
}

// Relay 没有在运行：退出码 2，不动数据目录。
func TestUserCommandsNotRunning(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "relay.toml"), []byte("token = \"tok-0123456789abcdef\"\n"), 0o600)
	for _, args := range [][]string{{"add", "alice@example.com"}, {"list"}, {"reset", "alice@example.com"}, {"remove", "alice@example.com"}} {
		if code := runCLI("user", append(args, "-data", dir)); code != exitNotRunning {
			t.Fatalf("user %v 的退出码是 %d，应为 %d", args, code, exitNotRunning)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "relay.toml" {
		t.Fatalf("Relay 没在运行时数据目录被动了: %v", entries)
	}
}

// 无效邮箱在停用、启用、重置、删除上也是 400；备注按字符数限长，不能有控制字符。
func TestAdminUsersValidation(t *testing.T) {
	_, _, dir := adminEnv(t)
	for _, c := range [][2]string{{"POST", "/users/not-an-email/disable"}, {"POST", "/users/not-an-email/enable"},
		{"POST", "/users/not-an-email/reset"}, {"DELETE", "/users/not-an-email"}} {
		if code, m, _ := adminDo(t, dir, c[0], c[1], ""); code != 400 || m["code"] != "BAD_REQUEST" {
			t.Errorf("%s %s: %d %v", c[0], c[1], code, m)
		}
	}
	note := strings.Repeat("备", 200)
	if code, m, _ := adminDo(t, dir, "POST", "/users", `{"email":"a@example.com","note":"`+note+`"}`); code != 201 {
		t.Errorf("200 个汉字的备注应能用: %d %v", code, m)
	}
	if code, m, _ := adminDo(t, dir, "POST", "/users", `{"email":"b@example.com","note":"`+note+`注"}`); code != 400 || m["code"] != "BAD_REQUEST" {
		t.Errorf("201 个字符的备注: %d %v", code, m)
	}
	if code, m, _ := adminDo(t, dir, "POST", "/users", `{"email":"c@example.com","note":"第一行\n第二行"}`); code != 400 || m["code"] != "BAD_REQUEST" {
		t.Errorf("带换行的备注: %d %v", code, m)
	}
}

// 共享令牌还开着时，停用、删除、重置的提示要说明对方仍可以用共享令牌；
// reset 和 add 一样说明令牌只显示这一次；runCLI 的退出码是 0。
func TestUserCommandHints(t *testing.T) {
	clearEnv(t)
	srv, _, dir := adminEnv(t)
	var hint bytes.Buffer
	c := &relayCLI{dataDir: dir, out: io.Discard, errOut: &hint}
	if err := c.userCmd([]string{"add", "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	hint.Reset()
	if err := c.userCmd([]string{"reset", "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(hint.String(), "只显示这一次") || !strings.Contains(hint.String(), "共享令牌") {
		t.Errorf("reset 的提示: %q", hint.String())
	}
	for _, cmd := range []string{"disable", "remove"} {
		hint.Reset()
		if err := c.userCmd([]string{cmd, "alice@example.com"}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(hint.String(), "共享令牌") {
			t.Errorf("%s 在共享令牌开着时应提醒: %q", cmd, hint.String())
		}
	}
	if code := runCLI("user", []string{"add", "carol@example.com", "-data", dir}); code != exitOK {
		t.Errorf("user add 的退出码 = %d", code)
	}
	if l := srv.ListUsers(); len(l) != 1 || l[0].Email != "carol@example.com" {
		t.Errorf("runCLI 之后的用户: %+v", l)
	}

	// 共享令牌关着时不提这件事。
	dir2, err := os.MkdirTemp("", "wr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir2) })
	s := defaults()
	s.Token, s.SharedToken = "tok-0123456789abcdef", false
	srv2, err := newServer(dir2, s, discard)
	if err != nil {
		t.Fatal(err)
	}
	stop, err := serveAdmin(dir2, srv2, discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	c2 := &relayCLI{dataDir: dir2, out: io.Discard, errOut: &hint}
	if err := c2.userCmd([]string{"add", "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	hint.Reset()
	if err := c2.userCmd([]string{"disable", "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(hint.String(), "共享令牌") {
		t.Errorf("共享令牌关着时不该提醒: %q", hint.String())
	}
}
