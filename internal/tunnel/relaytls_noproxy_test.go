package tunnel

import (
	"net/http"
	"testing"
)

// NoEnvProxy 的传输不读环境变量代理，不是 http.DefaultTransport，也不影响默认传输。
func TestTransportNoEnvProxy(t *testing.T) {
	for _, pin := range []string{"", "sha256/AAAA"} {
		c := RelayConfig{URL: "wss://r.example.com", Pin: pin, NoEnvProxy: true}
		tr := c.Transport()
		if tr == http.DefaultTransport || tr.Proxy != nil {
			t.Fatalf("pin=%q: NoEnvProxy 的传输应是 Proxy 为 nil 的克隆", pin)
		}
		if c.Transport() != tr {
			t.Fatalf("pin=%q: 传输应被缓存复用", pin)
		}
	}
	if (RelayConfig{URL: "wss://r.example.com"}).Transport() != http.DefaultTransport {
		t.Fatal("没有指纹也没有 NoEnvProxy 时仍用默认传输")
	}
	if http.DefaultTransport.(*http.Transport).Proxy == nil {
		t.Fatal("默认传输的 Proxy 被改了")
	}
	if (RelayConfig{URL: "wss://r.example.com", Pin: "sha256/AAAA"}).Transport().Proxy == nil {
		t.Fatal("有指纹的传输应保持原有的环境变量代理行为")
	}
}
