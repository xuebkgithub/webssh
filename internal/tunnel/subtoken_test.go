package tunnel

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xuebkgithub/webssh/internal/relay"
)

func subRelay(t *testing.T) (cfg RelayConfig, rec *recorder) {
	t.Helper()
	subs, _ := relay.LoadSubtokens("")
	rs := relay.New(relay.Config{Token: "secret-token-0123456789", Subtokens: subs}, quiet)
	_, token, err := rs.AddUser("alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	rec = &recorder{}
	srv := httptest.NewServer(rec.wrap(rs.Handler()))
	t.Cleanup(srv.Close)
	return RelayConfig{URL: "ws" + strings.TrimPrefix(srv.URL, "http"), Token: token, User: "alice@example.com"}, rec
}

func TestCreateDeleteSubtoken(t *testing.T) {
	cfg, _ := subRelay(t)
	ctx := context.Background()
	g, err := CreateSubtoken(ctx, cfg, "n-client01", []string{"office"}, time.Hour, "笔记本")
	if err != nil {
		t.Fatal(err)
	}
	if g.ID == "" || g.Token == "" || !g.Expires.After(time.Now()) {
		t.Fatalf("授权不完整: %+v", g)
	}
	// 用子令牌自己不能再签发。
	sub := cfg
	sub.Token = g.Token
	if _, err := CreateSubtoken(ctx, sub, "n-client02", nil, time.Hour, ""); !errors.Is(err, ErrSubtokenForbidden) {
		t.Fatalf("子令牌签发子令牌: %v", err)
	}
	if err := DeleteSubtoken(ctx, cfg, g.ID); err != nil {
		t.Fatal(err)
	}
	// 再删一次（404）视为成功。
	if err := DeleteSubtoken(ctx, cfg, g.ID); err != nil {
		t.Fatalf("重复删除: %v", err)
	}
	// 非法参数：ttl 超过 30 天。
	if _, err := CreateSubtoken(ctx, cfg, "n-client01", nil, 31*24*time.Hour, ""); !errors.Is(err, ErrRelayUnavailable) {
		t.Fatalf("超长 ttl: %v", err)
	}
}

func TestCreateSubtokenOldRelay(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
	t.Cleanup(srv.Close)
	cfg := RelayConfig{URL: "ws" + strings.TrimPrefix(srv.URL, "http"), Token: "tok"}
	if _, err := CreateSubtoken(context.Background(), cfg, "n-client01", nil, time.Hour, ""); !errors.Is(err, ErrSubtokenUnsupported) {
		t.Fatalf("旧版 Relay: %v", err)
	}
	if err := DeleteSubtoken(context.Background(), cfg, "abc"); err != nil {
		t.Fatalf("旧版 Relay 删除应视为成功: %v", err)
	}
}

func TestExitOnToken(t *testing.T) {
	cfg, rec := subRelay(t)
	g, err := CreateSubtoken(context.Background(), cfg, "n-client01", nil, time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	cur := cfg
	cur.Token = g.Token
	got := make(chan SubtokenGrant, 4)
	e := &Exit{NodeID: "n-client01", HostKey: newSigner(t), TunnelPub: newSigner(t).PublicKey(), Log: quiet,
		RelayFunc: func() RelayConfig { mu.Lock(); defer mu.Unlock(); return cur },
		OnToken: func(id, token string, exp time.Time) {
			got <- SubtokenGrant{ID: id, Token: token, Expires: exp}
			mu.Lock()
			cur.Token = token
			mu.Unlock()
		}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go e.Run(ctx)
	var n SubtokenGrant
	select {
	case n = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("没收到新令牌")
	}
	if n.ID != g.ID || n.Token == "" || n.Token == g.Token || !n.Expires.After(time.Now().Add(24*time.Hour)) {
		t.Fatalf("新令牌不对: %+v", n)
	}
	// 之后拨入数据连接用新令牌。
	e.serve(ctx, "no-such-conn")
	h := rec.get("/v1/accept")
	if h == nil || h.Get("Authorization") != "Bearer "+n.Token {
		t.Fatalf("/v1/accept 没用新令牌: %v", h)
	}
}

func TestExitIgnoresTokenWithoutHook(t *testing.T) {
	cfg, _ := subRelay(t)
	g, err := CreateSubtoken(context.Background(), cfg, "n-client01", nil, time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	sub := cfg
	sub.Token = g.Token
	e := &Exit{NodeID: "n-client01", Relay: sub, HostKey: newSigner(t), TunnelPub: newSigner(t).PublicKey(), Log: quiet}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go e.Run(ctx)
	waitFor(t, func() bool { return e.Status().Connected })
	time.Sleep(200 * time.Millisecond) // 让 token 消息到达
	if !e.Status().Connected {
		t.Fatal("收到 token 消息后连接断了")
	}
}

func TestRelayErrorSubtokenCodes(t *testing.T) {
	for code, want := range map[string]error{"SUBTOKEN_EXPIRED": ErrSubtokenExpired, "SUBTOKEN_FORBIDDEN": ErrSubtokenForbidden} {
		rec := httptest.NewRecorder()
		rec.WriteHeader(401)
		_, _ = rec.WriteString(`{"code":"` + code + `","message":"m"}`)
		if err := relayError(rec.Result(), nil); !errors.Is(err, want) {
			t.Fatalf("%s: %v", code, err)
		}
	}
}
