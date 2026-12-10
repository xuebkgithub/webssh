package netprobe

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/relaypin"
)

func TestDoStages(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("hi")) }))
	defer srv.Close()
	base := srv.Client().Transport.(*http.Transport)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	r := Do(req, base, 16)
	if !r.OK || r.Status != 200 || string(r.Body) != "hi" || r.Stage != "" {
		t.Fatalf("结果不对: %+v", r)
	}
	if r.TLSMs <= 0 || r.TotalMs <= 0 || r.Addr == "" || r.CertExpires == nil {
		t.Errorf("应当量到握手耗时、地址和证书到期时间: %+v", r)
	}

	// 证书不被信任：停在握手。
	req, _ = http.NewRequest(http.MethodGet, srv.URL, nil)
	if r := Do(req, &http.Transport{}, 16); r.OK || r.Stage != StageTLS || r.Error == "" {
		t.Errorf("不信任的证书应当停在握手: %+v", r)
	}

	// 没人监听：停在连接。
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	req, _ = http.NewRequest(http.MethodGet, "http://"+addr, nil)
	if r := Do(req, &http.Transport{}, 16); r.OK || r.Stage != StageConnect {
		t.Errorf("连不上应当停在连接: %+v", r)
	}

	// 服务器不回应：停在等待响应，原因是超时。
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer hang.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, hang.URL, nil)
	if r := Do(req, &http.Transport{}, 16); r.OK || r.Stage != StageResponse || r.Error != "超时" {
		t.Errorf("不回应应当停在等待响应: %+v", r)
	}
}

// 连 Relay 时的两种证书问题分别报告，并带回对方证书的指纹。
func TestCertIssues(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer srv.Close()
	pin := relaypin.OfCert(srv.Certificate())

	// 没有固定指纹：自签证书不受系统信任。
	req, _ := http.NewRequest("GET", srv.URL, nil)
	r := Do(req, nil, 100)
	if r.OK || r.Stage != StageTLS || r.CertIssue != relaypin.Untrusted || r.CertPin != pin {
		t.Fatalf("没有指纹: %+v", r)
	}

	// 固定了别的指纹：指纹不一致。
	base := &http.Transport{TLSClientConfig: relaypin.ClientConfig("SHA256:" + strings.Repeat("A", 43))}
	req, _ = http.NewRequest("GET", srv.URL, nil)
	r = Do(req, base, 100)
	if r.OK || r.CertIssue != relaypin.Mismatch || r.CertPin != pin || !strings.Contains(r.Error, "指纹") {
		t.Fatalf("指纹不对: %+v", r)
	}

	// 指纹相同：成功，没有证书问题。
	base = &http.Transport{TLSClientConfig: relaypin.ClientConfig(pin)}
	req, _ = http.NewRequest("GET", srv.URL, nil)
	if r = Do(req, base, 100); !r.OK || r.CertIssue != "" || r.Status != 200 {
		t.Fatalf("指纹相同: %+v", r)
	}
}
