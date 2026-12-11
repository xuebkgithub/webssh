package relay

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestSubtokens(t *testing.T) (*Subtokens, string, *time.Time) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "subtokens.json")
	s, err := LoadSubtokens(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	return s, path, &now
}

func TestSubtokenIssueLookup(t *testing.T) {
	s, _, _ := newTestSubtokens(t)
	st, tok, err := s.Issue("a@x.com", "client-1", []string{"gate-1"}, SubtokenTTL, "笔记本")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(st.ID, "st-") || len(st.ID) != 15 {
		t.Fatalf("编号不对: %q", st.ID)
	}
	got, viaPrev, ok, err := s.Lookup(tok)
	if err != nil || !ok || viaPrev {
		t.Fatalf("Lookup = %v %v %v", viaPrev, ok, err)
	}
	if got.Scope != "a@x.com" || got.Node != "client-1" || got.ID != st.ID {
		t.Fatalf("got %+v", got)
	}
	if _, _, ok, _ := s.Lookup("nope"); ok {
		t.Fatal("不认识的令牌不该通过")
	}
}

func TestSubtokenFileHasNoToken(t *testing.T) {
	s, path, _ := newTestSubtokens(t)
	_, tok, err := s.Issue("a@x.com", "client-1", nil, time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), tok) {
		t.Fatal("文件里不该有令牌原文")
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("权限 %v", fi.Mode().Perm())
	}
}

func TestSubtokenReload(t *testing.T) {
	s, path, _ := newTestSubtokens(t)
	_, tok, _ := s.Issue("a@x.com", "client-1", []string{"gate-1"}, 24*time.Hour, "")
	s2, err := LoadSubtokens(path)
	if err != nil {
		t.Fatal(err)
	}
	s2.now = s.now
	st, _, ok, err := s2.Lookup(tok)
	if err != nil || !ok || st.Node != "client-1" || len(st.Connect) != 1 {
		t.Fatalf("reload: %+v %v %v", st, ok, err)
	}
}

func TestSubtokenBadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "subtokens.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSubtokens(path); err == nil {
		t.Fatal("坏文件应该报错")
	}
	if s, err := LoadSubtokens(""); err != nil || s == nil {
		t.Fatal("空路径应只放内存")
	}
}

func TestSubtokenExpired(t *testing.T) {
	s, _, now := newTestSubtokens(t)
	_, tok, _ := s.Issue("a@x.com", "client-1", nil, time.Hour, "")
	*now = now.Add(2 * time.Hour)
	if _, _, _, err := s.Lookup(tok); !errors.Is(err, ErrSubtokenExpired) {
		t.Fatalf("err = %v", err)
	}
}

func TestSubtokenDeleteOtherScope(t *testing.T) {
	s, _, _ := newTestSubtokens(t)
	st, tok, _ := s.Issue("a@x.com", "client-1", nil, time.Hour, "")
	if err := s.Delete("b@x.com", st.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if _, _, ok, _ := s.Lookup(tok); !ok {
		t.Fatal("原令牌应仍可用")
	}
	if err := s.Delete("a@x.com", st.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := s.Lookup(tok); ok {
		t.Fatal("删除后不该可用")
	}
	if err := s.Delete("a@x.com", st.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestSubtokenDeleteScope(t *testing.T) {
	s, _, _ := newTestSubtokens(t)
	a, _, _ := s.Issue("a@x.com", "client-1", nil, time.Hour, "")
	_, tb, _ := s.Issue("b@x.com", "client-1", nil, time.Hour, "")
	ids := s.DeleteScope("a@x.com")
	if len(ids) != 1 || ids[0] != a.ID {
		t.Fatalf("ids = %v", ids)
	}
	if _, _, ok, _ := s.Lookup(tb); !ok {
		t.Fatal("别的范围不受影响")
	}
}

func TestSubtokenRotateOverlap(t *testing.T) {
	s, path, now := newTestSubtokens(t)
	st, old, _ := s.Issue("a@x.com", "client-1", nil, SubtokenTTL, "")
	// 还不到轮换时间
	if _, _, rotated, err := s.RotateIfDue(st.ID); err != nil || rotated {
		t.Fatalf("不该轮换: %v %v", rotated, err)
	}
	*now = now.Add(8 * 24 * time.Hour)
	nw, st2, rotated, err := s.RotateIfDue(st.ID)
	if err != nil || !rotated || nw == "" || nw == old {
		t.Fatalf("rotate: %v %v", rotated, err)
	}
	if !st2.Pending || !st2.Expires.Equal(now.Add(SubtokenTTL)) {
		t.Fatalf("st2 = %+v", st2)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), nw) || strings.Contains(string(raw), old) {
		t.Fatal("文件里不该有令牌原文")
	}
	// 轮换中不重复轮换
	if _, _, again, _ := s.RotateIfDue(st.ID); again {
		t.Fatal("新令牌还没用过，不该再轮换")
	}
	if _, via, ok, err := s.Lookup(old); !ok || !via || err != nil {
		t.Fatalf("旧令牌应可用: %v %v %v", via, ok, err)
	}
	// 新令牌用一次，旧令牌失效
	if got, via, ok, err := s.Lookup(nw); !ok || via || err != nil || got.Pending {
		t.Fatalf("新令牌: %+v %v %v %v", got, via, ok, err)
	}
	if _, _, _, err := s.Lookup(old); !errors.Is(err, ErrSubtokenExpired) {
		t.Fatalf("旧令牌 err = %v", err)
	}
	// 重新加载后仍然如此
	s2, _ := LoadSubtokens(path)
	s2.now = s.now
	if _, _, ok, err := s2.Lookup(nw); !ok || err != nil {
		t.Fatalf("reload 新令牌: %v %v", ok, err)
	}
}

func TestSubtokenRotateOverlapTimeout(t *testing.T) {
	s, _, now := newTestSubtokens(t)
	st, old, _ := s.Issue("a@x.com", "client-1", nil, SubtokenTTL, "")
	*now = now.Add(8 * 24 * time.Hour)
	nw, _, _, _ := s.RotateIfDue(st.ID)
	*now = now.Add(SubtokenOverlap + time.Second)
	if _, _, _, err := s.Lookup(old); !errors.Is(err, ErrSubtokenExpired) {
		t.Fatalf("旧令牌 err = %v", err)
	}
	if _, _, ok, err := s.Lookup(nw); !ok || err != nil {
		t.Fatalf("新令牌: %v %v", ok, err)
	}
}

func TestSubtokenReissue(t *testing.T) {
	s, _, now := newTestSubtokens(t)
	st, old, _ := s.Issue("a@x.com", "client-1", nil, SubtokenTTL, "")
	*now = now.Add(8 * 24 * time.Hour)
	n1, _, _, _ := s.RotateIfDue(st.ID)
	prevUntil := now.Add(SubtokenOverlap)
	*now = now.Add(time.Hour)
	n2, st2, err := s.Reissue(st.ID)
	if err != nil || n2 == n1 || !st2.Pending || !st2.PrevUntil.Equal(prevUntil) {
		t.Fatalf("reissue: %+v %v", st2, err)
	}
	if _, _, ok, _ := s.Lookup(n1); ok {
		t.Fatal("没用过的新令牌应作废")
	}
	if _, via, ok, err := s.Lookup(old); !ok || !via || err != nil {
		t.Fatalf("旧令牌仍在重叠期: %v %v %v", via, ok, err)
	}
	if _, _, ok, err := s.Lookup(n2); !ok || err != nil {
		t.Fatalf("n2: %v %v", ok, err)
	}
	if _, _, err := s.Reissue("st-000000000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestSubtokenIssueLimits(t *testing.T) {
	s, _, _ := newTestSubtokens(t)
	if _, _, err := s.Issue("a@x.com", "client-1", nil, SubtokenTTL+time.Second, ""); err == nil {
		t.Fatal("ttl 超限应报错")
	}
	if _, _, err := s.Issue("a@x.com", "client-1", nil, 0, ""); err == nil {
		t.Fatal("ttl 0 应报错")
	}
	nine := []string{"gate-1", "gate-2", "gate-3", "gate-4", "gate-5", "gate-6", "gate-7", "gate-8", "gate-9"}
	if _, _, err := s.Issue("a@x.com", "client-1", nine, time.Hour, ""); err == nil {
		t.Fatal("connect 超过 8 个应报错")
	}
	if _, _, err := s.Issue("a@x.com", "Bad_ID", nil, time.Hour, ""); err == nil {
		t.Fatal("节点 ID 不合法应报错")
	}
	if _, _, err := s.Issue("a@x.com", "client-1", []string{"X"}, time.Hour, ""); err == nil {
		t.Fatal("connect 里的节点 ID 不合法应报错")
	}
	if _, _, err := s.Issue("", "client-1", nil, time.Hour, ""); err == nil {
		t.Fatal("范围为空应报错")
	}
}
