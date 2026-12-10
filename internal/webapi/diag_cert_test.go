package webapi

import (
	"strings"
	"testing"

	"github.com/xuebkgithub/webssh/internal/netprobe"
	"github.com/xuebkgithub/webssh/internal/relaypin"
)

// 诊断页对 Relay 证书的两种问题分别下结论，结论里带对方证书的指纹。
func TestJudgeRelayCert(t *testing.T) {
	pin := "SHA256:" + strings.Repeat("A", 43)
	for issue, want := range map[string]string{relaypin.Mismatch: "冒充", relaypin.Untrusted: "不受系统信任"} {
		p := &relayProbe{Result: netprobe.Result{Stage: netprobe.StageTLS, Error: "x", CertIssue: issue, CertPin: pin}}
		judgeRelay(p, nil)
		if p.Kind != "error" || !strings.Contains(p.Verdict, want) || !strings.Contains(p.Verdict, pin) {
			t.Errorf("%s: %q %q", issue, p.Kind, p.Verdict)
		}
	}
	// 别的 TLS 失败照旧。
	p := &relayProbe{Result: netprobe.Result{Stage: netprobe.StageTLS, Error: "超时"}}
	judgeRelay(p, nil)
	if p.Kind != "error" || !strings.Contains(p.Verdict, "TLS 握手") {
		t.Errorf("%q", p.Verdict)
	}
}
