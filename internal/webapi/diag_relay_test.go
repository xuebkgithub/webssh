package webapi

import (
	"strings"
	"testing"
)

// Relay 自己拒绝时（停用、邮箱不符、共享令牌已关），诊断页显示它给出的说明，
// 不说成"不像是 Relay"。
func TestRelayRefusalVerdict(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   string
	}{
		{403, `{"code":"USER_DISABLED","message":"这个 Relay 用户已被停用，请联系 Relay 的管理员"}`, "已被停用"},
		{403, `{"code":"USER_MISMATCH","message":"这个 Relay 令牌属于另一个邮箱"}`, "属于另一个邮箱"},
		{401, `{"code":"SHARED_TOKEN_DISABLED","message":"这个 Relay 不再接受共享令牌"}`, "不再接受共享令牌"},
		{426, `{"code":"PROTO_UNSUPPORTED","message":"协议版本不兼容，请先更新 Agent"}`, "请先更新 Agent"},
	} {
		got, ok := relayRefusal(c.status, []byte(c.body))
		if !ok || !strings.Contains(got, c.want) || !strings.HasPrefix(got, "Relay 连得上，但它拒绝了") {
			t.Errorf("%d %s → %q %v", c.status, c.body, got, ok)
		}
	}
	// 令牌不对沿用原来的说法；不是 Relay 的应答不算。
	if got, ok := relayRefusal(401, []byte(`{"code":"UNAUTHORIZED","message":"令牌不正确"}`)); !ok || got != "Relay 连得上，但令牌不对" {
		t.Errorf("UNAUTHORIZED → %q %v", got, ok)
	}
	for _, body := range []string{``, `<html>403 Forbidden</html>`, `{"error":"nope"}`, `{"code":"","message":"x"}`} {
		if got, ok := relayRefusal(403, []byte(body)); ok {
			t.Errorf("%q 不是 Relay 的拒绝，却得到 %q", body, got)
		}
	}
	// 说明太长的截短：它来自对端。
	long := `{"code":"X","message":"` + strings.Repeat("长", 2000) + `"}`
	if got, _ := relayRefusal(403, []byte(long)); len([]rune(got)) > 260 {
		t.Errorf("说明没有截短: %d 个字符", len([]rune(got)))
	}
}
