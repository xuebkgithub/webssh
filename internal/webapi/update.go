package webapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/xuebkgithub/webssh/internal/update"
)

var errNoUpdater = &apiError{Status: http.StatusNotImplemented, Code: "UPDATE_UNAVAILABLE", Message: "这个构建不支持更新"}

// startUpdateTask 在后台开始一个更新任务并立即返回。进度和日志用 GET /update 取。
func (s *Server) startUpdateTask(w http.ResponseWriter, kind string) error {
	if s.Updater == nil {
		return errNoUpdater
	}
	switch err := s.Updater.Start(kind); {
	case errors.Is(err, update.ErrBusy):
		return &apiError{Status: http.StatusConflict, Code: "UPDATE_BUSY", Message: "已有更新任务在执行"}
	case errors.Is(err, update.ErrNotStaged):
		return badRequest("没有已下载的新版本，请先检查更新")
	case err != nil:
		return err
	}
	writeJSON(w, http.StatusAccepted, s.Updater.Snapshot(0))
	return nil
}

// handleUpdateCheck 开始检查更新；有新版本就接着下载并校验好。
func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) error {
	return s.startUpdateTask(w, update.TaskCheck)
}

// handleUpdateApply 开始安装已下载的版本，装好后重启。所有终端会话会断开。
func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) error {
	return s.startUpdateTask(w, update.TaskInstall)
}

// handleUpdateCancel 取消正在执行的任务。开始改动程序文件之后不能取消。
func (s *Server) handleUpdateCancel(w http.ResponseWriter, r *http.Request) error {
	if s.Updater == nil {
		return errNoUpdater
	}
	if err := s.Updater.Cancel(); err != nil {
		return &apiError{Status: http.StatusConflict, Code: "UPDATE_NOT_CANCELABLE", Message: "当前没有可以取消的任务"}
	}
	writeJSON(w, http.StatusAccepted, s.Updater.Snapshot(0))
	return nil
}

// handleUpdateTest 经指定的加速前缀（空是直连）和代理读一次版本清单并验签，返回用了多久、
// 读到的版本。用来在保存之前试一试某个来源能不能用，不改动任何设置。
func (s *Server) handleUpdateTest(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Mirror string  `json:"mirror"`
		Proxy  *string `json:"proxy"`
	}
	if err := readJSON(r, &in); err != nil {
		return err
	}
	c := s.cfg.Get()
	proxy := c.UpdateProxy
	// 没给，或者给的是打过码的已保存地址：用保存的那个。
	if in.Proxy != nil && *in.Proxy != update.RedactProxy(c.UpdateProxy) {
		p, err := update.NormalizeProxy(*in.Proxy)
		if err != nil {
			return badRequest(err.Error())
		}
		proxy = p
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	res := update.TestSource(ctx, c.UpdateURL, in.Mirror, proxy, "webssh-agent/"+s.Version)
	s.log.Info("测试更新的下载方式", "source", res.Source, "proxy", update.RedactProxy(proxy), "ok", res.OK, "version", res.Version, "ms", int(res.Ms), "err", res.Error)
	writeJSON(w, http.StatusOK, res)
	return nil
}

// handleGetUpdate 返回更新状态和任务。after 是界面已经拿到的最后一条日志的序号，
// 只返回它之后的日志；不带就返回全部。
func (s *Server) handleGetUpdate(w http.ResponseWriter, r *http.Request) error {
	if s.Updater == nil {
		return errNoUpdater
	}
	after, _ := strconv.Atoi(r.URL.Query().Get("after"))
	writeJSON(w, http.StatusOK, s.Updater.Snapshot(after))
	return nil
}
