package webapi

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/session"
)

// 本机终端：打开 Agent 所在机器自己的 shell。约定见 docs/日志与会话持久化方案.md 第 4 节。

// pathLocal 是本机终端在会话信息里的路径。
const pathLocal = "local"

func fromLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// localShellAllowed 判断发来这个请求的浏览器能不能用本机终端：开关要打开；
// 不是本机的浏览器还要另一个开关。命令行不看开关：能用命令行的就是运行 Agent 的那个
// 用户，这台机器的 shell 和文件它本来就有，开关管的是浏览器。
func (s *Server) localShellAllowed(r *http.Request) bool {
	if fromAdmin(r) {
		return true
	}
	c := s.cfg.Get()
	return c.LocalShell && (c.LocalShellLAN || s.fromThisMachine(r))
}

// sessionFor 取请求路径里的那个会话。本机终端对无权使用的浏览器当作不存在。
func (s *Server) sessionFor(r *http.Request) (*session.Session, error) {
	sess, err := s.sessions.Get(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	if sess.Info().Path == pathLocal && !s.localShellAllowed(r) {
		return nil, session.ErrGone
	}
	return sess, nil
}

func localTitle() string {
	name, _ := os.Hostname()
	name, _, _ = strings.Cut(name, ".")
	if name == "" {
		return "本机终端"
	}
	return "本机 · " + name
}

// createLocalSession 打开一个本机终端。和 SSH 会话一样由会话进程持有。
func (s *Server) createLocalSession(w http.ResponseWriter, r *http.Request, cols, rows int) error {
	if !s.localShellAllowed(r) {
		msg := "本机终端没有打开。请在这台机器上的“设置 → 访问”里打开"
		if s.cfg.Get().LocalShell {
			msg = "这台机器不允许局域网里的设备使用本机终端"
		}
		s.authLog.Warn("拒绝打开本机终端", "remote", r.RemoteAddr)
		return &apiError{Status: http.StatusForbidden, Code: "LOCAL_SHELL_DISABLED", Message: msg}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	sess, err := s.startLocalSession(ctx, cols, rows, "")
	if err != nil {
		return err
	}
	s.authLog.Info("已打开本机终端", "session", sess.Info().ID, "remote", r.RemoteAddr)
	writeJSON(w, http.StatusCreated, map[string]any{"session": sess.Info()})
	return nil
}

// startLocalSession 起一个会话进程持有本机终端，并登记成本机的会话。opener 不为空时，它是
// 另一台 Agent 经隧道打开的（见 peerOpen）。要不要允许由调用方先判断。
func (s *Server) startLocalSession(ctx context.Context, cols, rows int, opener string) (*session.Session, error) {
	link, err := s.spawnHolder(ctx)
	if err != nil {
		return nil, err
	}
	meta := session.Meta{Title: localTitle(), Path: pathLocal, Kind: "local", Opener: opener, Cols: cols, Rows: rows}
	reply, err := link.request(ctx, ipc.Msg{T: "start", Local: true, Cols: cols, Rows: rows, Meta: &meta}, "started")
	if err != nil || !reply.OK {
		link.Close()
		if err == nil && reply.Err != nil {
			err = errors.New(reply.Err.Message)
		}
		logx.Machine(s.connLog, logx.MachineLocal, "本机").Warn("打不开本机终端", "err", err)
		msg := "打不开本机终端"
		if err != nil {
			msg += "：" + err.Error()
		}
		return nil, &apiError{Status: http.StatusBadGateway, Code: "SHELL_FAILED", Message: msg}
	}
	link.markStarted()
	sess := s.sessions.AddWithID(link.id, time.Now(), link, meta)
	link.send(ipc.Msg{T: "resume"})
	return sess, nil
}
