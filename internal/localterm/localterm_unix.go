//go:build !windows

package localterm

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"github.com/creack/pty"
)

// loginShell 返回当前用户的登录 shell。作为后台服务运行时环境变量里通常没有 SHELL，
// 这时去系统的用户数据库里查。
func loginShell(u *user.User) string {
	usable := func(p string) bool {
		fi, err := os.Stat(p)
		return err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0
	}
	if sh := os.Getenv("SHELL"); filepath.IsAbs(sh) && usable(sh) {
		return sh
	}
	if u != nil {
		if runtime.GOOS == "darwin" {
			if out, err := exec.Command("/usr/bin/dscl", ".", "-read", "/Users/"+u.Username, "UserShell").Output(); err == nil {
				if _, sh, ok := strings.Cut(strings.TrimSpace(string(out)), "UserShell: "); ok && usable(sh) {
					return sh
				}
			}
		} else if sh := passwdShell("/etc/passwd", u.Uid); usable(sh) {
			return sh
		}
	}
	for _, sh := range []string{"/bin/bash", "/bin/sh"} {
		if usable(sh) {
			return sh
		}
	}
	return "/bin/sh"
}

// passwdShell 从 passwd 格式的文件里取某个用户的 shell。
func passwdShell(path, uid string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts := strings.Split(sc.Text(), ":")
		if len(parts) >= 7 && parts[2] == uid && !strings.HasPrefix(parts[0], "#") {
			return parts[6]
		}
	}
	return ""
}

// shellEnv 是交给 shell 的环境：沿用 Agent 的，补上登录时该有的几项，
// 去掉 Agent 自己用的变量。
func shellEnv(u *user.User, shell string) []string {
	env := []string{}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case strings.HasPrefix(k, "WEBSSH_"), k == "TERM", k == "SHELL", k == "HOME", k == "USER", k == "LOGNAME":
		default:
			env = append(env, kv)
		}
	}
	env = append(env, "TERM=xterm-256color", "SHELL="+shell)
	if u != nil {
		env = append(env, "HOME="+u.HomeDir, "USER="+u.Username, "LOGNAME="+u.Username)
	}
	if os.Getenv("LANG") == "" && os.Getenv("LC_ALL") == "" {
		env = append(env, "LANG=en_US.UTF-8")
	}
	return env
}

type unixTerm struct {
	ptmx *os.File
	cmd  *exec.Cmd
	once sync.Once
}

// Start 以登录方式启动当前用户的 shell。
func Start(cols, rows int) (Term, error) {
	cols, rows = clamp(cols, rows)
	u, _ := user.Current()
	shell := loginShell(u)
	cmd := &exec.Cmd{Path: shell, Args: []string{"-" + filepath.Base(shell)}, Env: shellEnv(u, shell)}
	if u != nil {
		if fi, err := os.Stat(u.HomeDir); err == nil && fi.IsDir() {
			cmd.Dir = u.HomeDir
		}
	}
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		return nil, errors.New("无法启动 " + shell + ": " + err.Error())
	}
	return &unixTerm{ptmx: ptmx, cmd: cmd}, nil
}

func (t *unixTerm) Read(p []byte) (int, error) {
	n, err := t.ptmx.Read(p)
	if err != nil && n == 0 {
		// shell 结束后，Linux 上读伪终端得到 EIO。
		return 0, io.EOF
	}
	return n, nil
}

func (t *unixTerm) Write(p []byte) (int, error) { return t.ptmx.Write(p) }

func (t *unixTerm) Resize(cols, rows int) error {
	cols, rows = clamp(cols, rows)
	return pty.Setsize(t.ptmx, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
}

func (t *unixTerm) Wait() (int, error) {
	err := t.cmd.Wait()
	t.ptmx.Close()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil
		}
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

// Close 结束 shell 和它带起来的前台进程，和关掉终端窗口的效果一样。
func (t *unixTerm) Close() {
	t.once.Do(func() {
		if p := t.cmd.Process; p != nil {
			// shell 是自己那个会话的首进程，进程组号等于进程号。
			syscall.Kill(-p.Pid, syscall.SIGHUP)
			p.Signal(syscall.SIGHUP)
		}
		t.ptmx.Close()
	})
}
