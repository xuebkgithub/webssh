package netprobe

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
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
