package node

import (
	"encoding/json"
	"strings"
	"testing"
)

// 配置条目里的管理连接设置：可选，省略时不出现，和别的字段互不影响；
// 这个版本不认识的字段原样保留。
func TestAccountRelayAdminRoundTrip(t *testing.T) {
	// 旧数据：没有 relayAdmin，带一个将来的字段。
	old := `{"version":1,"relay":{"url":"wss://r.example.com","token":"tok-0123456789abcdef"},"tunnelKey":"K","nodes":[{"id":"n-aaaa1111","name":"甲","hostKey":"H","enrolledAt":"2026-12-01"}],"future":{"x":1}}`
	a, err := decodeAccount(old)
	if err != nil {
		t.Fatal(err)
	}
	if a.RelayAdmin != nil || a.Relay.Token != "tok-0123456789abcdef" || len(a.Nodes) != 1 {
		t.Fatalf("旧数据读出来不对: %+v", a)
	}
	out, err := a.encode()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "relayAdmin") {
		t.Fatalf("没有设置时不该写出 relayAdmin:\n%s", out)
	}
	// 写出去时带缩进，所以比较解析后的值，不比较原始的字节。
	var back struct {
		Future map[string]int `json:"future"`
	}
	if json.Unmarshal(out, &back) != nil || len(back.Future) != 1 || back.Future["x"] != 1 {
		t.Fatalf("不认识的字段没有原样保留:\n%s", out)
	}

	// 设置之后写出去、再读回来。
	a.RelayAdmin = &RelayAdmin{Node: "n-aaaa1111", Addr: "127.0.0.1:8081", Token: "admin-0123456789abcdef"}
	out, err = a.encode()
	if err != nil {
		t.Fatal(err)
	}
	var shape struct {
		RelayAdmin map[string]string `json:"relayAdmin"`
	}
	if json.Unmarshal(out, &shape) != nil || shape.RelayAdmin["node"] != "n-aaaa1111" || shape.RelayAdmin["addr"] != "127.0.0.1:8081" || shape.RelayAdmin["token"] != "admin-0123456789abcdef" || len(shape.RelayAdmin) != 3 {
		t.Fatalf("relayAdmin 的字段名不对:\n%s", out)
	}
	b, err := decodeAccount(string(out))
	if err != nil || b.RelayAdmin == nil || *b.RelayAdmin != *a.RelayAdmin {
		t.Fatalf("读回来不对: %+v %v", b.RelayAdmin, err)
	}
	if b.Relay.Token != "tok-0123456789abcdef" || len(b.Nodes) != 1 || b.TunnelKey != "K" {
		t.Fatalf("别的字段受了影响: %+v", b)
	}
	// 读回来之后它不该还留在"不认识的字段"里，否则写出去会有两份。
	out2, _ := b.encode()
	if strings.Count(string(out2), `"relayAdmin"`) != 1 || !strings.Contains(string(out2), `"future"`) {
		t.Fatalf("再写一次的结果不对:\n%s", out2)
	}

	// 退出登录：只删令牌，节点和地址留着；令牌为空时不写 token 这个键。
	b.RelayAdmin.Token = ""
	out3, _ := b.encode()
	if strings.Contains(string(out3), "admin-0123456789abcdef") || strings.Contains(string(out3), `"token": ""`) || !strings.Contains(string(out3), "127.0.0.1:8081") {
		t.Fatalf("删掉令牌之后:\n%s", out3)
	}
	// 整个清掉。
	b.RelayAdmin = nil
	out4, _ := b.encode()
	if strings.Contains(string(out4), "relayAdmin") {
		t.Fatalf("清掉之后还在:\n%s", out4)
	}

	// 空的备注是空配置；坏的 JSON 报错，不当成空配置（免得覆盖用户数据）。
	if e, err := decodeAccount("  "); err != nil || e.Version != 1 || e.RelayAdmin != nil {
		t.Fatalf("空备注: %+v %v", e, err)
	}
	if _, err := decodeAccount("{坏的"); err != ErrBadConfig {
		t.Fatalf("坏的 JSON: %v", err)
	}
}
