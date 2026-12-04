// Package localterm 在本机的伪终端里启动一个 shell，供"本机终端"使用。
// 运行身份就是运行 Agent 的用户，不提权。
// 约定见 docs/日志与会话持久化方案.md 第 4 节。
package localterm

// Term 是一个本机终端，满足 session.Terminal。
type Term interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Resize(cols, rows int) error
	// Wait 在读到结束之后调用，返回 shell 的退出码。
	Wait() (int, error)
	Close()
}

func clamp(cols, rows int) (int, int) {
	if cols < 2 || cols > 1000 {
		cols = 80
	}
	if rows < 1 || rows > 1000 {
		rows = 24
	}
	return cols, rows
}
