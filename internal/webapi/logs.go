package webapi

import (
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/tsnode"
)

// handleGetLogs 返回序号大于 after 的日志。界面定时带上次拿到的 last 来取增量。
func (s *Server) handleGetLogs(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	store := s.Logs
	if q.Get("source") == "files" {
		// 文件操作的日志在另一个存储里。
		store = s.FileLogs
	}
	if store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"entries": []logx.Entry{}, "last": 0, "verbose": false, "file": "", "machines": []logx.MachineInfo{}})
		return nil
	}
	after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
	entries, last := store.Query(after, q.Get("level"), q.Get("component"), q.Get("machine"))
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "last": last, "verbose": s.Logs != nil && s.Logs.Verbose(), "file": store.Path(),
		"machines": store.Machines()})
	return nil
}

// sessionMachine 返回一个会话操作的是哪台机器；会话不存在时为空。
func (s *Server) sessionMachine(sessionID string) (id, name string) {
	sess, err := s.sessions.Get(sessionID)
	if err != nil {
		return "", ""
	}
	return sess.Info().Meta.Machine()
}

// sessionLog 返回记着会话所属机器的日志。
func (s *Server) sessionLog(l *slog.Logger, sessionID string) *slog.Logger {
	id, name := s.sessionMachine(sessionID)
	return logx.Machine(l, id, name)
}

// nodeName 返回出口节点的名称；保险库锁着或没有这个节点时返回空。
func (s *Server) nodeName(nodeID string) string {
	if acc, err := s.account(); err == nil {
		if n, ok := acc.Node(nodeID); ok {
			return n.Name
		}
	}
	return ""
}

// handlePutLogsVerbose 打开或关闭“详细日志”：调试级别的日志（主要是 Tailscale 的
// 内部日志）是否也显示在界面上。日志文件里始终有全部级别。重启后回到关闭。
func (s *Server) handlePutLogsVerbose(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		On bool `json:"on"`
	}
	if err := readJSON(r, &in); err != nil {
		return err
	}
	if s.Logs != nil {
		s.Logs.SetVerbose(in.On)
		s.log.Info("详细日志开关已变更", "on", in.On)
	}
	writeJSON(w, http.StatusOK, map[string]any{"verbose": s.Logs != nil && s.Logs.Verbose()})
	return nil
}

// handleDownloadLogs 下载当前的日志文件（不含已轮转的旧文件）。
func (s *Server) handleDownloadLogs(w http.ResponseWriter, r *http.Request) error {
	store, prefix := s.Logs, "webssh-agent-"
	if r.URL.Query().Get("source") == "files" {
		store, prefix = s.FileLogs, "webssh-files-"
	}
	if store == nil || store.Path() == "" {
		return &apiError{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "这次运行没有写日志文件"}
	}
	f, err := os.Open(store.Path())
	if err != nil {
		return &apiError{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "日志文件不存在"}
	}
	defer f.Close()
	name := prefix + time.Now().Format("20060102-150405") + filepath.Ext(store.Path())
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	http.ServeContent(w, r, "", time.Time{}, f)
	return nil
}

// diagNode 是网络诊断里的一台对端。
type diagNode struct {
	ID       string `json:"id,omitempty"` // 出口节点 ID；不在名单里的设备为空
	Name     string `json:"name"`
	Addr     string `json:"addr"`
	Online   bool   `json:"online"`
	Path     string `json:"path,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
}

// handleTailnetDiag 返回内嵌 Tailscale 节点的网络探测结果，以及到各节点的当前路径。
// 保险库解锁时列出登记过的出口节点；锁定时退而列出 tailnet 里名字以 webssh 开头的设备。
func (s *Server) handleTailnetDiag(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	st := s.tailnet.Status(ctx)
	out := map[string]any{"status": st, "diag": nil, "nodes": []diagNode{}}
	if st.State != tsnode.StateRunning {
		writeJSON(w, http.StatusOK, out)
		return nil
	}
	if d, err := s.tailnet.Diag(ctx); err == nil && !d.Checked.IsZero() {
		out["diag"] = d
	}
	peers, _ := s.tailnet.Peers(ctx)
	nodes := []diagNode{}
	if acc, err := s.account(); err == nil {
		self := s.node.NodeID()
		for _, n := range acc.Nodes {
			if n.ID == self || n.TailnetAddr == "" {
				continue
			}
			p := peers[n.TailnetAddr]
			nodes = append(nodes, diagNode{ID: n.ID, Name: n.Name, Addr: n.TailnetAddr, Online: p.Online, Path: p.Path, Endpoint: p.Endpoint})
		}
	} else {
		for addr, p := range peers {
			if strings.HasPrefix(p.Name, "webssh") && strings.Contains(addr, ".") {
				nodes = append(nodes, diagNode{Name: p.Name, Addr: addr, Online: p.Online, Path: p.Path, Endpoint: p.Endpoint})
			}
		}
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	out["nodes"] = nodes
	writeJSON(w, http.StatusOK, out)
	return nil
}

// handleTailnetPing 对 tailnet 里的一台设备探测一次。只接受当前能看到的设备地址。
func (s *Server) handleTailnetPing(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Addr string `json:"addr"`
	}
	if err := readJSON(r, &in); err != nil {
		return err
	}
	peers, err := s.tailnet.Peers(r.Context())
	if err != nil {
		return err
	}
	if _, ok := peers[in.Addr]; !ok {
		return badRequest("Tailscale 网络里没有这个地址的设备")
	}
	res, err := s.tailnet.Ping(r.Context(), in.Addr)
	if err != nil {
		s.log.Info("探测节点失败", "addr", in.Addr, "err", err)
		return &apiError{Status: http.StatusBadGateway, Code: "NODE_OFFLINE", Message: "探测没有得到回应：" + strings.TrimPrefix(err.Error(), "tsnode: ")}
	}
	s.log.Info("探测节点", "addr", in.Addr, "path", res.Path, "endpoint", res.Endpoint, "latencyMs", int(res.LatencyMs))
	writeJSON(w, http.StatusOK, res)
	return nil
}
