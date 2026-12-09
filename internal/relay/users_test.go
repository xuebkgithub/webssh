package relay

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeEmail(t *testing.T) {
	for in, want := range map[string]string{
		"Alice@Example.com":             "alice@example.com",
		"  bob@example.com \n":          "bob@example.com",
		"用户@example.com":                "用户@example.com",
		"a@b":                           "a@b",
		strings.Repeat("a", 252) + "@b": strings.Repeat("a", 252) + "@b", // 正好 254
	} {
		got, err := NormalizeEmail(in)
		if err != nil || got != want {
			t.Errorf("NormalizeEmail(%q) = %q, %v，期望 %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "not-an-email", "a b@example.com", "a@b\tc", "a@b\x00", "@", "a@", "@b",
		strings.Repeat("a", 253) + "@b"} {
		if got, err := NormalizeEmail(in); !errors.Is(err, ErrBadEmail) {
			t.Errorf("NormalizeEmail(%q) = %q, %v，期望 ErrBadEmail", in, got, err)
		}
	}
}

func TestUsersLifecycle(t *testing.T) {
	u, err := LoadUsers("")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := u.Add("not-an-email", ""); !errors.Is(err, ErrBadEmail) {
		t.Fatalf("无效邮箱: %v", err)
	}
	usr, tok1, err := u.Add(" Alice@Example.com ", "测试")
	if err != nil {
		t.Fatal(err)
	}
	if usr.Email != "alice@example.com" || usr.Note != "测试" || usr.Disabled || usr.Created.IsZero() {
		t.Fatalf("新用户 = %+v", usr)
	}
	if !strings.HasPrefix(tok1, "wru_") || len(tok1) != 47 {
		t.Fatalf("令牌的格式不对: %d 个字符", len(tok1))
	}
	if _, _, err := u.Add("ALICE@example.com", ""); !errors.Is(err, ErrUserExists) {
		t.Fatalf("重复邮箱: %v", err)
	}
	if email, disabled, ok := u.lookup(tok1); !ok || disabled || email != "alice@example.com" {
		t.Fatalf("lookup = %q %v %v", email, disabled, ok)
	}
	if _, _, ok := u.lookup("wru_nope"); ok {
		t.Fatal("不认识的令牌被认出来了")
	}
	if _, _, ok := u.lookup(""); ok {
		t.Fatal("空令牌被认出来了")
	}

	// 停用、启用：令牌不变。
	if err := u.SetDisabled("Alice@example.com", true); err != nil {
		t.Fatal(err)
	}
	if _, disabled, ok := u.lookup(tok1); !ok || !disabled {
		t.Fatalf("停用后 lookup = %v %v", disabled, ok)
	}
	if err := u.SetDisabled("alice@example.com", false); err != nil {
		t.Fatal(err)
	}
	if _, disabled, ok := u.lookup(tok1); !ok || disabled {
		t.Fatalf("启用后 lookup = %v %v", disabled, ok)
	}

	// 重置：旧令牌失效，新令牌可用。
	tok2, err := u.Reset("alice@example.com")
	if err != nil || tok2 == tok1 {
		t.Fatalf("重置: %v，新旧相同=%v", err, tok2 == tok1)
	}
	if _, _, ok := u.lookup(tok1); ok {
		t.Fatal("重置后旧令牌还能用")
	}
	if _, _, ok := u.lookup(tok2); !ok {
		t.Fatal("重置后新令牌不能用")
	}

	if l := u.List(); len(l) != 1 || l[0].Email != "alice@example.com" {
		t.Fatalf("List = %+v", l)
	}
	if err := u.Remove("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := u.lookup(tok2); ok {
		t.Fatal("删除后令牌还能用")
	}
	if len(u.List()) != 0 {
		t.Fatal("删除后还在列表里")
	}

	// 不存在的用户。
	if err := u.SetDisabled("nobody@example.com", true); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("停用不存在的用户: %v", err)
	}
	if _, err := u.Reset("nobody@example.com"); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("重置不存在的用户: %v", err)
	}
	if err := u.Remove("nobody@example.com"); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("删除不存在的用户: %v", err)
	}
}

func TestUsersListSorted(t *testing.T) {
	u, _ := LoadUsers("")
	for _, e := range []string{"c@x.io", "a@x.io", "b@x.io"} {
		if _, _, err := u.Add(e, ""); err != nil {
			t.Fatal(err)
		}
	}
	l := u.List()
	if len(l) != 3 || l[0].Email != "a@x.io" || l[1].Email != "b@x.io" || l[2].Email != "c@x.io" {
		t.Fatalf("List 没有按邮箱排序: %+v", l)
	}
}

func TestUsersPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.json")
	// 文件不存在是空表，并且不会因为加载而被创建。
	u, err := LoadUsers(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("加载空表时不该建文件: %v", err)
	}
	_, tok, err := u.Add("alice@example.com", "备注")
	if err != nil {
		t.Fatal(err)
	}
	if err := u.SetDisabled("alice@example.com", true); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("users.json 的权限是 %o", fi.Mode().Perm())
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), tok) || strings.Contains(string(raw), strings.TrimPrefix(tok, "wru_")) {
		t.Error("users.json 里有令牌原文")
	}

	// 重新加载：用户、停用状态、备注、令牌都在。
	u2, err := LoadUsers(path)
	if err != nil {
		t.Fatal(err)
	}
	email, disabled, ok := u2.lookup(tok)
	if !ok || !disabled || email != "alice@example.com" {
		t.Fatalf("重新加载后 lookup = %q %v %v", email, disabled, ok)
	}
	if l := u2.List(); len(l) != 1 || l[0].Note != "备注" || l[0].Created.IsZero() {
		t.Fatalf("重新加载后 List = %+v", l)
	}
}

func TestUsersLoadCorrupt(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"notjson.json": "{这不是 JSON",
		"badhash.json": `{"version":1,"users":[{"email":"a@b.io","tokenSha256":"zz"}]}`,
		"dup.json": `{"version":1,"users":[{"email":"a@b.io","tokenSha256":"` + strings.Repeat("ab", 32) +
			`"},{"email":"A@b.io","tokenSha256":"` + strings.Repeat("cd", 32) + `"}]}`,
		"version.json": `{"version":99,"users":[]}`,
	} {
		path := filepath.Join(dir, name)
		_ = os.WriteFile(path, []byte(body), 0o600)
		if _, err := LoadUsers(path); err == nil {
			t.Errorf("%s: 损坏的用户表被当成了正常的", name)
		} else if !strings.Contains(err.Error(), path) {
			t.Errorf("%s: 错误里没有文件路径: %v", name, err)
		}
	}
}

// 写盘失败时操作失败，内存里的状态不变。
func TestUsersSaveFailureKeepsState(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root 不受目录权限限制")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "users.json")
	u, _ := LoadUsers(path)
	_, tok, err := u.Add("alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(dir, 0o500)
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, _, err := u.Add("bob@example.com", ""); err == nil {
		t.Fatal("写不了盘时创建成功了")
	}
	if len(u.List()) != 1 {
		t.Fatalf("写盘失败后多了用户: %+v", u.List())
	}
	if err := u.SetDisabled("alice@example.com", true); err == nil {
		t.Fatal("写不了盘时停用成功了")
	}
	if _, disabled, _ := u.lookup(tok); disabled {
		t.Fatal("写盘失败后用户被停用了")
	}
	if _, err := u.Reset("alice@example.com"); err == nil {
		t.Fatal("写不了盘时重置成功了")
	}
	if _, _, ok := u.lookup(tok); !ok {
		t.Fatal("写盘失败后旧令牌失效了")
	}
	if err := u.Remove("alice@example.com"); err == nil {
		t.Fatal("写不了盘时删除成功了")
	}
	if len(u.List()) != 1 {
		t.Fatal("写盘失败后用户被删了")
	}
}

// 写法不对的邮箱在每个操作上都是"邮箱无效"，不是"没有这个用户"。
func TestUsersBadEmailEverywhere(t *testing.T) {
	u, _ := LoadUsers("")
	if err := u.SetDisabled("not-an-email", true); !errors.Is(err, ErrBadEmail) {
		t.Errorf("SetDisabled: %v", err)
	}
	if _, err := u.Reset("not-an-email"); !errors.Is(err, ErrBadEmail) {
		t.Errorf("Reset: %v", err)
	}
	if err := u.Remove("a b@example.com"); !errors.Is(err, ErrBadEmail) {
		t.Errorf("Remove: %v", err)
	}
}
