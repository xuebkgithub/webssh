package webapi

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/relay"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

func tcpEcho(t *testing.T) (addr string, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	return ln.Addr().String(), ln.Addr().(*net.TCPAddr).Port
}

func unusedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func forwardByID(h *harness, id string) map[string]any {
	for _, f := range h.must("GET", "/forwards", nil)["forwards"].([]any) {
		if m := f.(map[string]any); m["id"] == id {
			return m
		}
	}
	h.t.Fatalf("找不到转发 %s", id)
	return nil
}

func echoThrough(t *testing.T, port int, msg string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != msg {
		t.Fatalf("经转发往返失败: got %q err=%v", buf, err)
	}
}

// 两台 Agent 用同一个账号：home 登记为出口节点，away 把一个本机端口转发到只有 home 连得到的服务。
func TestForwardEndToEnd(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 转发"
	email := vaulttest.Register(t, base, password)
	target, targetPort := tcpEcho(t)

	const token = "relay-token-0123456789"
	rs := relay.New(relay.Config{Token: token, MaxPerSource: -1}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rts := httptest.NewServer(rs.Handler())
	defer rts.Close()

	home, away := harnessAt(t, t.TempDir()), harnessAt(t, t.TempDir())
	for _, h := range []*harness{home, away} {
		h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
		h.must("POST", "/login", map[string]any{"password": password})
	}
	home.must("PUT", "/transport", map[string]any{"transport": "relay"})
	home.must("PUT", "/relay", map[string]any{"url": rts.URL, "token": token})
	homeID := home.must("POST", "/nodes/enroll", map[string]any{"name": "家里"})["node"].(map[string]any)["id"].(string)
	away.must("POST", "/sync", nil)
	awayID := away.must("POST", "/nodes/enroll", map[string]any{"name": "外面"})["node"].(map[string]any)["id"].(string)
	eventually(t, "两个节点都上线", func() bool {
		n := 0
		for _, x := range away.must("GET", "/nodes", nil)["nodes"].([]any) {
			if x.(map[string]any)["online"] == true {
				n++
			}
		}
		return n == 2
	})

	// 必须选出口节点；出口节点得在名单里。
	away.expect("POST", "/assets", map[string]any{"kind": "tcp", "name": "回显", "host": "127.0.0.1", "port": targetPort}, 400, "BAD_REQUEST")
	away.expect("POST", "/assets", map[string]any{"kind": "tcp", "name": "回显", "host": "127.0.0.1", "port": targetPort, "exitNode": "n-000000000000"}, 400, "BAD_REQUEST")

	// 新建：away 是监听节点并且自动启动；名单里没有的节点被清掉。
	listenPort := unusedPort(t)
	created := away.must("POST", "/assets", map[string]any{
		"kind": "tcp", "name": "回显", "host": "127.0.0.1", "port": targetPort, "exitNode": homeID,
		"listen": map[string]any{awayID: map[string]any{"auto": true, "port": listenPort}, "n-ffffffffffff": map[string]any{"auto": true}},
	})
	id := created["id"].(string)
	if created["kind"] != "tcp" || len(created["listen"].(map[string]any)) != 1 {
		t.Fatalf("新建的转发: %v", created)
	}
	// 它不是 SSH 主机：不能开终端，也不能开文件。
	away.expect("POST", "/sessions", map[string]any{"assetId": id, "cols": 80, "rows": 24}, 404, "NOT_FOUND")
	away.expect("POST", "/files", map[string]any{"assetId": id}, 404, "NOT_FOUND")

	// 保存后就自动起来了，不用等下一次同步。
	eventually(t, "转发自动启动", func() bool { return forwardByID(away, id)["state"] == "listening" })
	fv := forwardByID(away, id)
	if fv["listener"] != true || fv["auto"] != true || fv["port"] != float64(listenPort) || fv["lan"] != false ||
		fv["listen"] != fmt.Sprintf("127.0.0.1:%d", listenPort) || fv["exitName"] != "家里" {
		t.Fatalf("转发的状态: %v", fv)
	}
	echoThrough(t, listenPort, "经出口节点到目标")
	eventually(t, "计数更新", func() bool {
		fv := forwardByID(away, id)
		return fv["total"] == float64(1) && fv["bytesUp"].(float64) > 0 && fv["ready"] == true && fv["via"] == "relay"
	})
	if n := away.must("GET", "/status", nil)["forwards"]; n != float64(1) {
		t.Fatalf("状态里的转发条数: %v", n)
	}
	if away.api.RestartBlocker() == "" {
		t.Fatal("有转发在运行时不应自动重启")
	}

	// home 同步后看到这条转发，但它不是监听节点：不会自动启动，可以手动启动，本机就是出口节点时直接拨。
	home.must("POST", "/sync", nil)
	hv := forwardByID(home, id)
	if hv["state"] != "stopped" || hv["listener"] != false || hv["port"] != float64(targetPort) {
		t.Fatalf("出口节点上的转发: %v", hv)
	}

	// 别的机器改了 away 的端口：away 同步后自己换到新端口。
	newPort := unusedPort(t)
	home.must("PATCH", "/assets/"+id, map[string]any{"listen": map[string]any{awayID: map[string]any{"auto": true, "port": newPort}}})
	away.must("POST", "/sync", nil)
	eventually(t, "换到新端口", func() bool {
		return forwardByID(away, id)["port"] == float64(newPort) && forwardByID(away, id)["state"] == "listening"
	})
	echoThrough(t, newPort, "新端口")
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", listenPort), time.Second); err == nil {
		c.Close()
		t.Fatal("旧端口不应还在监听")
	}

	// 锁定后转发继续：已有的隧道照常用，列表里只剩运行中的。
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", newPort))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	away.api.v().Lock()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	c.Write([]byte("locked"))
	buf := make([]byte, 6)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "locked" {
		t.Fatalf("锁定后已有的连接应该还能用: %q %v", buf, err)
	}
	echoThrough(t, newPort, "锁定后的新连接")
	locked := away.must("GET", "/forwards", nil)
	if locked["locked"] != true || len(locked["forwards"].([]any)) != 1 {
		t.Fatalf("锁定时的列表: %v", locked)
	}
	away.expect("POST", "/forwards/"+id+"/start", nil, 423, "VAULT_LOCKED")

	// 手动停止：锁着也能停。重新登录是新的一次解锁，自动启动的又起来。
	away.must("POST", "/forwards/"+id+"/stop", nil)
	if away.api.forwards.mgr.Count() != 0 {
		t.Fatal("停止后不应还在运行")
	}
	away.must("POST", "/login", map[string]any{"password": password})
	eventually(t, "重新解锁后自动启动", func() bool { return forwardByID(away, id)["state"] == "listening" })

	// 解锁期间手动停掉的，同步后不会自己起来；手动启动可以。
	away.must("POST", "/forwards/"+id+"/stop", nil)
	away.must("POST", "/sync", nil)
	if forwardByID(away, id)["state"] != "stopped" {
		t.Fatal("手动停掉的转发不该在同步后自己起来")
	}
	away.must("POST", "/forwards/"+id+"/start", nil)
	echoThrough(t, newPort, "手动启动")

	// 端口被占用：报错并在列表里显示原因。
	away.must("POST", "/forwards/"+id+"/stop", nil)
	busy, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", newPort))
	if err != nil {
		t.Fatal(err)
	}
	away.expect("POST", "/forwards/"+id+"/start", nil, 409, "FORWARD_PORT_IN_USE")
	if fv := forwardByID(away, id); fv["state"] != "error" || !strings.Contains(fmt.Sprint(fv["error"]), "占用") {
		t.Fatalf("端口被占用时的状态: %v", fv)
	}
	busy.Close()
	away.must("POST", "/forwards/"+id+"/start", nil)

	// 删掉资产，转发跟着停。
	away.must("DELETE", "/assets/"+id, nil)
	if away.api.forwards.mgr.Count() != 0 {
		t.Fatal("资产删除后转发应该停止")
	}

	// 出口节点自己手动启动一条转发：不建隧道，直接拨。
	selfID := home.must("POST", "/assets", map[string]any{"kind": "tcp", "name": "本机直拨", "host": "127.0.0.1", "port": targetPort, "exitNode": homeID, "listenPort": unusedPort(t)})["id"].(string)
	home.must("POST", "/forwards/"+selfID+"/start", nil)
	sv := forwardByID(home, selfID)
	echoThrough(t, int(sv["port"].(float64)), "本机就是出口节点")
	eventually(t, "路径是本机", func() bool { return forwardByID(home, selfID)["via"] == "local" })

	// SOCKS5：没有用户名密码时不能开给局域网。
	home.expect("POST", "/assets", map[string]any{"kind": "socks5", "name": "内网", "exitNode": homeID,
		"listen": map[string]any{awayID: map[string]any{"lan": true}}}, 400, "BAD_REQUEST")
	home.must("POST", "/assets", map[string]any{"kind": "socks5", "name": "内网", "exitNode": homeID, "username": "u", "password": "p",
		"listen": map[string]any{awayID: map[string]any{"lan": true}}})
	_ = target
}
