package webapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/relay"
)

// 经 Relay 互联的两台 Agent：away 上开的远程终端和端口转发连接报给 Relay；Relay 的管理员
// 断开终端时会话结束、不自动接回、界面上看得到原因；断开一条转发连接时只关这一条。
// 依赖本机的测试 Vaultwarden。
func TestRelaySessionReportEndToEnd(t *testing.T) {
	p := newNodePair(t, "master password 会话上报")
	home, away := p.home, p.away
	home.must("PUT", "/settings", map[string]any{"remoteShell": true})

	byKind := func(kind string) []relay.SessionStat {
		var out []relay.SessionStat
		for _, s := range p.rs.Sessions() {
			if s.Kind == kind {
				out = append(out, s)
			}
		}
		return out
	}

	// 远程终端：报成 shell，名称是对端节点的名称，没有目标地址。
	eventually(t, "away 知道 home 允许打开终端", func() bool {
		for _, r := range away.must("GET", "/terminals?refresh=1", nil)["remotes"].([]any) {
			if r.(map[string]any)["shell"] == true {
				return true
			}
		}
		return false
	})
	sid := away.must("POST", "/sessions", map[string]any{"kind": "remote", "node": p.homeID, "cols": 100, "rows": 30})["session"].(map[string]any)["id"].(string)
	term := away.stream(sid)
	send(t, term, "echo report-$((40+2))\n")
	readUntil(t, term, "report-42")
	eventually(t, "终端报给了 Relay", func() bool { return len(byKind("shell")) == 1 })
	shell := byKind("shell")[0]
	if shell.Name != "家里" || shell.Target != "" || shell.Node != p.homeID {
		t.Fatalf("终端的上报：%+v", shell)
	}

	// 端口转发：每条连接各算一项，目标是这条连接要去的地址，名称是转发的名称。
	target, targetPort := tcpEcho(t)
	listenPort := unusedPort(t)
	created := away.must("POST", "/assets", map[string]any{
		"kind": "tcp", "name": "数据库", "host": "127.0.0.1", "port": targetPort, "exitNode": p.homeID,
		"listen": map[string]any{p.awayID: map[string]any{"auto": true, "port": listenPort}},
	})
	fid := created["id"].(string)
	eventually(t, "转发自动启动", func() bool { return forwardByID(away, fid)["state"] == "listening" })
	dial := func() net.Conn {
		t.Helper()
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", listenPort), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	echo := func(c net.Conn, msg string) error {
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := c.Write([]byte(msg)); err != nil {
			return err
		}
		buf := make([]byte, len(msg))
		for got := 0; got < len(msg); {
			n, err := c.Read(buf[got:])
			if err != nil {
				return err
			}
			got += n
		}
		if string(buf) != msg {
			return fmt.Errorf("回显 %q", buf)
		}
		return nil
	}
	conns := []net.Conn{dial(), dial(), dial()}
	for _, c := range conns {
		if err := echo(c, "hello"); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "三条转发连接都报给了 Relay", func() bool { return len(byKind("tcp")) == 3 })
	ids := map[string]bool{}
	for _, s := range byKind("tcp") {
		if s.Name != "数据库" || s.Target != target {
			t.Fatalf("转发连接的上报：%+v（目标应为 %s）", s, target)
		}
		ids[s.ID] = true
	}
	if len(ids) != 3 {
		t.Fatalf("三条连接的编号应各不相同：%v", ids)
	}
	if len(p.rs.Relays()) != 1 {
		t.Fatalf("两台 Agent 之间应当只有一条中转：%+v", p.rs.Relays())
	}

	// 断开一条转发连接：只关它，别的连接照常，转发还在监听，新的连接可以建立。
	victim := byKind("tcp")[0]
	if found, relayClosed := p.rs.CloseSession(victim.ID); !found || relayClosed {
		t.Fatalf("断开转发连接：found=%v relayClosed=%v", found, relayClosed)
	}
	eventually(t, "Relay 上剩两条转发连接", func() bool { return len(byKind("tcp")) == 2 })
	alive := 0
	for _, c := range conns {
		if echo(c, "again") == nil {
			alive++
		}
	}
	if alive != 2 {
		t.Fatalf("应当正好有 2 条连接还通，实际 %d 条", alive)
	}
	if forwardByID(away, fid)["state"] != "listening" {
		t.Fatal("转发本身应当继续运行")
	}
	if err := echo(dial(), "new conn"); err != nil {
		t.Fatalf("断开一条之后新的连接应当可以建立：%v", err)
	}
	// 终端没有受影响。
	send(t, term, "echo still-$((1+1))\n")
	readUntil(t, term, "still-2")

	// 断开终端：会话结束，界面上看得到原因。
	began := time.Now()
	if found, relayClosed := p.rs.CloseSession(shell.ID); !found || relayClosed {
		t.Fatalf("断开终端：found=%v relayClosed=%v", found, relayClosed)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("Agent 应当在 2 秒内照做，用了 %v", took)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sawReason := false
	for !sawReason {
		kind, data, err := term.Read(ctx)
		if err != nil {
			t.Fatalf("没有等到退出消息：%v", err)
		}
		if kind != websocket.MessageText {
			continue
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["t"] == "exit" {
			// final：告诉界面这不是断线，不要自动重新连接。
			if m["error"] != relayEndedReason || m["final"] != true {
				t.Fatalf("退出消息里的原因：%v", m)
			}
			sawReason = true
		}
	}
	hasSession := func() bool {
		for _, s := range away.must("GET", "/sessions", nil)["sessions"].([]any) {
			if s.(map[string]any)["id"] == sid {
				return true
			}
		}
		return false
	}
	eventually(t, "away 上这个会话没有了", func() bool { return !hasSession() })
	// 不自动接回：过一阵子，away 上没有这个会话，Relay 上也没有再出现终端的通道。
	time.Sleep(4 * time.Second)
	if hasSession() || len(byKind("shell")) != 0 || len(byKind("attach")) != 0 {
		t.Fatalf("被断开的终端又回来了：%+v", p.rs.Sessions())
	}
	// 同一条隧道里的转发连接不受影响，中转没有被关。
	if len(p.rs.Relays()) != 1 || len(byKind("tcp")) != 3 {
		t.Fatalf("中转 %d 条，转发连接 %d 条", len(p.rs.Relays()), len(byKind("tcp")))
	}

	// SSH 资产经出口节点：报成 ssh，带资产的地址和名称；另一台 Agent 的文件报成 files。
	assetID, sshd, _ := fileHost(t, away, "生产库", true)
	fp := ssh.FingerprintSHA256(sshd.HostKey.PublicKey())
	sshSID := away.must("POST", "/sessions", map[string]any{"assetId": assetID, "acceptHostKey": fp, "path": p.homeID, "cols": 80, "rows": 24})["session"].(map[string]any)["id"].(string)
	filesSID := away.must("POST", "/files", map[string]any{"node": p.homeID})["session"].(map[string]any)["id"].(string)
	eventually(t, "SSH 终端和文件会话报给了 Relay", func() bool { return len(byKind("ssh")) == 1 && len(byKind("files")) == 1 })
	sshSess, filesSess := byKind("ssh")[0], byKind("files")[0]
	var assetAddr string
	for _, a := range away.must("GET", "/assets", nil)["assets"].([]any) {
		if m := a.(map[string]any); m["id"] == assetID {
			assetAddr = net.JoinHostPort(m["host"].(string), fmt.Sprint(m["port"]))
		}
	}
	if sshSess.Name != "生产库" || sshSess.Target != assetAddr || assetAddr == "" {
		t.Fatalf("SSH 终端的上报：%+v（资产地址 %s）", sshSess, assetAddr)
	}
	if filesSess.Name != "家里" || filesSess.Target != "" {
		t.Fatalf("文件会话的上报：%+v", filesSess)
	}
	gone := func(id string) bool {
		for _, s := range away.must("GET", "/sessions", nil)["sessions"].([]any) {
			if s.(map[string]any)["id"] == id {
				return false
			}
		}
		return true
	}
	// 断开这两个：本机的会话结束，过一阵子也没有自己接回来（它们的载体断了本来是会续传的）。
	for _, target := range []relay.SessionStat{sshSess, filesSess} {
		if found, relayClosed := p.rs.CloseSession(target.ID); !found || relayClosed {
			t.Fatalf("断开 %s：found=%v relayClosed=%v", target.Kind, found, relayClosed)
		}
	}
	eventually(t, "SSH 终端和文件会话都结束了", func() bool { return gone(sshSID) && gone(filesSID) })
	time.Sleep(4 * time.Second)
	if !gone(sshSID) || !gone(filesSID) || len(byKind("ssh")) != 0 || len(byKind("files")) != 0 {
		t.Fatalf("被断开的会话又回来了：%+v", p.rs.Sessions())
	}
	if len(p.rs.Relays()) != 1 || len(byKind("tcp")) != 3 {
		t.Fatalf("中转 %d 条，转发连接 %d 条", len(p.rs.Relays()), len(byKind("tcp")))
	}

	// 两次断开都记进了 away 的连接日志，含种类、名称和目标。
	log := p.awayConn.String()
	for _, want := range []string{"Relay 管理员断开了会话", "kind=tcp", "name=数据库", "target=" + target, "kind=shell", "name=家里",
		"kind=ssh", "name=生产库", "target=" + assetAddr, "kind=files"} {
		if !strings.Contains(log, want) {
			t.Errorf("away 的连接日志里没有 %q:\n%s", want, log)
		}
	}
}
