package tunnel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/relay"
)

const e2eAdminToken = "admin-0123456789abcdef-0123456789"

func adminJSON(t *testing.T, method, url string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	req.Header.Set("Authorization", "Bearer "+e2eAdminToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

// 两个用户各一对真实的隧道端点跑流量，管理员经管理接口看到各自的流量和中转，
// 关闭其中一条、断开其中一人，另一人的转发不中断。
func TestAdminOverRealTunnels(t *testing.T) {
	rs := relay.New(relay.Config{Token: "secret-token-0123456789", AdminToken: e2eAdminToken}, quiet)
	_, at, _ := rs.AddUser("alice@example.com", "")
	_, bt, _ := rs.AddUser("bob@example.com", "")
	srv := httptest.NewServer(rs.Handler())
	t.Cleanup(srv.Close)
	adm := httptest.NewServer(rs.AdminHandler())
	t.Cleanup(adm.Close)
	ctx := context.Background()

	alice := newParty(t, srv.URL, at, "alice@example.com", "office")
	bob := newParty(t, srv.URL, bt, "bob@example.com", "office")
	target := echoServer(t)
	ac, err := alice.dialer.Dial(ctx, "office", target)
	if err != nil {
		t.Fatal(err)
	}
	bc, err := bob.dialer.Dial(ctx, "office", target)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, ac, string(make([]byte, 20000)))
	roundTrip(t, bc, "bob")

	// 概览：两个用户都在线，各有一个节点和一条中转，有流量。
	var ov map[string]any
	waitFor(t, func() bool {
		_, ov = adminJSON(t, "GET", adm.URL+"/admin/v1/overview")
		return ov["relays"].(map[string]any)["active"] == 2.0 && ov["traffic"].(map[string]any)["bytesUp"].(float64) > 20000
	})
	if u := ov["users"].(map[string]any); u["total"] != 2.0 || u["online"] != 2.0 || ov["nodesOnline"] != 2.0 {
		t.Fatalf("概览: %v", ov)
	}
	// 用户列表：Alice 的流量比 Bob 多（隧道里是密文，Relay 看到的字节数比明文多）。
	_, users := adminJSON(t, "GET", adm.URL+"/admin/v1/users?state=online")
	var aliceUp, bobUp float64
	for _, it := range users["items"].([]any) {
		u := it.(map[string]any)
		switch u["email"] {
		case "alice@example.com":
			aliceUp = u["bytesUp"].(float64)
		case "bob@example.com":
			bobUp = u["bytesUp"].(float64)
		}
	}
	if aliceUp < 20000 || bobUp == 0 || bobUp >= aliceUp {
		t.Fatalf("两人的上行流量: alice=%v bob=%v", aliceUp, bobUp)
	}

	// 关闭 Alice 的那条中转：她的连接断开，Bob 的不受影响；她的隧道随后可以重建。
	_, relays := adminJSON(t, "GET", adm.URL+"/admin/v1/relays?user=alice@example.com")
	if relays["total"] != 1.0 {
		t.Fatalf("Alice 的中转: %v", relays)
	}
	id := relays["items"].([]any)[0].(map[string]any)["id"].(string)
	if code, m := adminJSON(t, "POST", adm.URL+"/admin/v1/relays/"+id+"/close"); code != 200 || m["closed"] != true {
		t.Fatalf("关闭中转: %d %v", code, m)
	}
	_ = ac.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := ac.Read(make([]byte, 1)); err == nil {
		t.Fatal("中转被关闭后 Alice 的连接应断开")
	}
	roundTrip(t, bc, "bob 不受影响")
	if !alice.exit.Status().Connected {
		t.Fatal("关闭一条中转不该让 Alice 的节点下线")
	}
	ac2, err := alice.dialer.Dial(ctx, "office", target)
	if err != nil {
		t.Fatalf("中转被关闭后 Alice 重新连接: %v", err)
	}
	roundTrip(t, ac2, "alice 回来了")

	// 断开 Bob（不停用）：他的连接断开，节点自己重新上线；Alice 的转发不中断。
	if code, m := adminJSON(t, "POST", adm.URL+"/admin/v1/users/bob@example.com/kick"); code != 200 || m["closed"].(float64) < 3 {
		t.Fatalf("断开 Bob: %d %v", code, m)
	}
	_ = bc.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := bc.Read(make([]byte, 1)); err == nil {
		t.Fatal("被断开后 Bob 的连接应断开")
	}
	roundTrip(t, ac2, "alice 不受影响")
	// 先等它确实掉线，再等它退避 1 秒后重新上线：不然读到的可能还是断开之前的"在线"。
	waitFor(t, func() bool { return !bob.exit.Status().Connected })
	waitFor(t, func() bool { return bob.exit.Status().Connected })
	bc2, err := bob.dialer.Dial(ctx, "office", target)
	if err != nil {
		t.Fatalf("被断开（没有停用）后 Bob 重新连接: %v", err)
	}
	roundTrip(t, bc2, "bob 回来了")

	// 审计里有这两次操作，新的在前。
	_, audit := adminJSON(t, "GET", adm.URL+"/admin/v1/audit")
	its := audit["items"].([]any)
	if audit["total"] != 2.0 || its[0].(map[string]any)["action"] != "user.kick" || its[1].(map[string]any)["action"] != "relay.close" {
		t.Fatalf("审计: %v", audit)
	}
}
