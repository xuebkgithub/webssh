//go:build windows

package localterm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"

	"github.com/UserExistsError/conpty"
)

type winTerm struct {
	c    *conpty.ConPty
	once sync.Once
}

// Start 在 ConPTY 里启动 PowerShell；找不到时退回 cmd.exe。
func Start(cols, rows int) (Term, error) {
	cols, rows = clamp(cols, rows)
	if !conpty.IsConPtyAvailable() {
		return nil, errors.New("这个版本的 Windows 不支持伪终端（需要 Windows 10 1809 或更新）")
	}
	shell := ""
	for _, name := range []string{"pwsh.exe", "powershell.exe", "cmd.exe"} {
		if p, err := exec.LookPath(name); err == nil {
			shell = p
			break
		}
	}
	if shell == "" {
		return nil, errors.New("找不到 PowerShell 或 cmd.exe")
	}
	opts := []conpty.ConPtyOption{conpty.ConPtyDimensions(cols, rows)}
	if home, err := os.UserHomeDir(); err == nil {
		opts = append(opts, conpty.ConPtyWorkDir(home))
	}
	c, err := conpty.Start(`"`+shell+`"`, opts...)
	if err != nil {
		return nil, errors.New("无法启动 " + shell + ": " + err.Error())
	}
	return &winTerm{c: c}, nil
}

func (t *winTerm) Read(p []byte) (int, error)  { return t.c.Read(p) }
func (t *winTerm) Write(p []byte) (int, error) { return t.c.Write(p) }

func (t *winTerm) Resize(cols, rows int) error {
	cols, rows = clamp(cols, rows)
	return t.c.Resize(cols, rows)
}

func (t *winTerm) Wait() (int, error) {
	code, err := t.c.Wait(context.Background())
	t.Close()
	if err != nil {
		return -1, err
	}
	return int(code), nil
}

func (t *winTerm) Close() { t.once.Do(func() { t.c.Close() }) }
