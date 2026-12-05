// Package files 是文件会话在会话进程里的那一半：持有到一台机器的 SFTP 连接，
// 把文件操作做成一组 HTTP 接口。主进程经内部接口取到的流来调用它（见 Listener）。
// 约定见 docs/命令行与文件管理方案.md 第 4 节和 docs/接口与协议.md 第 10 节。
package files

import (
	"archive/zip"
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// PartSuffix 接在上传中的文件名后面。传完才改成正式的名字，传到一半的文件不会被当成完整的。
const PartSuffix = ".webssh-part"

// MaxEntries 是一次列目录最多返回的条数。
const MaxEntries = 50000

// Entry 是目录里的一项。
type Entry struct {
	Name string `json:"name"`
	// Type 是 file、dir、link 或 other。
	Type  string `json:"type"`
	Size  int64  `json:"size"`
	Mode  uint32 `json:"mode"`  // 权限位，例如 0644
	MTime int64  `json:"mtime"` // 修改时间，毫秒
	UID   int    `json:"uid"`
	GID   int    `json:"gid"`
	// 软链接：Target 是它指向哪里，TargetDir 表示指向的是目录。
	Target    string `json:"target,omitempty"`
	TargetDir bool   `json:"targetDir,omitempty"`
}

// Endpoint 是一台机器上的文件：一条 SFTP 连接。到 SSH 主机的走那条 SSH 连接；本机磁盘
// 的走进程里的一个 SFTP 服务端（ssh 为 nil），这样两种端点后面的代码完全一样。
type Endpoint struct {
	ssh  *ssh.Client
	sftp *sftp.Client
	home string

	log  *slog.Logger
	jobs *Jobs

	lost string // 连接断开时对用户的说法
	// 任务的来源所在的别的端点（另一台主机、本机磁盘、另一台 Agent 的磁盘），按标识存放。
	pmu   sync.Mutex
	peers map[string]*Peer

	once sync.Once
	done chan struct{}
	err  error
}

// PeerLocal 是本机磁盘作为任务来源时的标识；资产是 PeerAsset 加资产 ID。
const (
	PeerLocal = "local"
	PeerAsset = "asset:"
)

// Peer 是任务的来源所在的另一个端点：只给传输任务读，不对界面开放。
type Peer struct {
	Key, Name string
	sftp      *sftp.Client
	shut      func()
	done      chan struct{}
	once      sync.Once
	used      atomic.Int64 // 最近一次有任务用它的时间
}

func (p *Peer) close() {
	p.once.Do(func() {
		close(p.done)
		p.sftp.Close()
		if p.shut != nil {
			p.shut()
		}
	})
}

func (p *Peer) alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// ErrNoSFTP 表示主机没有提供 SFTP。
var ErrNoSFTP = errors.New("files: 这台主机没有开启 SFTP")

// Open 在已经登录的 SSH 连接上打开 SFTP。成功后连接归 Endpoint 所有，Close 时一并关闭。
func Open(client *ssh.Client, opt Options) (*Endpoint, error) {
	sc, err := sftp.NewClient(client, sftp.UseConcurrentWrites(true), sftp.UseConcurrentReads(true))
	if err != nil {
		return nil, fmt.Errorf("%w（%v）", ErrNoSFTP, err)
	}
	e := newEndpoint(client, sc, opt)
	go keepalive(client, e.done, func() { e.finish(errors.New("连接中断")) })
	return e, nil
}

// OpenLocal 打开本机磁盘：身份是运行这个进程的用户，一开始在它的主目录。
func OpenLocal(opt Options) (*Endpoint, error) {
	sc, shut, err := localSFTP()
	if err != nil {
		return nil, err
	}
	e := newEndpoint(nil, sc, opt)
	go func() {
		<-e.done
		shut()
	}()
	return e, nil
}

func newEndpoint(client *ssh.Client, sc *sftp.Client, opt Options) *Endpoint {
	e := &Endpoint{ssh: client, sftp: sc, done: make(chan struct{}), log: opt.Log, lost: opt.Lost, peers: map[string]*Peer{}}
	if e.log == nil {
		e.log = slog.New(slog.DiscardHandler)
	}
	var err error
	if e.home, err = sc.RealPath("."); err != nil || e.home == "" {
		e.home = "/"
	}
	e.jobs = newJobs(e, opt)
	go func() {
		// SFTP 通道或底层连接断开。
		err := sc.Wait()
		e.finish(err)
	}()
	return e
}

// localSFTP 在进程里起一个 SFTP 服务端，返回连着它的客户端。本机磁盘因此和 SSH 主机
// 用同一套代码；Windows 上根目录列出各个盘，路径写成 /C:/Users/...。
func localSFTP() (*sftp.Client, func(), error) {
	home := localHome()
	// 两根管道：客户端写、服务端读，和反过来的。
	sr, cw := io.Pipe()
	cr, sw := io.Pipe()
	srv, err := sftp.NewServer(struct {
		io.Reader
		io.WriteCloser
	}{sr, sw}, sftp.WithServerWorkingDirectory(home), sftp.WindowsRootEnumeratesDrives())
	if err != nil {
		return nil, nil, err
	}
	shut := func() {
		cw.Close()
		sw.Close()
		sr.Close()
		cr.Close()
	}
	go func() {
		srv.Serve()
		srv.Close()
		shut()
	}()
	sc, err := sftp.NewClientPipe(cr, cw, sftp.UseConcurrentWrites(true), sftp.UseConcurrentReads(true))
	if err != nil {
		shut()
		return nil, nil, err
	}
	return sc, shut, nil
}

func (e *Endpoint) finish(err error) {
	e.once.Do(func() {
		e.err = err
		close(e.done)
		e.sftp.Close()
		if e.ssh != nil {
			e.ssh.Close()
		}
		e.pmu.Lock()
		peers := e.peers
		e.peers = map[string]*Peer{}
		e.pmu.Unlock()
		for _, p := range peers {
			p.close()
		}
	})
}

// keepalive 定时探测连接，没有回应就断开，免得卡在一条已经不通的连接上。
func keepalive(client *ssh.Client, done <-chan struct{}, dead func()) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			if _, _, err := client.SendRequest("keepalive@openssh.com", true, nil); err != nil {
				dead()
				return
			}
		}
	}
}

// ---- 任务的来源 ----

// AddPeer 把一条已经登录的 SSH 连接登记成任务的来源。连接从此归端点所有。
func (e *Endpoint) AddPeer(key, name string, client *ssh.Client) error {
	sc, err := sftp.NewClient(client, sftp.UseConcurrentWrites(true), sftp.UseConcurrentReads(true))
	if err != nil {
		client.Close()
		return fmt.Errorf("%w（%v）", ErrNoSFTP, err)
	}
	p := e.addPeer(key, name, sc, func() { client.Close() })
	go keepalive(client, p.done, p.close)
	return nil
}

// AddLocalPeer 把本机磁盘登记成任务的来源。
func (e *Endpoint) AddLocalPeer(name string) error {
	sc, shut, err := localSFTP()
	if err != nil {
		return err
	}
	e.addPeer(PeerLocal, name, sc, shut)
	return nil
}

func (e *Endpoint) addPeer(key, name string, sc *sftp.Client, shut func()) *Peer {
	p := &Peer{Key: key, Name: name, sftp: sc, shut: shut, done: make(chan struct{})}
	p.used.Store(time.Now().UnixNano())
	go func() {
		sc.Wait()
		p.close()
	}()
	e.pmu.Lock()
	old := e.peers[key]
	e.peers[key] = p
	e.pmu.Unlock()
	if old != nil {
		old.close()
	}
	select {
	case <-e.done:
		// 端点已经结束了：不留。
		p.close()
	default:
	}
	return p
}

// DropPeer 断开一个来源。正在用它的任务会转成"已中断"。
func (e *Endpoint) DropPeer(key string) {
	e.pmu.Lock()
	p := e.peers[key]
	delete(e.peers, key)
	e.pmu.Unlock()
	if p != nil {
		p.close()
	}
}

// peer 返回一个还连着的来源；没有或者已经断了时返回 nil。
func (e *Endpoint) peer(key string) *Peer {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	p := e.peers[key]
	if p != nil && !p.alive() {
		delete(e.peers, key)
		return nil
	}
	return p
}

// peerIdle 是来源没有任务在用时保留多久。
const peerIdle = 3 * time.Minute

// reapPeers 断开闲置太久的来源。inUse 报告某个来源现在有没有任务在用。
func (e *Endpoint) reapPeers(inUse func(key string) bool) {
	e.pmu.Lock()
	var idle []*Peer
	for key, p := range e.peers {
		switch {
		case !p.alive():
			delete(e.peers, key)
		case inUse(key):
			p.used.Store(time.Now().UnixNano())
		case time.Since(time.Unix(0, p.used.Load())) > peerIdle:
			delete(e.peers, key)
			idle = append(idle, p)
		}
	}
	e.pmu.Unlock()
	for _, p := range idle {
		p.close()
	}
}

// Home 返回登录账户的主目录。
func (e *Endpoint) Home() string { return e.home }

// Busy 报告有没有不靠浏览器也在跑的传输任务。
func (e *Endpoint) Busy() bool { return e.jobs.Busy() }

// Done 在连接结束后关闭。
func (e *Endpoint) Done() <-chan struct{} { return e.done }

// Close 关闭 SFTP 和底层连接。
func (e *Endpoint) Close() { e.finish(nil) }

// ---- 作为会话的"终端" ----

// Term 让文件会话能放进和终端会话同一套会话管理里：它没有输出，Read 一直等到连接
// 结束。这样保留时长、重启后接回、经出口节点时的续传都不用另写一套。
type Term struct{ E *Endpoint }

func (t Term) Read([]byte) (int, error)    { <-t.E.done; return 0, io.EOF }
func (t Term) Write(p []byte) (int, error) { return len(p), nil }
func (t Term) Resize(int, int) error       { return nil }
func (t Term) Close() {
	t.E.Close()
	// 等传输任务停下来、记好各自写到了哪。
	<-t.E.jobs.settled
}

// Wait 返回连接是怎么结束的：自己关的是 0，断开的是 -1 和原因。
func (t Term) Wait() (int, error) {
	<-t.E.done
	// 等传输任务停下来、记好各自写到了哪：之后会话进程就退出了。
	<-t.E.jobs.settled
	if t.E.err == nil {
		return 0, nil
	}
	if t.E.lost != "" {
		return -1, errors.New(t.E.lost)
	}
	return -1, errors.New("到主机的连接中断")
}

// ---- 文件操作 ----

// clean 把界面给的路径变成绝对路径。空表示主目录；相对路径相对于主目录。
func (e *Endpoint) clean(p string) string {
	if p == "" {
		return e.home
	}
	if !strings.HasPrefix(p, "/") {
		p = path.Join(e.home, p)
	}
	return path.Clean(p)
}

func entryOf(fi os.FileInfo) Entry {
	en := Entry{Name: fi.Name(), Size: fi.Size(), Mode: uint32(fi.Mode().Perm()), MTime: fi.ModTime().UnixMilli(), Type: "other"}
	m := fi.Mode()
	switch {
	case m&fs.ModeSymlink != 0:
		en.Type = "link"
	case m.IsDir():
		en.Type = "dir"
	case m.IsRegular():
		en.Type = "file"
	}
	if m&fs.ModeSetuid != 0 {
		en.Mode |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		en.Mode |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		en.Mode |= 0o1000
	}
	if st, ok := fi.Sys().(*sftp.FileStat); ok {
		en.UID, en.GID = int(st.UID), int(st.GID)
	}
	return en
}

// resolveLink 给软链接补上它指向哪里、指向的是不是目录。
func (e *Endpoint) resolveLink(full string, en *Entry) {
	if en.Type != "link" {
		return
	}
	en.Target, _ = e.sftp.ReadLink(full)
	if fi, err := e.sftp.Stat(full); err == nil {
		en.TargetDir = fi.IsDir()
	}
}

// List 列出目录。目录在前，各自按名称排序。
func (e *Endpoint) List(dir string) (string, []Entry, bool, error) {
	dir = e.clean(dir)
	infos, err := e.sftp.ReadDir(dir)
	if err != nil {
		return dir, nil, false, err
	}
	truncated := len(infos) > MaxEntries
	if truncated {
		infos = infos[:MaxEntries]
	}
	out := make([]Entry, len(infos))
	for i, fi := range infos {
		out[i] = entryOf(fi)
		e.resolveLink(path.Join(dir, fi.Name()), &out[i])
	}
	isDir := func(en Entry) bool { return en.Type == "dir" || en.TargetDir }
	sort.Slice(out, func(i, j int) bool {
		if isDir(out[i]) != isDir(out[j]) {
			return isDir(out[i])
		}
		return out[i].Name < out[j].Name
	})
	return dir, out, truncated, nil
}

// Stat 返回一项的属性，不跟随软链接。
func (e *Endpoint) Stat(p string) (Entry, error) {
	p = e.clean(p)
	fi, err := e.sftp.Lstat(p)
	if err != nil {
		return Entry{}, err
	}
	en := entryOf(fi)
	en.Name = path.Base(p)
	e.resolveLink(p, &en)
	return en, nil
}

// Usage 是一个文件系统的用量，字节。
type Usage struct {
	Total int64 `json:"total"`
	Free  int64 `json:"free"` // 当前账户可用的
}

// Usage 返回 p 所在文件系统的用量。主机不支持这个扩展时返回错误。
func (e *Endpoint) Usage(p string) (Usage, error) {
	st, err := e.sftp.StatVFS(e.clean(p))
	if err != nil {
		return Usage{}, err
	}
	return Usage{Total: int64(st.Frsize * st.Blocks), Free: int64(st.Frsize * st.Bavail)}, nil
}

// Rename 改名或移动。overwrite 为假时目标已存在就失败。
func (e *Endpoint) Rename(from, to string, overwrite bool) error {
	from, to = e.clean(from), e.clean(to)
	if from == to {
		return nil
	}
	if _, err := e.sftp.Lstat(to); err == nil && !overwrite {
		return fs.ErrExist
	}
	if !overwrite {
		return e.sftp.Rename(from, to)
	}
	if err := e.sftp.PosixRename(from, to); err == nil {
		return nil
	}
	// 主机不支持覆盖式改名：先删再改。
	e.sftp.Remove(to)
	return e.sftp.Rename(from, to)
}

// Remove 删除一项。目录要 recursive 才会连同里面的内容一起删；软链接只删链接本身。
func (e *Endpoint) Remove(p string, recursive bool) error {
	p = e.clean(p)
	if p == "/" || p == e.home {
		return errors.New("不能删除根目录或主目录")
	}
	fi, err := e.sftp.Lstat(p)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return e.sftp.Remove(p)
	}
	if recursive {
		return e.sftp.RemoveAll(p)
	}
	return e.sftp.RemoveDirectory(p)
}

// ---- HTTP ----

// Handler 返回文件操作的 HTTP 接口。路径第一段是端点槽的编号，现在只有 0。
func (e *Endpoint) Handler() http.Handler {
	mux := http.NewServeMux()
	h := func(pattern string, fn func(w http.ResponseWriter, r *http.Request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if err := fn(w, r); err != nil {
				writeError(w, err)
			}
		})
	}
	q := func(r *http.Request, k string) string { return r.URL.Query().Get(k) }
	h("GET /0/list", func(w http.ResponseWriter, r *http.Request) error {
		dir, entries, truncated, err := e.List(q(r, "path"))
		if err != nil {
			return err
		}
		return writeJSON(w, map[string]any{"path": dir, "home": e.home, "entries": entries, "truncated": truncated})
	})
	h("GET /0/stat", func(w http.ResponseWriter, r *http.Request) error {
		en, err := e.Stat(q(r, "path"))
		if err != nil {
			return err
		}
		return writeJSON(w, map[string]any{"path": e.clean(q(r, "path")), "entry": en})
	})
	h("GET /0/usage", func(w http.ResponseWriter, r *http.Request) error {
		u, err := e.Usage(q(r, "path"))
		if err != nil {
			return &Error{Status: http.StatusNotImplemented, Code: "FILE_UNSUPPORTED", Message: "这台主机不提供磁盘用量"}
		}
		return writeJSON(w, u)
	})
	h("POST /0/mkdir", func(w http.ResponseWriter, r *http.Request) error {
		var in struct{ Path string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Path == "" {
			return errBad
		}
		p := e.clean(in.Path)
		if _, err := e.sftp.Lstat(p); err == nil {
			return fs.ErrExist
		}
		if err := e.sftp.Mkdir(p); err != nil {
			return err
		}
		return writeJSON(w, map[string]any{"path": p})
	})
	h("POST /0/rename", func(w http.ResponseWriter, r *http.Request) error {
		var in struct {
			From, To  string
			Overwrite bool
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.From == "" || in.To == "" {
			return errBad
		}
		if err := e.Rename(in.From, in.To, in.Overwrite); err != nil {
			return err
		}
		return writeJSON(w, map[string]any{"path": e.clean(in.To)})
	})
	h("POST /0/remove", func(w http.ResponseWriter, r *http.Request) error {
		var in struct {
			Path      string
			Recursive bool
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Path == "" {
			return errBad
		}
		if err := e.Remove(in.Path, in.Recursive); err != nil {
			return err
		}
		return writeJSON(w, map[string]any{"ok": true})
	})
	h("POST /0/chmod", func(w http.ResponseWriter, r *http.Request) error {
		var in struct {
			Path string
			Mode *uint32
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Path == "" || in.Mode == nil || *in.Mode > 0o7777 {
			return errBad
		}
		mode := os.FileMode(*in.Mode & 0o777)
		if *in.Mode&0o4000 != 0 {
			mode |= os.ModeSetuid
		}
		if *in.Mode&0o2000 != 0 {
			mode |= os.ModeSetgid
		}
		if *in.Mode&0o1000 != 0 {
			mode |= os.ModeSticky
		}
		if err := e.sftp.Chmod(e.clean(in.Path), mode); err != nil {
			return err
		}
		return writeJSON(w, map[string]any{"ok": true})
	})
	h("POST /0/chown", func(w http.ResponseWriter, r *http.Request) error {
		var in struct {
			Path     string
			UID, GID *int
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Path == "" || in.UID == nil || in.GID == nil || *in.UID < 0 || *in.GID < 0 {
			return errBad
		}
		if err := e.sftp.Chown(e.clean(in.Path), *in.UID, *in.GID); err != nil {
			return err
		}
		return writeJSON(w, map[string]any{"ok": true})
	})
	h("POST /0/symlink", func(w http.ResponseWriter, r *http.Request) error {
		var in struct{ Target, Path string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Path == "" || in.Target == "" {
			return errBad
		}
		p := e.clean(in.Path)
		if _, err := e.sftp.Lstat(p); err == nil {
			return fs.ErrExist
		}
		// 链接的目标原样写入：相对路径就是相对于链接所在的目录。
		if err := e.sftp.Symlink(in.Target, p); err != nil {
			return err
		}
		return writeJSON(w, map[string]any{"path": p})
	})
	h("GET /0/freename", func(w http.ResponseWriter, r *http.Request) error {
		return writeJSON(w, map[string]any{"path": e.freeName(e.clean(q(r, "path")))})
	})
	h("GET /0/archive", e.archive)
	e.jobs.routes(h)
	h("GET /0/download", e.download)
	h("GET /0/upload", e.uploadProbe)
	h("PUT /0/upload", e.upload)
	return mux
}

// download 发送一个文件，支持 Range（浏览器自带的断点续传靠它）。
func (e *Endpoint) download(w http.ResponseWriter, r *http.Request) error {
	p := e.clean(r.URL.Query().Get("path"))
	fi, err := e.sftp.Stat(p)
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return &Error{Status: http.StatusBadRequest, Code: "FILE_IS_DIR", Message: "这是一个目录"}
	}
	if !fi.Mode().IsRegular() {
		return &Error{Status: http.StatusBadRequest, Code: "FILE_NOT_REGULAR", Message: "这不是普通文件，不能下载"}
	}
	f, err := e.sftp.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	// 类型固定为二进制：不让浏览器把主机上的文件当网页打开。
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", fi.ModTime(), &sizedFile{File: f, size: fi.Size()})
	return nil
}

// sizedFile 让 ServeContent 用已知的大小，不为了量大小去多发一次请求。
type sizedFile struct {
	*sftp.File
	size int64
}

func (s *sizedFile) Seek(offset int64, whence int) (int64, error) {
	if whence == io.SeekEnd {
		return s.File.Seek(s.size+offset, io.SeekStart)
	}
	return s.File.Seek(offset, whence)
}

// uploadProbe 回答"这个文件传到哪了"：上传前和续传前先问一次。
func (e *Endpoint) uploadProbe(w http.ResponseWriter, r *http.Request) error {
	qv := r.URL.Query()
	p := e.clean(qv.Get("path"))
	out := map[string]any{"path": p, "partSize": int64(0), "exists": false}
	if fi, err := e.sftp.Lstat(p); err == nil {
		out["exists"], out["isDir"], out["size"], out["mtime"] = true, fi.IsDir(), fi.Size(), fi.ModTime().UnixMilli()
	}
	part, err := e.sftp.Lstat(p + PartSuffix)
	if id := qv.Get("job"); id != "" {
		// 任务里的文件：传完了没有；没传完的，来源没变才能接着传，位置以任务记下的为准。
		j, jerr := e.jobs.uploadJob(id)
		if jerr != nil {
			return jerr
		}
		size, _ := strconv.ParseInt(qv.Get("size"), 10, 64)
		mtime, _ := strconv.ParseInt(qv.Get("mtime"), 10, 64)
		j.mu.Lock()
		if s, ok := j.done[j.relOf(p)]; ok && s == size {
			out["done"] = true
		}
		if pm := j.Parts[p]; pm != nil && pm.Size == size && pm.MTime == mtime && err == nil && part.Size() >= pm.Safe {
			out["partSize"] = pm.Safe
		}
		j.mu.Unlock()
	} else if err == nil {
		out["partSize"] = part.Size()
	}
	return writeJSON(w, out)
}

// upload 接收文件的一段。参数：path、offset（这一段从哪开始）、total（整个文件多大）、
// mtime（毫秒，可选）、overwrite。数据先写进 <path>.webssh-part，凑够 total 后改成正式的名字。
// offset 和已经收到的长度对不上时返回 409 和实际的长度，浏览器据此接着传。
func (e *Endpoint) upload(w http.ResponseWriter, r *http.Request) error {
	qv := r.URL.Query()
	p := e.clean(qv.Get("path"))
	offset, err1 := strconv.ParseInt(qv.Get("offset"), 10, 64)
	total, err2 := strconv.ParseInt(qv.Get("total"), 10, 64)
	if qv.Get("path") == "" || err1 != nil || err2 != nil || offset < 0 || total < offset {
		return errBad
	}
	overwrite := qv.Get("overwrite") == "1"
	if fi, err := e.sftp.Lstat(p); err == nil {
		if fi.IsDir() {
			return &Error{Status: http.StatusConflict, Code: "FILE_IS_DIR", Message: "已经有一个同名的目录"}
		}
		if !overwrite {
			return fs.ErrExist
		}
	}
	part := p + PartSuffix
	mtime, _ := strconv.ParseInt(qv.Get("mtime"), 10, 64)
	// 属于某个上传任务的：续传的位置以任务记下的"确认写下的长度"为准，并且来源不能变过。
	var j *Job
	var pm *PartMeta
	if id := qv.Get("job"); id != "" {
		var jerr error
		if j, jerr = e.jobs.uploadJob(id); jerr != nil {
			return jerr
		}
	}
	flags := os.O_WRONLY | os.O_CREATE
	if offset == 0 {
		flags |= os.O_TRUNC
		if j != nil {
			pm = &PartMeta{Size: total, MTime: mtime}
			j.mu.Lock()
			j.Parts[p], j.dirty = pm, true
			j.mu.Unlock()
		}
	} else {
		have := int64(0)
		fi, err := e.sftp.Lstat(part)
		if j != nil {
			j.mu.Lock()
			if pm = j.Parts[p]; pm != nil && pm.Size == total && pm.MTime == mtime && err == nil && fi.Size() >= pm.Safe {
				have = pm.Safe
			}
			j.mu.Unlock()
		} else if err == nil {
			have = fi.Size()
		}
		if have != offset {
			return &Error{Status: http.StatusConflict, Code: "FILE_OFFSET", Message: "续传的位置对不上", Extra: map[string]any{"partSize": have}}
		}
	}
	f, err := e.sftp.OpenFile(part, flags)
	if err != nil {
		return err
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		f.Close()
		return err
	}
	n, werr := f.ReadFrom(io.LimitReader(r.Body, total-offset))
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	size := offset + n
	if werr != nil {
		// 这一段没有全部确认写下。写是并发发出去的，出错时返回的长度不可靠，中间还可能
		// 留着空洞，所以只认到这一段的开头：下次从 offset 重新传这一段。
		size = offset
		if j == nil {
			e.sftp.Truncate(part, size)
		}
		var nerr net.Error
		if errors.As(werr, &nerr) || errors.Is(werr, io.ErrUnexpectedEOF) {
			return &Error{Status: http.StatusBadRequest, Code: "FILE_INTERRUPTED", Message: "上传中断", Extra: map[string]any{"partSize": size}}
		}
		return werr
	}
	if pm != nil {
		j.mu.Lock()
		pm.Safe, j.dirty = size, true
		j.mu.Unlock()
	}
	done := size == total
	if done {
		if err := e.Rename(part, p, true); err != nil {
			return err
		}
		if mtime > 0 {
			t := time.UnixMilli(mtime)
			e.sftp.Chtimes(p, t, t)
		}
		if j != nil {
			j.mu.Lock()
			delete(j.Parts, p)
			j.dirty = true
			j.mu.Unlock()
			e.jobs.markDone(j, j.relOf(p), total)
		}
	}
	return writeJSON(w, map[string]any{"path": p, "size": size, "done": done})
}

// archive 把选中的文件和目录边读边打成一个 zip 发出去。读不了的文件跳过，并在包里
// 附一份清单说明。这种下载不能续传。
func (e *Endpoint) archive(w http.ResponseWriter, r *http.Request) error {
	paths := r.URL.Query()["path"]
	if len(paths) == 0 {
		return errBad
	}
	for i, p := range paths {
		paths[i] = e.clean(p)
		if _, err := e.sftp.Lstat(paths[i]); err != nil {
			return err
		}
	}
	w.Header().Set("Content-Type", "application/zip")
	zw := zip.NewWriter(w)
	var skipped []string
	files, bytes := 0, int64(0)
	var add func(full, name string) error
	add = func(full, name string) error {
		if r.Context().Err() != nil {
			return r.Context().Err()
		}
		fi, err := e.sftp.Lstat(full)
		if err != nil {
			skipped = append(skipped, name+"："+toError(err).Message)
			return nil
		}
		hdr := &zip.FileHeader{Name: name, Modified: fi.ModTime(), Method: zip.Deflate}
		hdr.SetMode(fi.Mode())
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			target, err := e.sftp.ReadLink(full)
			if err != nil {
				skipped = append(skipped, name+"："+toError(err).Message)
				return nil
			}
			hdr.Method = zip.Store
			fw, err := zw.CreateHeader(hdr)
			if err != nil {
				return err
			}
			_, err = io.WriteString(fw, target)
			return err
		case fi.IsDir():
			hdr.Name, hdr.Method = name+"/", zip.Store
			if _, err := zw.CreateHeader(hdr); err != nil {
				return err
			}
			infos, err := e.sftp.ReadDir(full)
			if err != nil {
				skipped = append(skipped, name+"/："+toError(err).Message)
				return nil
			}
			for _, c := range infos {
				if err := add(path.Join(full, c.Name()), name+"/"+c.Name()); err != nil {
					return err
				}
			}
			return nil
		case !fi.Mode().IsRegular():
			skipped = append(skipped, name+"：特殊文件，没有打包")
			return nil
		}
		f, err := e.sftp.Open(full)
		if err != nil {
			skipped = append(skipped, name+"："+toError(err).Message)
			return nil
		}
		defer f.Close()
		fw, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		n, err := io.Copy(fw, bufio.NewReaderSize(f, 1<<20))
		if err == nil && n < fi.Size() {
			// 连接断开时读的一头不一定报错，可能只是提前说"读完了"。
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			// 读到一半出错：包里这个文件是坏的，整个下载作废。
			return err
		}
		files++
		bytes += n
		e.log.Info("打包下载", "path", full, "size", n, "from", r.Header.Get("X-WebSSH-From"))
		return nil
	}
	for _, p := range paths {
		if err := add(p, path.Base(p)); err != nil {
			// 响应头已经发出去了，只能把连接断掉，让浏览器知道下载没成。
			e.log.Warn("打包下载中断", "path", p, "err", err, "files", files)
			panic(http.ErrAbortHandler)
		}
	}
	if len(skipped) > 0 {
		if fw, err := zw.Create("没有打包进来的文件.txt"); err == nil {
			io.WriteString(fw, strings.Join(skipped, "\n")+"\n")
		}
	}
	if err := zw.Close(); err != nil {
		panic(http.ErrAbortHandler)
	}
	return nil
}

// ---- 错误 ----

// Error 是文件操作的错误，原样经主进程交给浏览器。
type Error struct {
	Status  int            `json:"-"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Extra   map[string]any `json:"-"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

var errBad = &Error{Status: http.StatusBadRequest, Code: "BAD_REQUEST", Message: "参数不对"}

// toError 把 SFTP 的错误归成界面能说清楚的几类。
func toError(err error) *Error {
	var fe *Error
	var se *sftp.StatusError
	switch {
	case errors.As(err, &fe):
		return fe
	case errors.Is(err, fs.ErrNotExist):
		return &Error{Status: http.StatusNotFound, Code: "FILE_NOT_FOUND", Message: "文件或目录不存在"}
	case errors.Is(err, fs.ErrPermission):
		return &Error{Status: http.StatusForbidden, Code: "FILE_DENIED", Message: "没有权限"}
	case errors.Is(err, fs.ErrExist):
		return &Error{Status: http.StatusConflict, Code: "FILE_EXISTS", Message: "已经有同名的文件或目录"}
	case errors.As(err, &se):
		// 主机只说了"失败"：最常见的是目录非空、目标已存在、磁盘满。把它的原话带上。
		msg := strings.TrimSpace(strings.TrimPrefix(se.Error(), "sftp:"))
		msg = strings.Trim(strings.TrimSuffix(strings.TrimSpace(msg), "(SSH_FX_FAILURE)"), `" `)
		if msg == "" || strings.EqualFold(msg, "failure") {
			msg = "主机拒绝了这个操作（目录非空、目标已存在或空间不足时会这样）"
		}
		return &Error{Status: http.StatusConflict, Code: "FILE_FAILED", Message: msg}
	case errors.Is(err, sftp.ErrSSHFxConnectionLost), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return &Error{Status: http.StatusBadGateway, Code: "FILE_DISCONNECTED", Message: "到主机的连接已断开"}
	}
	return &Error{Status: http.StatusBadGateway, Code: "FILE_FAILED", Message: err.Error()}
}

func writeError(w http.ResponseWriter, err error) {
	e := toError(err)
	body := map[string]any{"code": e.Code, "message": e.Message}
	for k, v := range e.Extra {
		body[k] = v
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(e.Status)
	json.NewEncoder(w).Encode(body)
}

func writeJSON(w http.ResponseWriter, v any) error {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	return json.NewEncoder(w).Encode(v)
}

// ---- 监听 ----

// Listener 把会话进程从主进程取来的流当作连接交给 http.Server。
type Listener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

// NewListener 创建监听。
func NewListener() *Listener {
	return &Listener{conns: make(chan net.Conn), done: make(chan struct{})}
}

// Deliver 交来一条连接。监听已经关闭时把它关掉。
func (l *Listener) Deliver(c net.Conn) {
	select {
	case l.conns <- c:
	case <-l.done:
		c.Close()
	}
}

func (l *Listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *Listener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *Listener) Addr() net.Addr { return addr{} }

type addr struct{}

func (addr) Network() string { return "ipc" }
func (addr) String() string  { return "files" }
