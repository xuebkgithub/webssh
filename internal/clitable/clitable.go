// Package clitable 给命令行输出对齐的表格。
package clitable

import (
	"bytes"
	"io"
	"strings"
)

// Table 把用制表符分隔的行按列对齐后输出。和 text/tabwriter 的区别是按显示宽度算：
// 汉字占两格。
type Table struct {
	w   io.Writer
	buf bytes.Buffer
}

// New 创建一张输出到 w 的表。用 fmt.Fprintf 往里写用制表符分隔的行，最后调 Flush。
func New(w io.Writer) *Table { return &Table{w: w} }

func (t *Table) Write(p []byte) (int, error) { return t.buf.Write(p) }

// Flush 对齐并输出攒下的行。
func (t *Table) Flush() error {
	var rows [][]string
	var widths []int
	for _, line := range strings.Split(strings.TrimRight(t.buf.String(), "\n"), "\n") {
		cells := strings.Split(line, "\t")
		for i, c := range cells {
			if i == len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], displayWidth(c))
		}
		rows = append(rows, cells)
	}
	t.buf.Reset()
	var out strings.Builder
	for _, cells := range rows {
		for i, c := range cells {
			out.WriteString(c)
			if i < len(cells)-1 {
				out.WriteString(strings.Repeat(" ", widths[i]-displayWidth(c)+2))
			}
		}
		out.WriteString("\n")
	}
	_, err := io.WriteString(t.w, out.String())
	return err
}

// displayWidth 估算字符串在终端里占的格数：东亚的全角字符算两格。
func displayWidth(s string) int {
	n := 0
	for _, r := range s {
		switch {
		case r >= 0x1100 && (r <= 0x115f || (r >= 0x2e80 && r <= 0xa4cf) || (r >= 0xac00 && r <= 0xd7a3) ||
			(r >= 0xf900 && r <= 0xfaff) || (r >= 0xfe30 && r <= 0xfe6f) || (r >= 0xff00 && r <= 0xff60) || (r >= 0xffe0 && r <= 0xffe6)):
			n += 2
		default:
			n++
		}
	}
	return n
}
