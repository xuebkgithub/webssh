package asset

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xuebkgithub/webssh/internal/vault"
)

// FieldCommands 是保存启动命令的自定义字段，内容是 Command 的 JSON 数组。只有 SSH 资产使用。
const FieldCommands = "startup_commands"

// 启动命令的上限。合计字节数是为了不超过保险库对自定义字段长度的限制。
const (
	MaxCommands      = 10
	MaxCommandChars  = 500
	MaxCommandsBytes = 2000
	MaxCommandWaitMs = 60000
)

// Command 是一条启动命令：新建终端会话后，先等 WaitMs 毫秒，再把 Cmd 和回车写入终端。
type Command struct {
	Cmd    string `json:"cmd"`
	WaitMs int    `json:"waitMs"`
}

// ValidateCommands 检查启动命令的条数、每条的内容和等待时间。
func ValidateCommands(cmds []Command) error {
	if len(cmds) > MaxCommands {
		return fmt.Errorf("启动命令最多 %d 条", MaxCommands)
	}
	total := 0
	for i, c := range cmds {
		cmd := strings.TrimSpace(c.Cmd)
		switch {
		case cmd == "":
			return fmt.Errorf("第 %d 条启动命令是空的", i+1)
		case utf8.RuneCountInString(cmd) > MaxCommandChars:
			return fmt.Errorf("第 %d 条启动命令超过 %d 个字符", i+1, MaxCommandChars)
		case strings.ContainsFunc(cmd, unsafeRune):
			return fmt.Errorf("第 %d 条启动命令里有换行、控制字符或看不见的格式字符", i+1)
		case c.WaitMs < 0 || c.WaitMs > MaxCommandWaitMs:
			return fmt.Errorf("第 %d 条启动命令的等待时间应在 0 到 %d 秒之间", i+1, MaxCommandWaitMs/1000)
		}
		total += len(cmd)
	}
	if total > MaxCommandsBytes {
		return errors.New("启动命令合计太长")
	}
	return nil
}

// unsafeRune 报告一个字符能不能出现在启动命令里：控制字符（换行、制表符等）会被终端当成按键；
// 看不见的格式字符（零宽、双向控制）和行、段分隔符会让界面上看到的和实际写进终端的不一样。
func unsafeRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029'
}

// normalizeCommands 返回命令文字去掉首尾空白之后的一份。
func normalizeCommands(cmds []Command) []Command {
	out := make([]Command, len(cmds))
	for i, c := range cmds {
		out[i] = Command{Cmd: strings.TrimSpace(c.Cmd), WaitMs: c.WaitMs}
	}
	return out
}

// commandsFromItem 读出条目里的启动命令。字段解析不了，或其中任何一条不合要求时，
// 当作一条也没有：不让一条写坏的字段挡住整条资产，也不执行来历不明的半截内容。
func commandsFromItem(it vault.Item) []Command {
	raw, _ := it.Field(FieldCommands)
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var cmds []Command
	if json.Unmarshal([]byte(raw), &cmds) != nil || ValidateCommands(cmds) != nil || len(cmds) == 0 {
		return nil
	}
	// 校验看的是去掉首尾空白之后的文字，交出去执行的也必须是同一份。
	return normalizeCommands(cmds)
}

// applyCommands 把启动命令写进条目，命令文字去掉首尾空白。没有命令时去掉字段。
func applyCommands(it *vault.Item, cmds []Command) {
	if len(cmds) == 0 {
		it.RemoveField(FieldCommands)
		return
	}
	b, _ := json.Marshal(normalizeCommands(cmds))
	it.SetField(FieldCommands, string(b), vault.FieldText)
}
