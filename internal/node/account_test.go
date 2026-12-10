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

const testPin = "SHA256:lAhFeu/Qcc7BJ8H5hTmTCGGtG6lMlA25dclywJ/Gi2g"

// 指纹写在配置条目的顶层 relayPin，relay 对象里没有 pin；读回来在 Relay.Pin 里。
func TestAccountRelayPinTopLevel(t *testing.T) {
	a, _ := decodeAccount(`{"version":1,"relay":{"url":"wss://192.0.2.10:8443","token":"tok-0123456789abcdef"},"tunnelKey":"K","nodes":[]}`)
	a.Relay.Pin = testPin
	out, err := a.encode()
	if err != nil {
		t.Fatal(err)
	}
	var shape struct {
		RelayPin string                     `json:"relayPin"`
		Relay    map[string]json.RawMessage `json:"relay"`
	}
	if json.Unmarshal(out, &shape) != nil || shape.RelayPin != testPin {
		t.Fatalf("顶层应有 relayPin:\n%s", out)
	}
	if _, ok := shape.Relay["pin"]; ok {
		t.Fatalf("relay 对象里不该有 pin:\n%s", out)
	}
	b, err := decodeAccount(string(out))
	if err != nil || b.Relay.Pin != testPin {
		t.Fatalf("读回来的指纹不对: %+v %v", b.Relay, err)
	}
	if again, _ := b.encode(); strings.Count(string(again), testPin) != 1 {
		t.Fatalf("再写一次指纹应只出现一次:\n%s", again)
	}
	// 没有指纹时不写 relayPin。
	b.Relay.Pin = ""
	if out, _ := b.encode(); strings.Contains(string(out), "relayPin") {
		t.Fatalf("没有指纹时不该写出 relayPin:\n%s", out)
	}
	// relay 对象里混进来的 pin 不算数：指纹只认顶层的。
	c, _ := decodeAccount(`{"version":1,"relay":{"url":"wss://x","token":"t","pin":"` + testPin + `"},"nodes":[]}`)
	if c.Relay.Pin != "" {
		t.Fatalf("relay 对象里的 pin 不该被读成指纹: %q", c.Relay.Pin)
	}
}

// 『证书指纹的保存与同步』的"旧版 Agent 改写后指纹还在"：旧版只认识它那时的字段，
// 别的顶层字段原样写回。
func TestOldAgentKeepsRelayPin(t *testing.T) {
	a, _ := decodeAccount(`{"version":1,"relay":{"url":"wss://192.0.2.10:8443","token":"tok-0123456789abcdef"},"tunnelKey":"K","nodes":[]}`)
	a.Relay.Pin = testPin
	saved, _ := a.encode()

	// 模拟旧版 Agent：认识的字段读进结构体，其余顶层字段放进 extra；登记一个节点后写回。
	oldKeys := []string{"version", "transport", "relay", "tunnelKey", "nodes", "relayAdmin"}
	var extra map[string]json.RawMessage
	if err := json.Unmarshal(saved, &extra); err != nil {
		t.Fatal(err)
	}
	var known struct {
		Version   int             `json:"version"`
		Relay     json.RawMessage `json:"relay"`
		TunnelKey string          `json:"tunnelKey"`
		Nodes     []Entry         `json:"nodes"`
	}
	if err := json.Unmarshal(saved, &known); err != nil {
		t.Fatal(err)
	}
	for _, k := range oldKeys {
		delete(extra, k)
	}
	known.Nodes = append(known.Nodes, Entry{ID: "n-0123456789ab", Name: "新节点"})
	written := map[string]any{}
	for k, v := range extra {
		written[k] = v
	}
	written["version"], written["relay"], written["tunnelKey"], written["nodes"] = known.Version, known.Relay, known.TunnelKey, known.Nodes
	rewritten, _ := json.Marshal(written)

	b, err := decodeAccount(string(rewritten))
	if err != nil || b.Relay.Pin != testPin || len(b.Nodes) != 1 {
		t.Fatalf("旧版 Agent 改写之后指纹应还在: %+v %v\n%s", b.Relay, err, rewritten)
	}
}

// 经 Relay 地址的管理连接设置写在顶层的 relayAdminDirect：读写往返；没有时不写；
// 旧版 Agent（v0.9.11 起认识 relayAdmin，不认识 relayAdminDirect）改写配置条目之后它还在。
func TestAccountRelayAdminDirect(t *testing.T) {
	a, _ := decodeAccount(`{"version":1,"relay":{"url":"wss://relay.example.com","token":"tok-0123456789abcdef"},"tunnelKey":"K","nodes":[],"relayAdmin":{"node":"n-aaaa1111","addr":"127.0.0.1:8081"}}`)
	if a.RelayAdminDirect != nil {
		t.Fatal("没有时应为 nil")
	}
	if out, _ := a.encode(); strings.Contains(string(out), "relayAdminDirect") {
		t.Fatalf("没有设置时不该写出:\n%s", out)
	}
	a.Relay.Pin = testPin
	a.RelayAdminDirect = &RelayAdminDirect{URL: "wss://relay.example.com", Pin: testPin, Token: strings.Repeat("x", 40)}
	saved, err := a.encode()
	if err != nil {
		t.Fatal(err)
	}
	var shape struct {
		D map[string]string `json:"relayAdminDirect"`
	}
	if json.Unmarshal(saved, &shape) != nil || shape.D["url"] != "wss://relay.example.com" || shape.D["pin"] != testPin || len(shape.D["token"]) != 40 || len(shape.D) != 3 {
		t.Fatalf("relayAdminDirect 的字段不对:\n%s", saved)
	}
	b, err := decodeAccount(string(saved))
	if err != nil || b.RelayAdminDirect == nil || *b.RelayAdminDirect != *a.RelayAdminDirect || b.RelayAdmin == nil || b.RelayAdmin.Node != "n-aaaa1111" {
		t.Fatalf("读回来不对: %+v %v", b, err)
	}
	if again, _ := b.encode(); strings.Count(string(again), `"relayAdminDirect"`) != 1 {
		t.Fatalf("再写一次应只有一份:\n%s", again)
	}
	// 退出登录：令牌为空时不写 token，url、pin 留着。
	b.RelayAdminDirect.Token = ""
	if out, _ := b.encode(); strings.Contains(string(out), `"token": ""`) || !strings.Contains(string(out), `"relayAdminDirect"`) {
		t.Fatalf("删掉令牌之后:\n%s", out)
	}

	// 模拟 v0.9.11～v0.9.13 的 Agent：认识 relayAdmin，改了它（丢掉不认识的子字段）后写回。
	oldKeys := []string{"version", "transport", "relay", "tunnelKey", "nodes", "relayAdmin"}
	var extra map[string]json.RawMessage
	_ = json.Unmarshal(saved, &extra)
	for _, k := range oldKeys {
		delete(extra, k)
	}
	written := map[string]any{}
	for k, v := range extra {
		written[k] = v
	}
	written["version"], written["relay"], written["tunnelKey"], written["nodes"] = 1, map[string]string{"url": "wss://relay.example.com", "token": "tok-0123456789abcdef"}, "K", []Entry{}
	written["relayAdmin"] = map[string]string{"node": "n-bbbb2222", "addr": "127.0.0.1:8081", "token": "admin-0123456789abcdef"}
	rewritten, _ := json.Marshal(written)
	c, err := decodeAccount(string(rewritten))
	if err != nil || c.RelayAdminDirect == nil || *c.RelayAdminDirect != *a.RelayAdminDirect {
		t.Fatalf("旧版 Agent 改写之后 relayAdminDirect 应还在: %+v %v\n%s", c.RelayAdminDirect, err, rewritten)
	}
}
