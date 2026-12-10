package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/asset"
	"github.com/xuebkgithub/webssh/internal/files"
	"github.com/xuebkgithub/webssh/internal/ipc"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/session"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// 文件会话：打开一台资产上的文件。约定见 docs/命令行与文件管理方案.md 第 4 节。
//
// 文件会话是 kind 为 files 的会话，和终端会话走同一套会话管理：由独立的会话进程持有
// 自己的 SSH 连接，主进程重启后接回，经出口节点时靠续传协议扛住隧道中断，没有浏览器
// 查看时按保留时长回收。区别只在它没有终端输出：浏览器附着到它的流上只收状态，文件
// 操作走下面这组接口，由主进程转给会话进程。

// kindFiles 是文件会话在会话信息里的种类。
const kindFiles = "files"

const (
	// uploadChunkMax 是一次上传请求体的上限。界面按 4 MiB 一段发。
	uploadChunkMax = 64 << 20
	// 传输结束后这么久之内仍然算"有传输在进行"：分段上传的两段之间没有请求在路上。
	transferGrace = 15 * time.Second
)

// SetFileLogs 让文件操作的日志写进单独的存储（files.log）。在开始服务之前调用。
func (s *Server) SetFileLogs(store *logx.Store) {
	s.FileLogs = store
	s.filesLog = logx.Component(store.Logger(), "files")
}

// isUpload 报告请求是不是上传文件的一段：它的请求体是文件内容，不是 JSON，上限也不同。
func isUpload(r *http.Request) bool {
	return r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/files/") && strings.HasSuffix(r.URL.Path, "/upload")
}

// openStream 让会话进程来取一条流，返回主进程这一头。文件接口的 HTTP 请求走在它上面。
func (l *holderLink) openStream(ctx context.Context) (net.Conn, error) {
	a, b := net.Pipe()
	ticket := l.s.putTicket(b)
	if err := l.send(ipc.Msg{T: "carrier", Ticket: ticket}); err != nil {
		a.Close()
		b.Close()
		return nil, err
	}
	return a, nil
}

// fileClient 返回调用这个会话进程的文件接口用的 HTTP 客户端。
func (l *holderLink) fileClient() *http.Client {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fileHC == nil {
		l.fileHC = &http.Client{Transport: &http.Transport{
			DialContext:         func(ctx context.Context, _, _ string) (net.Conn, error) { return l.openStream(ctx) },
			DisableCompression:  true,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     time.Minute,
		}}
	}
	return l.fileHC
}

// noteUpload 记下一个文件开始上传的时间；已经记过时返回当时的时间和 false。
func (l *holderLink) noteUpload(p string) (started time.Time, first bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.uploads == nil {
		l.uploads = map[string]time.Time{}
	}
	if t, ok := l.uploads[p]; ok {
		return t, false
	}
	now := time.Now()
	l.uploads[p] = now
	return now, true
}

func (l *holderLink) endUpload(p string) {
	l.mu.Lock()
	delete(l.uploads, p)
	l.mu.Unlock()
}

// handleCreateFiles 打开一条资产上的文件。连接过程（选路、主机公钥确认、错误码）和
// 打开终端完全一样，只是连上之后开的是 SFTP。
func (s *Server) handleCreateFiles(w http.ResponseWriter, r *http.Request) error {
	v, err := s.unlockedVault()
	if err != nil {
		return err
	}
	var in struct {
		AssetID       string `json:"assetId"`
		AcceptHostKey string `json:"acceptHostKey"`
		Path          string `json:"path"`
		// Local 为真时打开的是 Agent 所在机器的磁盘，不需要 assetId。
		Local bool `json:"local"`
		// Node 不为空时打开的是本账号另一台 Agent 所在机器的磁盘。
		Node string `json:"node"`
	}
	if err := readJSON(r, &in); err != nil {
		return err
	}
	if in.Local {
		return s.createLocalFiles(w, r)
	}
	if in.Node != "" {
		return s.createNodeFiles(w, r, in.Node)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	o, err := s.openAsset(ctx, v, in.AssetID, in.AcceptHostKey, in.Path)
	if err != nil {
		return err
	}
	a, res, link := o.a, o.res, o.res.link
	pathID := "direct"
	if res.node != "" {
		pathID = res.node
	}
	meta := session.Meta{AssetID: a.ID, Title: a.Name, Path: pathID, PathName: res.nodeName, Transport: res.transport, Kind: kindFiles}
	if fromAdmin(r) {
		meta.By = adminRemote
	}
	flog := logx.Machine(s.filesLog, a.ID, a.Name)
	// 这条资产上一次留下的没完成的任务，交给这个新的文件会话接着管。挑选和交出去之间
	// 不能有别的文件会话插进来，所以整段串行。
	s.adoptMu.Lock()
	jobsDir := s.cfg.Path("jobs")
	reply, err := link.request(ctx, ipc.Msg{T: "start", Files: true, Meta: &meta, JobsDir: jobsDir, JobKey: a.ID, Adopt: s.orphanJobs(jobsDir, a.ID)}, "started")
	s.adoptMu.Unlock()
	if err != nil || !reply.OK {
		link.Close()
		msg := "已登录，但打不开这台主机的文件"
		if err == nil && reply.Err != nil {
			err = errors.New(reply.Err.Message)
			msg = "已登录，但这台主机没有开启 SFTP"
		}
		flog.Warn("打不开文件会话", "err", err, "from", r.RemoteAddr)
		return &apiError{Status: http.StatusBadGateway, Code: "FILE_NO_SFTP", Message: msg}
	}
	link.markStarted()
	warning := s.rememberHost(v, o, in.Path)

	sess := s.sessions.AddWithID(link.id, time.Now(), link, meta)
	link.send(ipc.Msg{T: "resume"})
	flog.Info("已打开文件会话", "session", link.id, "path", pathID, "from", r.RemoteAddr)
	out := map[string]any{"session": sess.Info(), "steps": res.steps}
	if warning != "" {
		out["warning"] = warning
	}
	writeJSON(w, http.StatusCreated, out)
	return nil
}

// createLocalFiles 打开 Agent 所在机器的磁盘。权限和本机终端一样：能开这台机器的 shell
// 就能读写它的文件（D50）。
func (s *Server) createLocalFiles(w http.ResponseWriter, r *http.Request) error {
	flog := logx.Machine(s.filesLog, logx.MachineLocal, "本机")
	if !s.localShellAllowed(r) {
		msg := "本机终端没有打开，所以也不能访问这台机器的文件。请在这台机器上的“设置 → 访问”里打开"
		if s.cfg.Get().LocalShell {
			msg = "这台机器不允许局域网里的设备访问它的文件"
		}
		flog.Warn("拒绝打开本机磁盘", "from", r.RemoteAddr)
		return &apiError{Status: http.StatusForbidden, Code: "LOCAL_SHELL_DISABLED", Message: msg}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	link, err := s.spawnHolder(ctx)
	if err != nil {
		return err
	}
	meta := session.Meta{Title: localTitle(), Path: pathLocal, Kind: kindFiles}
	if fromAdmin(r) {
		meta.By = adminRemote
	}
	s.adoptMu.Lock()
	jobsDir := s.cfg.Path("jobs")
	reply, err := link.request(ctx, ipc.Msg{T: "start", Files: true, Local: true, Meta: &meta, JobsDir: jobsDir, JobKey: files.PeerLocal, Adopt: s.orphanJobs(jobsDir, files.PeerLocal)}, "started")
	s.adoptMu.Unlock()
	if err != nil || !reply.OK {
		link.Close()
		if err == nil && reply.Err != nil {
			err = errors.New(reply.Err.Message)
		}
		flog.Warn("打不开本机磁盘", "err", err, "from", r.RemoteAddr)
		return &apiError{Status: http.StatusBadGateway, Code: "FILE_FAILED", Message: "打不开这台机器的磁盘"}
	}
	link.markStarted()
	sess := s.sessions.AddWithID(link.id, time.Now(), link, meta)
	link.send(ipc.Msg{T: "resume"})
	flog.Info("已打开文件会话", "session", link.id, "path", pathLocal, "from", r.RemoteAddr)
	writeJSON(w, http.StatusCreated, map[string]any{"session": sess.Info()})
	return nil
}

// dialNodeFiles 经隧道让另一台 Agent 提供它的磁盘，返回到那边会话进程的载体。
// 这条通道会报给 Relay；end 是 Relay 的管理员要求断开它时的做法（结束用它的那个文件会话），
// 由调用的人在知道是哪个会话之后填进去。
func (s *Server) dialNodeFiles(ctx context.Context, nodeID string, end *tunnel.Ender) (net.Conn, string, error) {
	acc, err := s.account()
	if err != nil {
		return nil, "", err
	}
	n, ok := acc.Node(nodeID)
	if !ok || nodeID == s.node.NodeID() {
		return nil, "", &apiError{Status: http.StatusNotFound, Code: "NODE_OFFLINE", Message: "没有这台 Agent"}
	}
	keep := time.Duration(max(s.cfg.Get().SessionKeepMinutes, 1)) * time.Minute
	conn, err := s.dialer.DialFiles(tunnel.WithLabel(ctx, tunnel.Label{Kind: "files", Name: n.Name, End: end.Fire}), nodeID, keep)
	if err == nil {
		return conn, n.Name, nil
	}
	s.forgetCaps(nodeID)
	var te *tunnel.TargetError
	switch {
	case errors.Is(err, tunnel.ErrShellDisabled):
		return nil, n.Name, &apiError{Status: http.StatusForbidden, Code: "REMOTE_SHELL_DISABLED",
			Message: "“" + n.Name + "”没有允许其他 Agent 访问它。要在那台机器自己的界面上打开“允许其他 Agent 打开本机终端和文件”"}
	case errors.Is(err, tunnel.ErrFilesUnsupported):
		return nil, n.Name, &apiError{Status: http.StatusBadGateway, Code: "REMOTE_SHELL_DISABLED", Message: "“" + n.Name + "”的 Agent 版本还不支持访问它的文件，请先更新它"}
	case errors.As(err, &te):
		return nil, n.Name, &apiError{Status: http.StatusBadGateway, Code: "FILE_FAILED", Message: "“" + n.Name + "”打不开文件：" + te.Reason}
	}
	return nil, n.Name, err
}

// createNodeFiles 打开本账号另一台 Agent 所在机器的磁盘。磁盘由那边的会话进程提供，
// 这边的会话进程经续传流和它通信，隧道断开、两边主进程重启都不影响。那台机器要自己
// 打开"允许其他 Agent 打开本机终端"。
func (s *Server) createNodeFiles(w http.ResponseWriter, r *http.Request, nodeID string) error {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	ender := &tunnel.Ender{}
	conn, name, err := s.dialNodeFiles(ctx, nodeID, ender)
	flog := logx.Machine(s.filesLog, nodeID, name)
	if err != nil {
		flog.Warn("打不开另一台 Agent 的文件", "err", err, "from", r.RemoteAddr)
		return err
	}
	link, err := s.spawnHolder(ctx)
	if err != nil {
		conn.Close()
		return err
	}
	s.rememberLabel(link.id, tunnel.Label{Kind: "files", Name: name})
	ender.Set(func() { s.endByRelay(link.id, link) })
	acc, _ := s.account()
	transport := ""
	if acc != nil {
		transport = acc.Mode()
	}
	meta := session.Meta{Title: name, Path: nodeID, PathName: name, Transport: transport, Kind: kindFiles, Node: nodeID}
	if fromAdmin(r) {
		meta.By = adminRemote
	}
	key := files.PeerNode + nodeID
	s.adoptMu.Lock()
	jobsDir := s.cfg.Path("jobs")
	reply, err := link.request(ctx, ipc.Msg{T: "start", Files: true, Remote: true, Ticket: s.putTicket(conn), Node: nodeID, Meta: &meta,
		JobsDir: jobsDir, JobKey: key, Adopt: s.orphanJobs(jobsDir, key)}, "started")
	s.adoptMu.Unlock()
	if err != nil || !reply.OK {
		link.Close()
		msg := "打不开“" + name + "”的文件"
		if err == nil && reply.Err != nil {
			err = errors.New(reply.Err.Message)
			msg += "：" + reply.Err.Message
		}
		flog.Warn("打不开另一台 Agent 的文件", "err", err, "from", r.RemoteAddr)
		return &apiError{Status: http.StatusBadGateway, Code: "FILE_FAILED", Message: msg}
	}
	link.markStarted()
	sess := s.sessions.AddWithID(link.id, time.Now(), link, meta)
	link.send(ipc.Msg{T: "resume"})
	flog.Info("已打开文件会话", "session", link.id, "path", nodeID, "from", r.RemoteAddr)
	writeJSON(w, http.StatusCreated, map[string]any{"session": sess.Info()})
	return nil
}

// peerOf 核对任务的来源（界面给的标识），返回规范的标识和它的名称。来源就是这个文件
// 会话自己的端点时返回空标识：那是同一台机器里的复制。
func (s *Server) peerOf(r *http.Request, info session.Info, key string) (string, string, error) {
	if key == files.PeerLocal {
		if info.Path == pathLocal {
			return "", "", nil
		}
		if !s.localShellAllowed(r) {
			return "", "", &apiError{Status: http.StatusForbidden, Code: "LOCAL_SHELL_DISABLED", Message: "这个浏览器不能访问 Agent 所在机器的文件"}
		}
		return key, localTitle(), nil
	}
	if node, ok := strings.CutPrefix(key, files.PeerNode); ok {
		if node != "" && node == info.Node {
			return "", "", nil
		}
		acc, err := s.account()
		if err != nil {
			return "", "", err
		}
		n, ok := acc.Node(node)
		if !ok || node == s.node.NodeID() {
			return "", "", &apiError{Status: http.StatusNotFound, Code: "NODE_OFFLINE", Message: "没有这台 Agent"}
		}
		return key, n.Name, nil
	}
	id, ok := strings.CutPrefix(key, files.PeerAsset)
	if !ok || id == "" {
		return "", "", badRequest("来源不对")
	}
	if id == info.AssetID && info.Path != pathLocal && info.Node == "" {
		return "", "", nil
	}
	v, err := s.unlockedVault()
	if err != nil {
		return "", "", err
	}
	it, err := v.Item(id)
	if err != nil {
		return "", "", err
	}
	a, ok := asset.FromItem(it)
	if !ok || a.IsForward() {
		return "", "", vault.ErrNotFound
	}
	return key, a.Name, nil
}

// ensurePeer 让文件会话的会话进程连上任务的来源：本机磁盘直接打开；别的资产要它再建
// 一条 SSH 连接（选路、核对主机公钥都和打开文件一样）。数据从此只在那个进程里流动。
func (s *Server) ensurePeer(r *http.Request, link *holderLink, info session.Info, key string) error {
	link.peerMu.Lock()
	defer link.peerMu.Unlock()
	mid, mname := info.Meta.Machine()
	flog := logx.Machine(s.filesLog, mid, mname).With("session", info.ID, "from", r.RemoteAddr)
	failed := func(msg string) error {
		return &apiError{Status: http.StatusBadGateway, Code: "FILE_PEER_FAILED", Message: msg}
	}
	if link.proto.Load() < 4 {
		return failed("这个文件会话是旧版本打开的，不能跨机器传。关掉它重新打开后再试")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	req := ipc.Msg{T: "peer", Peer: key}
	if key == files.PeerLocal {
		if !s.localShellAllowed(r) {
			return &apiError{Status: http.StatusForbidden, Code: "LOCAL_SHELL_DISABLED", Message: "这个浏览器不能访问 Agent 所在机器的文件"}
		}
		req.Local, req.PeerName = true, localTitle()
	} else if node, ok := strings.CutPrefix(key, files.PeerNode); ok {
		// 另一台 Agent 的磁盘：经隧道拨过去，载体交给会话进程。
		// 这条载体属于正在用的这个文件会话：被 Relay 的管理员断开时结束的是它。
		ender := &tunnel.Ender{}
		ender.Set(func() { s.endByRelay(link.id, link) })
		conn, name, err := s.dialNodeFiles(ctx, node, ender)
		if err != nil {
			flog.Warn("连不上来源", "source", name, "err", err)
			return err
		}
		req.Remote, req.Ticket, req.Node, req.PeerName = true, s.putTicket(conn), node, name
	} else {
		v, err := s.unlockedVault()
		if err != nil {
			return err
		}
		it, err := v.Item(strings.TrimPrefix(key, files.PeerAsset))
		if err != nil {
			return err
		}
		a, ok := asset.FromItem(it)
		if !ok || a.IsForward() {
			return vault.ErrNotFound
		}
		known := a.HostKey
		if known == "" {
			known = s.hostKeys.get(a.ID)
		}
		if known == "" {
			// 没有确认过指纹的主机不在这里确认：那一步要用户看着。
			return &apiError{Status: http.StatusConflict, Code: "FILE_PEER_HOSTKEY", Message: "还没有确认过“" + a.Name + "”的主机指纹。先打开一次它的终端或文件，再传"}
		}
		if _, err := s.connectAssetOn(ctx, link, a, known, "", ""); err != nil {
			flog.Warn("连不上来源", "source", a.Name, "err", err)
			return err
		}
		req.PeerName = a.Name
	}
	reply, err := link.request(ctx, req, "peered")
	if err != nil {
		return failed("文件会话没有回应，稍后再试")
	}
	if !reply.OK {
		msg := "打不开来源上的文件"
		if reply.Err != nil {
			msg += "：" + reply.Err.Message
		}
		flog.Warn("连不上来源", "source", req.PeerName, "err", msg)
		return failed(msg)
	}
	flog.Info("已连上来源", "source", req.PeerName)
	return nil
}

// dropLocalPeers 让所有文件会话断开"本机磁盘"这个来源：本机终端的开关关掉了。
func (s *Server) dropLocalPeers() {
	s.internal.mu.Lock()
	links := make([]*holderLink, 0, len(s.internal.links))
	for _, l := range s.internal.links {
		links = append(links, l)
	}
	s.internal.mu.Unlock()
	for _, l := range links {
		if l.proto.Load() >= 4 {
			l.send(ipc.Msg{T: "unpeer", Peer: files.PeerLocal})
		}
	}
}

// fileLink 找到请求指的那个文件会话和持有它的会话进程。
func (s *Server) fileLink(r *http.Request) (*holderLink, session.Info, error) {
	sess, err := s.sessionFor(r)
	if err != nil {
		return nil, session.Info{}, err
	}
	info := sess.Info()
	gone := &apiError{Status: http.StatusNotFound, Code: "SESSION_GONE", Message: "文件会话已经结束"}
	if info.Kind != kindFiles {
		return nil, info, gone
	}
	if slot := r.PathValue("slot"); slot != "" && slot != "0" {
		return nil, info, badRequest("没有这一栏")
	}
	if info.Exited {
		if info.ExitError != "" {
			gone.Message = "文件会话已经结束：" + info.ExitError
		}
		return nil, info, gone
	}
	s.internal.mu.Lock()
	link := s.internal.links[info.ID]
	s.internal.mu.Unlock()
	if link == nil {
		return nil, info, gone
	}
	return link, info, nil
}

// 各个文件操作：方法、要不要记日志。列目录和查属性不记。
var fileOps = map[string]struct {
	method string
	name   string // 日志里的说法；空表示不记
}{
	"list":     {http.MethodGet, ""},
	"stat":     {http.MethodGet, ""},
	"usage":    {http.MethodGet, ""},
	"download": {http.MethodGet, "下载"},
	"mkdir":    {http.MethodPost, "新建目录"},
	"rename":   {http.MethodPost, "改名或移动"},
	"remove":   {http.MethodPost, "删除"},
	"chmod":    {http.MethodPost, "改权限"},
	"chown":    {http.MethodPost, "改属主"},
	"symlink":  {http.MethodPost, "建链接"},
	"freename": {http.MethodGet, ""},
	"archive":  {http.MethodGet, "打包下载"},
}

// jobKeep 是没人接回的任务在盘上留多久。
const jobKeep = 7 * 24 * time.Hour

// orphanJobs 返回落盘的任务里属于端点 key、而且持有它的文件会话已经不在的那些。
// 顺手清掉放了太久没人要的。
func (s *Server) orphanJobs(dir, key string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, de := range entries {
		id, ok := strings.CutSuffix(de.Name(), ".json")
		if !ok {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, de.Name()))
		var j struct{ ID, Key, Owner string }
		if err != nil || json.Unmarshal(raw, &j) != nil || j.ID != id {
			continue
		}
		if sess, err := s.sessions.Get(j.Owner); err == nil && !sess.Info().Exited {
			continue // 还有文件会话管着
		}
		if fi, err := de.Info(); err == nil && time.Since(fi.ModTime()) > jobKeep {
			os.Remove(filepath.Join(dir, de.Name()))
			os.Remove(filepath.Join(dir, id+".done"))
			continue
		}
		if j.Key == key {
			out = append(out, id)
		}
	}
	return out
}

// handleFileJobs 把任务接口转给会话进程：列出、新建、暂停/继续/取消/处理同名、移除。
// 任务的开始、结束和每个文件由会话进程自己记日志；这里把来源地址带过去。
//
// 任务的来源可以在别的端点上（另一条资产、本机磁盘）。会话进程没连着来源时回一个
// FILE_PEER_NEEDED，这里替它连上再重发一次。
func (s *Server) handleFileJobs(w http.ResponseWriter, r *http.Request) error {
	link, info, err := s.fileLink(r)
	if err != nil {
		return err
	}
	target := "http://files/jobs"
	if id := r.PathValue("job"); id != "" {
		target += "/" + url.PathEscape(id)
	}
	var raw []byte
	if r.Method == http.MethodPost || r.Method == http.MethodPatch {
		if raw, err = io.ReadAll(r.Body); err != nil {
			return err
		}
	}
	if r.Method == http.MethodPost {
		// 新建任务：来源是谁由这里核对，名称也由这里填，不信界面给的。
		var in map[string]any
		if json.Unmarshal(raw, &in) != nil {
			return badRequest("请求体不是合法的 JSON")
		}
		delete(in, "fromName")
		if key, _ := in["from"].(string); key != "" {
			key, name, err := s.peerOf(r, info, key)
			if err != nil {
				return err
			}
			if key == "" {
				delete(in, "from")
			} else {
				in["from"], in["fromName"] = key, name
			}
		}
		raw, _ = json.Marshal(in)
	}
	do := func() (int, []byte, error) {
		var body io.Reader
		if raw != nil {
			body = bytes.NewReader(raw)
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target, body)
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("X-WebSSH-From", r.RemoteAddr)
		if s.localShellAllowed(r) {
			req.Header.Set("X-WebSSH-Local", "1")
		}
		resp, err := link.fileClient().Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		return resp.StatusCode, out, nil
	}
	status, out, err := do()
	if err == nil && status == http.StatusConflict {
		var e struct{ Code, Peer string }
		if json.Unmarshal(out, &e) == nil && e.Code == "FILE_PEER_NEEDED" {
			if err := s.ensurePeer(r, link, info, e.Peer); err != nil {
				return err
			}
			status, out, err = do()
		}
	}
	if err != nil {
		if r.Context().Err() != nil {
			return nil
		}
		mid, mname := info.Meta.Machine()
		logx.Machine(s.filesLog, mid, mname).Warn("文件会话没有回应", "session", info.ID, "op", "jobs", "method", r.Method, "err", err, "from", r.RemoteAddr)
		return &apiError{Status: http.StatusBadGateway, Code: "FILE_DISCONNECTED", Message: "文件会话没有回应，可能正在重新连接，稍后再试"}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	w.Write(out)
	return nil
}

// handleFileOp 把一个文件操作转给持有这个文件会话的会话进程，并记进文件日志。
func (s *Server) handleFileOp(w http.ResponseWriter, r *http.Request) error {
	link, info, err := s.fileLink(r)
	if err != nil {
		return err
	}
	op := r.PathValue("op")
	spec, ok := fileOps[op]
	upload := op == "upload" && (r.Method == http.MethodPut || r.Method == http.MethodGet)
	if !upload && (!ok || spec.method != r.Method) {
		return &apiError{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "接口不存在"}
	}
	mid, mname := info.Meta.Machine()
	flog := logx.Machine(s.filesLog, mid, mname).With("session", info.ID, "from", r.RemoteAddr)
	q := r.URL.Query()

	// 请求体：操作类的是一小段 JSON，读出来既转发也用来记日志；上传的是文件内容，直接流过去。
	var body io.Reader
	var args map[string]any
	length := int64(0)
	switch {
	case r.Method == http.MethodPost:
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return err
		}
		if json.Unmarshal(raw, &args) != nil {
			return badRequest("请求体不是合法的 JSON")
		}
		body, length = bytes.NewReader(raw), int64(len(raw))
	case r.Method == http.MethodPut:
		body, length = r.Body, r.ContentLength
	}
	stream := op == "download" || op == "archive"
	transfer := stream || r.Method == http.MethodPut
	if transfer {
		s.transfers.Add(1)
		defer func() {
			s.lastTransfer.Store(time.Now().UnixNano())
			s.transfers.Add(-1)
		}()
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, "http://files/0/"+op+"?"+q.Encode(), body)
	if err != nil {
		return err
	}
	req.ContentLength = length
	req.Header.Set("X-WebSSH-From", r.RemoteAddr)
	for _, h := range []string{"Range", "If-Range", "Content-Type"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	began := time.Now()
	var upStarted time.Time
	if r.Method == http.MethodPut {
		first := false
		upStarted, first = link.noteUpload(q.Get("path"))
		switch {
		case q.Get("offset") == "0":
			flog.Info("开始上传", "path", q.Get("path"), "size", q.Get("total"), "overwrite", q.Get("overwrite") == "1", "job", q.Get("job"))
		case first:
			// 这次运行里第一次见到这个文件，却不是从头开始：是接着之前的传。
			flog.Info("接着上传", "path", q.Get("path"), "offset", q.Get("offset"), "size", q.Get("total"))
		}
	}
	resp, err := link.fileClient().Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			// 浏览器自己断开了（取消、关页面）。
			if spec.name != "" || r.Method == http.MethodPut {
				flog.Warn(logName(op, r.Method)+"被中断", "path", q.Get("path"))
			}
			return nil
		}
		flog.Warn("文件会话没有回应", "op", op, "err", err)
		return &apiError{Status: http.StatusBadGateway, Code: "FILE_DISCONNECTED", Message: "文件会话没有回应，可能正在重新连接，稍后再试"}
	}
	defer resp.Body.Close()

	for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	if resp.StatusCode >= 400 || r.Method != http.MethodGet {
		// 结果是一小段 JSON：读出来记日志，再原样交给浏览器。
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		var out map[string]any
		json.Unmarshal(raw, &out)
		s.logFileResult(flog, op, r.Method, q, args, out, resp.StatusCode, began, upStarted, link)
		w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		w.WriteHeader(resp.StatusCode)
		w.Write(raw)
		return nil
	}
	if stream {
		name := path.Base(q.Get("path"))
		if op == "archive" {
			// 包的名字由界面给；没给就用第一项的名字。
			if n := path.Base(strings.ReplaceAll(q.Get("name"), "\\", "/")); q.Get("name") != "" && n != "." && n != "/" {
				name = n
			}
			name = strings.TrimSuffix(name, ".zip") + ".zip"
		}
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
	}
	w.WriteHeader(resp.StatusCode)
	n, cerr := io.Copy(w, resp.Body)
	if op == "archive" {
		attrs := []any{"paths", strings.Join(q["path"], " "), "bytes", n, "took", time.Since(began)}
		if cerr != nil {
			// 包没打完：把连接断掉，浏览器才知道这次下载是坏的。
			flog.Warn("打包下载被中断", attrs...)
			panic(http.ErrAbortHandler)
		}
		flog.Info("打包下载完成", attrs...)
	}
	if op == "download" {
		attrs := []any{"path", q.Get("path"), "bytes", n, "took", time.Since(began)}
		if rg := r.Header.Get("Range"); rg != "" {
			attrs = append(attrs, "range", rg)
		}
		want, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
		if cerr != nil || n < want {
			flog.Warn("下载被中断", attrs...)
		} else {
			flog.Info("下载完成", attrs...)
		}
	}
	return nil
}

func logName(op, method string) string {
	if method == http.MethodPut {
		return "上传"
	}
	return fileOps[op].name
}

// logFileResult 给一次文件操作记一条日志。带路径和结果，不带内容。
func (s *Server) logFileResult(flog *slog.Logger, op, method string, q url.Values, args, out map[string]any, status int, began, upStarted time.Time, link *holderLink) {
	str := func(m map[string]any, k string) string {
		v, _ := m[k].(string)
		return v
	}
	if method == http.MethodPut {
		p := q.Get("path")
		switch {
		case status < 400 && out["done"] == true:
			link.endUpload(p)
			flog.Info("上传完成", "path", p, "size", q.Get("total"), "took", time.Since(upStarted))
		case status < 400 || str(out, "code") == "FILE_OFFSET":
			// 中间的一段，或者位置对不上、浏览器会按实际的长度重发：不逐段记。
		default:
			link.endUpload(p)
			flog.Warn("上传失败", "path", p, "offset", q.Get("offset"), "code", str(out, "code"), "err", str(out, "message"))
		}
		return
	}
	name := fileOps[op].name
	if name == "" {
		return
	}
	var attrs []any
	switch op {
	case "download":
		attrs = []any{"path", q.Get("path")}
	case "archive":
		attrs = []any{"paths", strings.Join(q["path"], " ")}
	case "rename":
		attrs = []any{"path", str(args, "from"), "to", str(args, "to"), "overwrite", args["overwrite"] == true}
	case "remove":
		attrs = []any{"path", str(args, "path"), "recursive", args["recursive"] == true}
	case "chmod":
		mode, _ := args["mode"].(float64)
		attrs = []any{"path", str(args, "path"), "mode", fmt.Sprintf("%04o", int(mode))}
	case "chown":
		attrs = []any{"path", str(args, "path"), "uid", args["uid"], "gid", args["gid"]}
	case "symlink":
		attrs = []any{"path", str(args, "path"), "target", str(args, "target")}
	default:
		attrs = []any{"path", str(args, "path")}
	}
	if status >= 400 {
		flog.Warn(name+"失败", append(attrs, "code", str(out, "code"), "err", str(out, "message"))...)
		return
	}
	flog.Info(name, append(attrs, "took", time.Since(began))...)
}

// transferring 报告现在是不是有文件正在经浏览器传输。
func (s *Server) transferring() bool {
	if s.transfers.Load() > 0 {
		return true
	}
	last := s.lastTransfer.Load()
	return last != 0 && time.Since(time.Unix(0, last)) < transferGrace
}
