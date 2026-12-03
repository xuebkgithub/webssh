package webapi

import (
	"context"
	"net/http"
	"time"
)

var errNoUpdater = &apiError{Status: http.StatusNotImplemented, Code: "UPDATE_UNAVAILABLE", Message: "这个构建不支持更新"}

// handleUpdateCheck 立即检查更新；有新版本就顺便下载并校验好。
func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) error {
	if s.Updater == nil {
		return errNoUpdater
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	info, err := s.Updater.Check(ctx)
	if err != nil {
		return &apiError{Status: http.StatusBadGateway, Code: "UPDATE_FAILED", Message: err.Error()}
	}
	if info.Available {
		if err := s.Updater.Download(ctx); err != nil {
			return &apiError{Status: http.StatusBadGateway, Code: "UPDATE_FAILED", Message: err.Error()}
		}
	}
	writeJSON(w, http.StatusOK, s.Updater.Info())
	return nil
}

// handleUpdateApply 立即安装已下载的版本并重启。所有终端会话会断开。
func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) error {
	if s.Updater == nil {
		return errNoUpdater
	}
	if !s.Updater.Info().Staged {
		return badRequest("没有已下载的新版本，请先检查更新")
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
	// 等响应发完再替换进程。失败原因会出现在状态里的 update.error。
	go func() {
		time.Sleep(300 * time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := s.Updater.Apply(ctx); err != nil {
			s.log.Error("安装更新失败", "err", err)
		}
	}()
	return nil
}
