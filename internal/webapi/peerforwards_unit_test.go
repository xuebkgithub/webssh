package webapi

import (
	"errors"
	"strings"
	"testing"

	"github.com/xuebkgithub/webssh/internal/tunnel"
)

// 对方给的转发列表不能原样交给浏览器：ID 会被拼进请求的路径里。
func TestCleanPeerForwards(t *testing.T) {
	raw := []byte(`[
		{"id":"6f1c2d3e-0000-4000-8000-000000000001","name":"库","kind":"tcp","state":"listening","listen":"127.0.0.1:5432","port":5432,"conns":2,"evil":"x"},
		{"id":"../../lock","name":"坏的","kind":"tcp","state":"stopped"},
		{"id":"a?b","name":"坏的","kind":"tcp","state":"stopped"},
		{"id":"","name":"没有 ID","kind":"tcp","state":"stopped"},
		{"id":"ok-2","name":"状态不认识","kind":"tcp","state":"exploded"}
	]`)
	list, err := cleanPeerForwards(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != "6f1c2d3e-0000-4000-8000-000000000001" || list[0].Name != "库" || list[0].Conns != 2 {
		t.Fatalf("只应留下 ID 和状态都合规的那一条: %+v", list)
	}
	if _, err := cleanPeerForwards([]byte(`{"not":"a list"}`)); err == nil {
		t.Fatal("不是数组应当报错")
	}
	if list, err := cleanPeerForwards([]byte(`[]`)); err != nil || list == nil || len(list) != 0 {
		t.Fatalf("空数组应得到空的列表: %v %v", list, err)
	}
}

func TestCleanPeerForwardsClipsText(t *testing.T) {
	long := strings.Repeat("长", 2000)
	list, err := cleanPeerForwards([]byte(`[{"id":"ok","name":"` + long + `","kind":"tcp","state":"error","error":"` + long + `","lastError":"` + long + `"}]`))
	if err != nil || len(list) != 1 {
		t.Fatalf("%v %v", list, err)
	}
	for what, v := range map[string]string{"name": list[0].Name, "error": list[0].Error, "lastError": list[0].LastError} {
		if n := len([]rune(v)); n > 300 {
			t.Fatalf("%s 应截到 300 个字以内，实际 %d", what, n)
		}
	}
}

// 管理另一台 Agent 的转发时，隧道给的各种错误变成什么应答。
func TestPeerForwardError(t *testing.T) {
	s := &Server{}
	cases := []struct {
		name   string
		err    error
		start  bool
		status int
		code   string
		has    string
	}{
		{"版本不支持", tunnel.ErrForwardsUnsupported, true, 502, "PEER_FORWARDS_UNSUPPORTED", "更新"},
		{"没有允许", tunnel.ErrForwardsDisabled, true, 403, "PEER_FORWARDS_DISABLED", "开关"},
		{"保险库锁着", &tunnel.ForwardCtlError{Code: "PEER_VAULT_LOCKED"}, true, 409, "PEER_VAULT_LOCKED", "解锁"},
		{"没有这条转发", &tunnel.ForwardCtlError{Code: "NOT_FOUND"}, true, 404, "NOT_FOUND", "没有这条转发"},
		{"端口被占用", &tunnel.ForwardCtlError{Code: "FORWARD_PORT_IN_USE", Message: "本机的端口 1080 已经被别的程序占用"}, true, 409, "FORWARD_PORT_IN_USE", "1080"},
		{"没有权限", &tunnel.ForwardCtlError{Code: "FORWARD_PORT_DENIED", Message: "没有权限监听端口 80"}, true, 403, "FORWARD_PORT_DENIED", "80"},
		// 增量 Spec：其余启动失败都是 502 FORWARD_FAILED，包括对方说转发的设置不完整。
		{"设置不完整", &tunnel.ForwardCtlError{Code: "BAD_REQUEST", Message: "这条转发的设置不完整"}, true, 502, "FORWARD_FAILED", "设置不完整"},
		{"对方忙", &tunnel.ForwardCtlError{Code: "BUSY"}, true, 502, "FORWARD_FAILED", "办公室"},
		{"停止时对方忙", &tunnel.ForwardCtlError{Code: "BUSY"}, false, 502, "FORWARD_FAILED", "停止"},
		// 列出时对方答了一个错误码：不能说成"出口节点连不上这台主机"。
		{"列表出错", &tunnel.TargetError{Reason: "INTERNAL"}, true, 502, "FORWARD_FAILED", "办公室"},
	}
	for _, c := range cases {
		err := s.peerForwardError(c.err, "办公室", c.start)
		var ae *apiError
		if !errors.As(err, &ae) || ae.Status != c.status || ae.Code != c.code || !strings.Contains(ae.Message, c.has) {
			t.Errorf("%s: 得到 %+v，期望 %d %s，说明里有 %q", c.name, err, c.status, c.code, c.has)
		}
	}
	// 对方给的原因很长：截短。
	long := &tunnel.ForwardCtlError{Code: "FORWARD_FAILED", Message: strings.Repeat("长", 5000)}
	var ae *apiError
	if err := s.peerForwardError(long, "办公室", true); !errors.As(err, &ae) || len([]rune(ae.Message)) > 400 {
		t.Errorf("对方给的原因应当截短")
	}
	// 对方在列表的错误码里塞了很长的内容：不带进应答。
	junk := &tunnel.TargetError{Reason: strings.Repeat("x", 5000)}
	if err := s.peerForwardError(junk, "办公室", true); !errors.As(err, &ae) || len(ae.Message) > 400 {
		t.Errorf("列表的错误码不该原样带进应答")
	}
}
