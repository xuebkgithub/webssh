package asset

import (
	"strings"
	"testing"

	"github.com/xuebkgithub/webssh/internal/vault"
)

func many(n int) []Command {
	out := make([]Command, n)
	for i := range out {
		out[i] = Command{Cmd: "ls", WaitMs: 1000}
	}
	return out
}

func TestValidateCommands(t *testing.T) {
	cases := []struct {
		name string
		in   []Command
		ok   bool
	}{
		{"没有命令", nil, true},
		{"十条", many(10), true},
		{"十一条", many(11), false},
		{"空命令", []Command{{Cmd: "   "}}, false},
		{"五百个字符", []Command{{Cmd: strings.Repeat("a", 500)}}, true},
		{"五百零一个字符", []Command{{Cmd: strings.Repeat("a", 501)}}, false},
		{"五百个汉字按字符算", []Command{{Cmd: strings.Repeat("好", 500)}}, true},
		{"含换行", []Command{{Cmd: "echo a\necho b"}}, false},
		{"含回车", []Command{{Cmd: "echo a\recho b"}}, false},
		{"含制表符", []Command{{Cmd: "echo\ta"}}, false},
		{"含双向控制符", []Command{{Cmd: "echo \u202eabc"}}, false},
		{"含零宽空格", []Command{{Cmd: "ec\u200bho"}}, false},
		{"含行分隔符", []Command{{Cmd: "echo a\u2028echo b"}}, false},
		{"等待为负", []Command{{Cmd: "ls", WaitMs: -1}}, false},
		{"等待零", []Command{{Cmd: "ls", WaitMs: 0}}, true},
		{"等待六万", []Command{{Cmd: "ls", WaitMs: 60000}}, true},
		{"等待六万零一", []Command{{Cmd: "ls", WaitMs: 60001}}, false},
		{"合计两千字节", []Command{{Cmd: strings.Repeat("a", 500)}, {Cmd: strings.Repeat("a", 500)}, {Cmd: strings.Repeat("a", 500)}, {Cmd: strings.Repeat("a", 500)}}, true},
		{"合计两千零一字节", []Command{{Cmd: strings.Repeat("a", 500)}, {Cmd: strings.Repeat("a", 500)}, {Cmd: strings.Repeat("a", 500)}, {Cmd: strings.Repeat("a", 500)}, {Cmd: "a"}}, false},
	}
	for _, c := range cases {
		err := ValidateCommands(c.in)
		if (err == nil) != c.ok {
			t.Errorf("%s: err=%v，期望通过=%v", c.name, err, c.ok)
		}
	}
}

func TestAssetValidateChecksCommands(t *testing.T) {
	a := Asset{Name: "n", Host: "h", Port: 22, Username: "root", Route: RouteAuto, Commands: many(11)}
	if a.Validate() == nil {
		t.Fatal("十一条命令的资产应当通不过校验")
	}
}

func TestCommandsRoundTrip(t *testing.T) {
	it := vault.Item{Type: vault.CipherLogin, URIs: []string{"ssh://a:22"}}
	it.SetField("custom", "keep", vault.FieldText)
	a, _ := FromItem(it)
	if len(a.Commands) != 0 {
		t.Fatalf("没有字段时应当没有命令: %+v", a.Commands)
	}
	a.Name, a.Username = "web-1", "root"
	a.Commands = []Command{{Cmd: "  cd /data ", WaitMs: 1000}, {Cmd: "ls", WaitMs: 500}}
	if err := a.Validate(); err != nil {
		t.Fatal(err)
	}
	a.Apply(&it)
	if v, _ := it.Field(FieldCommands); v != `[{"cmd":"cd /data","waitMs":1000},{"cmd":"ls","waitMs":500}]` {
		t.Fatalf("字段内容不对: %s", v)
	}
	if v, _ := it.Field("custom"); v != "keep" {
		t.Fatal("不认识的自定义字段应保留")
	}
	b, ok := FromItem(it)
	if !ok || len(b.Commands) != 2 || b.Commands[0] != (Command{"cd /data", 1000}) || b.Commands[1] != (Command{"ls", 500}) {
		t.Fatalf("读回来不对: %+v", b.Commands)
	}

	b.Commands = nil
	b.Apply(&it)
	if _, ok := it.Field(FieldCommands); ok {
		t.Fatal("没有命令时条目不应带这个字段")
	}
}

func TestCommandsBadFieldIgnored(t *testing.T) {
	for _, raw := range []string{
		"not json",
		`[{"cmd":"ls","waitMs":60001}]`,
		`[{"cmd":"ok","waitMs":0},{"cmd":"","waitMs":0}]`,
	} {
		it := vault.Item{Type: vault.CipherLogin, Name: "web-1", URIs: []string{"ssh://a:22"}}
		it.SetField(FieldCommands, raw, vault.FieldText)
		a, ok := FromItem(it)
		if !ok {
			t.Fatalf("%q: 字段写坏了也应当能读出资产", raw)
		}
		if len(a.Commands) != 0 {
			t.Errorf("%q: 应当一条也不留，得到 %+v", raw, a.Commands)
		}
	}
}

func TestForwardHasNoCommands(t *testing.T) {
	it := vault.Item{Type: vault.CipherLogin, Name: "fwd", URIs: []string{"tcp://10.0.0.5:80"}}
	it.SetField(FieldExitNode, "n1", vault.FieldText)
	it.SetField(FieldCommands, `[{"cmd":"ls","waitMs":0}]`, vault.FieldText)
	a, ok := FromItem(it)
	if !ok || !a.IsForward() {
		t.Fatalf("%+v", a)
	}
	if len(a.Commands) != 0 {
		t.Fatal("端口转发不读启动命令")
	}
	a.Commands = []Command{{Cmd: "pwd"}}
	a.Apply(&it)
	if v, _ := it.Field(FieldCommands); v != `[{"cmd":"ls","waitMs":0}]` {
		t.Fatalf("端口转发不应改写这个字段: %q", v)
	}
}

// 别的客户端写进保险库的字段可能带首尾空白：读出来的就是去掉之后的文字，
// 不能让校验时看不见的换行、制表符在执行时写进终端。
func TestCommandsFromFieldAreTrimmed(t *testing.T) {
	it := vault.Item{Type: vault.CipherLogin, Name: "web-1", URIs: []string{"ssh://a:22"}}
	it.SetField(FieldCommands, `[{"cmd":"ls\n","waitMs":0},{"cmd":"\tpwd  ","waitMs":5}]`, vault.FieldText)
	a, _ := FromItem(it)
	if len(a.Commands) != 2 || a.Commands[0].Cmd != "ls" || a.Commands[1] != (Command{"pwd", 5}) {
		t.Fatalf("读出来的命令应当去掉首尾空白: %+v", a.Commands)
	}
}
