package webapi

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/asset"
	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/sshx/sshtest"
	"github.com/xuebkgithub/webssh/internal/vault"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// readFor 读 d 这么久，返回期间收到的全部终端输出。到时间后这条数据流不能再用（读超时会关掉连接）。
func readFor(t *testing.T, c *websocket.Conn, d time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	var out strings.Builder
	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			if ctx.Err() == nil {
				t.Fatalf("数据流中途结束: %v", err)
			}
			return out.String()
		}
		if typ == websocket.MessageBinary {
			out.Write(data[1:])
		}
	}
}

// TestStartupCommands：资产的启动命令能保存、校验、清空；新建终端会话后按顺序执行一遍，
// 再附着、打开文件都不会重复执行。写入的顺序和等待时间在 TestRunStartup* 里有单元测试。
func TestStartupCommands(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 主密码"
	email := vaulttest.Register(t, base, password)
	dir := t.TempDir()
	sshd := sshtest.Start(t, "host-pw", nil)
	sshd.ServeSFTP(dir)
	host, port, _ := strings.Cut(sshd.Addr, ":")
	p, _ := strconv.Atoi(port)
	h := newHarness(t)
	h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
	h.must("POST", "/login", map[string]any{"password": password})

	cmds := func(a map[string]any) []any {
		c, _ := a["commands"].([]any)
		return c
	}
	field := func(id string) (string, bool) {
		it, err := h.api.v().Item(id)
		if err != nil {
			t.Fatal(err)
		}
		return it.Field(asset.FieldCommands)
	}
	two := []map[string]any{{"cmd": "one", "waitMs": 300}, {"cmd": "two", "waitMs": 600}}

	// 保存两条，原样返回，条目里有字段。
	created := h.must("POST", "/assets", map[string]any{"name": "web-1", "host": host, "port": p, "username": "u", "password": "host-pw", "commands": two})
	id := created["id"].(string)
	got := cmds(created)
	if len(got) != 2 || got[0].(map[string]any)["cmd"] != "one" || got[0].(map[string]any)["waitMs"] != float64(300) ||
		got[1].(map[string]any)["cmd"] != "two" || got[1].(map[string]any)["waitMs"] != float64(600) {
		t.Fatalf("保存后返回的命令不对: %v", created["commands"])
	}
	if _, ok := field(id); !ok {
		t.Fatal("条目里应当有 startup_commands 字段")
	}

	// 请求体不带 commands 的修改不改变它。
	if upd := h.must("PATCH", "/assets/"+id, map[string]any{"notes": "改了备注"}); len(cmds(upd)) != 2 {
		t.Fatalf("没带 commands 的修改不应动启动命令: %v", upd["commands"])
	}

	// 不合要求的被拒绝，原来的不变。
	eleven := make([]map[string]any, 11)
	for i := range eleven {
		eleven[i] = map[string]any{"cmd": "ls", "waitMs": 0}
	}
	h.expect("PATCH", "/assets/"+id, map[string]any{"commands": eleven}, 400, "BAD_REQUEST")
	h.expect("PATCH", "/assets/"+id, map[string]any{"commands": []map[string]any{{"cmd": "echo a\necho b", "waitMs": 0}}}, 400, "BAD_REQUEST")
	h.expect("PATCH", "/assets/"+id, map[string]any{"commands": []map[string]any{{"cmd": "ls", "waitMs": 60001}}}, 400, "BAD_REQUEST")
	if v, _ := field(id); !strings.Contains(v, `"one"`) {
		t.Fatalf("被拒绝的保存不应改动条目: %q", v)
	}

	// 上限那么大的也真的存得进保险库：4 条 500 字节，合计 2000 字节。
	big := make([]map[string]any, 4)
	for i := range big {
		big[i] = map[string]any{"cmd": strings.Repeat("a", 500), "waitMs": 60000}
	}
	if upd := h.must("PATCH", "/assets/"+id, map[string]any{"commands": big}); len(cmds(upd)) != 4 {
		t.Fatalf("最大尺寸的启动命令没有存进去: %v", upd["commands"])
	}

	// 清空后条目里没有这个字段。
	if upd := h.must("PATCH", "/assets/"+id, map[string]any{"commands": []any{}}); len(cmds(upd)) != 0 {
		t.Fatalf("清空后不应还有命令: %v", upd["commands"])
	}
	if _, ok := field(id); ok {
		t.Fatal("清空后条目里不应再有 startup_commands 字段")
	}

	h.must("PATCH", "/assets/"+id, map[string]any{"commands": two})

	// 新建终端会话：不发任何键盘输入，两条命令按顺序出现。
	fp := ssh.FingerprintSHA256(sshd.HostKey.PublicKey())
	res := h.must("POST", "/sessions", map[string]any{"assetId": id, "cols": 80, "rows": 24, "acceptHostKey": fp})
	sid := res["session"].(map[string]any)["id"].(string)
	a := h.streamAs(sid, "tab-a")
	defer func() { _ = a.CloseNow() }()
	out, _ := readUntil(t, a, "echo:two")
	if i, j := strings.Index(out, "echo:one"), strings.Index(out, "echo:two"); i < 0 || j < i {
		t.Fatalf("两条启动命令应当按顺序执行: %q", out)
	}

	// 第二条连接附着：重放里各有一次，之后终端没有再收到。
	b := h.streamAs(sid, "tab-b")
	defer func() { _ = b.CloseNow() }()
	replay := readFor(t, b, 1500*time.Millisecond)
	if strings.Count(replay, "echo:one") != 1 || strings.Count(replay, "echo:two") != 1 {
		t.Fatalf("再附着不应重复执行启动命令: %q", replay)
	}

	// 打开同一条资产的文件：不执行。
	h.must("POST", "/files", map[string]any{"assetId": id})
	if more := readFor(t, a, 1500*time.Millisecond); strings.Contains(more, "echo:") {
		t.Fatalf("打开文件不应执行启动命令: %q", more)
	}

	// commands 为 null 和不带一样，表示不改。
	if upd := h.must("PATCH", "/assets/"+id, map[string]any{"commands": nil, "notes": "又改了"}); len(cmds(upd)) != 2 {
		t.Fatalf("commands 为 null 不应动启动命令: %v", upd["commands"])
	}

	// 没有浏览器附着时照常执行：建好会话后先不附着，等命令都发完再附着，重放里有它们的输出。
	late := h.must("POST", "/sessions", map[string]any{"assetId": id, "cols": 80, "rows": 24})["session"].(map[string]any)["id"].(string)
	time.Sleep(1500 * time.Millisecond)
	l := h.streamAs(late, "tab-late")
	defer func() { _ = l.CloseNow() }()
	if replay := readFor(t, l, time.Second); strings.Count(replay, "echo:one") != 1 || strings.Count(replay, "echo:two") != 1 {
		t.Fatalf("没有浏览器附着时启动命令也应当执行: %q", replay)
	}

	// 再新建一个终端会话（断线后的重新连接就是这样）：再执行一遍。
	res2 := h.must("POST", "/sessions", map[string]any{"assetId": id, "cols": 80, "rows": 24})
	sid2 := res2["session"].(map[string]any)["id"].(string)
	c := h.streamAs(sid2, "tab-c")
	defer func() { _ = c.CloseNow() }()
	readUntil(t, c, "echo:two")

	// 端口转发不保存启动命令：请求里带了也只是忽略。
	const token = "relay-token-0123456789"
	rs := relay.New(relay.Config{Token: token}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rts := httptest.NewServer(rs.Handler())
	defer rts.Close()
	h.must("PUT", "/transport", map[string]any{"transport": "relay"})
	h.must("PUT", "/relay", map[string]any{"url": rts.URL, "token": token})
	enrolled := h.must("POST", "/nodes/enroll", map[string]any{"name": "出口"})["node"].(map[string]any)["id"].(string)
	fwd := h.must("POST", "/assets", map[string]any{"name": "转发", "kind": "tcp", "host": "10.0.0.5", "port": 80, "exitNode": enrolled, "commands": two})
	if len(cmds(fwd)) != 0 {
		t.Fatalf("端口转发不应带启动命令: %v", fwd["commands"])
	}
	if _, ok := field(fwd["id"].(string)); ok {
		t.Fatal("端口转发的条目里不应有 startup_commands 字段")
	}

	// 字段被别的客户端写坏了：资产照常列出、照常能连，一条命令也不执行；下一次保存时这个字段被清掉。
	v := h.api.v()
	it, err := v.Item(id)
	if err != nil {
		t.Fatal(err)
	}
	it.SetField(asset.FieldCommands, "not json", vault.FieldText)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := v.SaveItem(ctx, it); err != nil {
		t.Fatal(err)
	}
	for _, x := range h.must("GET", "/assets", nil)["assets"].([]any) {
		if m := x.(map[string]any); m["id"] == id && len(cmds(m)) != 0 {
			t.Fatalf("写坏的字段不应读出命令: %v", m["commands"])
		}
	}
	bad := h.must("POST", "/sessions", map[string]any{"assetId": id, "cols": 80, "rows": 24})["session"].(map[string]any)["id"].(string)
	b2 := h.streamAs(bad, "tab-bad")
	defer func() { _ = b2.CloseNow() }()
	if out := readFor(t, b2, 1500*time.Millisecond); strings.Contains(out, "echo:") {
		t.Fatalf("字段写坏时不应执行任何命令: %q", out)
	}
	// readFor 到时间会连带关掉那条数据流，所以另开一条来确认会话还能用。
	b3 := h.streamAs(bad, "tab-bad")
	defer func() { _ = b3.CloseNow() }()
	send(t, b3, "alive\n")
	readUntil(t, b3, "echo:alive")
	h.must("PATCH", "/assets/"+id, map[string]any{"notes": "保存一次"})
	if _, ok := field(id); ok {
		t.Fatal("写坏的字段应当在下一次保存时清掉")
	}
}
