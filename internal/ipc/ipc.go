// Package ipc 是主进程和会话进程之间的内部接口：本机套接字的位置、令牌、消息格式。
// 内部接口只由主进程监听，会话进程主动连上来。
// 约定见 docs/日志与会话持久化方案.md 第 3 节和 docs/接口与协议.md 第 7 节。
package ipc

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/xuebkgithub/webssh/internal/session"
	"github.com/xuebkgithub/webssh/internal/sshx"
)

// Proto 是内部接口的版本。主进程更新后旧的会话进程还在运行，所以主进程要认得
// 它支持的每一个版本（MinProto 到 Proto）。
//
//	1  终端会话
//	2  增加出口端的会话进程（Kind 为 proxy）、续传用的取流方式和 notice 消息
//	3  增加文件会话：start 带 Files，之后主进程用 carrier 交来一条条流，在上面调文件接口
//	4  文件会话可以开在本机磁盘上（start 带 Files 和 Local）；会话开始之后还能再 connect，
//	   连好的连接用 peer 登记成传输任务的来源；log 可以自带机器；文件会话和任务的来源
//	   可以是另一台 Agent 的磁盘（start 或 peer 带 Remote、Ticket、Node）；出口端的会话
//	   进程可以提供本机磁盘（connect 带 Files）
//	5  接入另一台 Agent 上正在运行的终端会话（start 带 Attach、Node，不需要先 connect）。
//	   这种会话进程向主进程要流时带 attach、from、client，并多发两种消息 control、size；
//	   主进程多发一种 take。别的会话进程用不到这些
const (
	Proto    = 5
	MinProto = 1
)

// 会话进程的种类，写在 Launch 和 hello 里。
const (
	KindTerminal = ""      // 持有一个终端会话
	KindProxy    = "proxy" // 出口端：替另一台 Agent 持有一条到目标主机的连接
)

// ErrGone 表示要续传的那条连接在出口端已经不存在，不必再试。
var ErrGone = errors.New("ipc: 出口端的连接已不存在")

// DialError 是内部接口拒绝请求时的错误。
type DialError struct {
	Status  int
	Message string
}

func (e *DialError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("内部接口返回 %d", e.Status)
}

// 内部接口的路径。
const (
	PathSession = "/internal/v1/session" // 会话进程的控制与终端流
	// 取一条流。带 ticket：主进程已经拨好的那条。带 node 和 resume：让主进程重新拨到
	// 出口节点，接回名为 resume 的连接（出口端已经没有时返回 410）。
	//
	// 带 node 和 attach：让主进程拨到那台 Agent，接入它上面名为 attach 的终端会话，
	// from 是从会话输出的哪个绝对偏移开始要，client 标识这一次接入。应答 410 表示那个会话
	// 已经不存在，403 表示对方没有允许，426 表示对方的版本不支持：这三种都不必再试。
	PathDial = "/internal/v1/dial"
	// 管理接口：命令行用。后面接本地接口的路径（不带 /api/v1），例如 /internal/v1/admin/status。
	PathAdmin = "/internal/v1/admin"
)

// 二进制帧的第一个字节。
const FrameData = 0x01

// SocketPath 返回内部接口的套接字路径。通常在数据目录里；数据目录太深、超过系统对
// 套接字路径长度的限制时，改放到临时目录，文件名由数据目录决定，两个进程算出来一样。
func SocketPath(dataDir string) string {
	p := filepath.Join(dataDir, "agent.sock")
	if len(p) <= 100 {
		return p
	}
	sum := sha256.Sum256([]byte(dataDir))
	return filepath.Join(os.TempDir(), "webssh-"+hex.EncodeToString(sum[:8])+".sock")
}

// LoadSecret 读取内部接口的密钥，没有就生成。它只存在数据目录里（0600），用来给每个
// 会话算令牌：主进程重启后不需要记住发过哪些令牌，也能认出原来的会话进程。
func LoadSecret(dataDir string) ([]byte, error) {
	path := filepath.Join(dataDir, "internal.key")
	if b, err := os.ReadFile(path); err == nil {
		if key, err := hex.DecodeString(strings.TrimSpace(string(b))); err == nil && len(key) == 32 {
			return key, nil
		}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

// Token 返回某个会话的令牌。
func Token(secret []byte, sessionID string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("session:" + sessionID))
	return hex.EncodeToString(m.Sum(nil))
}

// AdminToken 返回管理接口的令牌。命令行读得到数据目录里的密钥，就算得出它。
func AdminToken(secret []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("admin"))
	return hex.EncodeToString(m.Sum(nil))
}

// ReadSecret 读取内部接口的密钥，没有时不生成。供命令行使用：密钥不存在说明
// Agent 还没有在这个数据目录上运行过。
func ReadSecret(dataDir string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(dataDir, "internal.key"))
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(key) != 32 {
		return nil, errors.New("ipc: internal.key 的内容无效")
	}
	return key, nil
}

// CheckToken 校验令牌。
func CheckToken(secret []byte, sessionID, token string) bool {
	return hmac.Equal([]byte(Token(secret, sessionID)), []byte(token))
}

// Launch 是主进程启动会话进程时从标准输入交给它的内容。
type Launch struct {
	ID     string `json:"id"`
	Token  string `json:"token"`
	Socket string `json:"socket"`
	// KeepSeconds 是连不上主进程时会话最多保留多久。对出口端的会话进程，
	// 是发起端不回来时连接保留多久。
	KeepSeconds int `json:"keepSeconds"`
	// Kind 是会话进程的种类。
	Kind string `json:"kind,omitempty"`
}

// 会话进程的状态，写在 hello 里。
const (
	StateNew     = "new"     // 刚启动，还没有连上目标
	StateRunning = "running" // 终端在运行
	StateExited  = "exited"  // 终端已结束，等主进程取走结果
)

// Msg 是控制消息（文本帧，JSON）。T 决定哪些字段有效。
//
// 会话进程发给主进程：
//
//	hello   连上后的第一条：Proto、ID、PID、State；已启动的还带 Meta、CreatedAt、Total
//	result  对 connect 的应答：OK、Presented，失败时带 Err
//	started 对 start 的应答：OK，失败时带 Err
//	replay  对 resume 的应答：Base 是接下来数据的起始偏移
//	exit    终端结束：Code、Error
//	log     一条日志：Level、Component、Text、Time
//	notice  会话的提示变了：Text，空表示提示已消除
//	control 只有接入另一台 Agent 会话的会话进程发：本机在对方那里的角色变了，You、Held
//	size    同上：对方告知的终端尺寸，Cols、Rows
//
// 出口端的会话进程（Kind 为 proxy）只用 hello、result、log，以及主进程发来的
// connect（只有 Addr、TimeoutMs）、carrier 和 close：
//
//	carrier 有一条新的载体可取：Ticket
//
// 主进程发给会话进程：
//
//	connect 连一次目标：Addr、Ticket、TimeoutMs 和凭据。可以连续发多次（换路径）
//	start   在刚连好的连接上开终端：Cols、Rows、Meta。Local 为 true 时不需要先 connect，
//	        开的是本机的 shell；Remote 为 true 时也不需要，终端在另一台 Agent 上
//	resume  从累计输出的第 From 个字节开始发
//	resize  窗口尺寸：Cols、Rows
//	take    只发给接入另一台 Agent 会话的会话进程：向对方要控制权
//	carrier 文件会话用：有一条新的流可取（Ticket），会话进程取来后在上面提供文件接口
//
// 文件会话的会话进程另外会发 busy（OK 表示有不靠浏览器也在跑的传输任务）：为真时主进程
// 不按"无人查看"回收这个会话。
//
// 文件会话开始之后，主进程还可以发：
//
//	connect 再连一台主机（和建立阶段的一样，应答也是 result）。连好的连接等着下一条 peer
//	peer    把刚连好的连接登记成传输任务的来源：Peer 是它的标识，PeerName 是名称。
//	        Local 为 true 时来源是本机磁盘，不需要先 connect。应答是 peered：OK，失败带 Err
//	unpeer  断开一个来源：Peer
//
//	close   结束会话，会话进程随后退出
type Msg struct {
	T string `json:"t"`

	Proto     int           `json:"proto,omitempty"`
	Kind      string        `json:"kind,omitempty"`
	ID        string        `json:"id,omitempty"`
	PID       int           `json:"pid,omitempty"`
	State     string        `json:"state,omitempty"`
	Meta      *session.Meta `json:"meta,omitempty"`
	CreatedAt time.Time     `json:"createdAt,omitzero"`
	Total     int64         `json:"total,omitempty"`
	// stats：会话进程量到的、到目标主机的往返时间（微秒）。旧版本的会话进程不发这条消息。
	RTTUs int64 `json:"rttUs,omitempty"`

	OK        bool   `json:"ok,omitempty"`
	Presented string `json:"presented,omitempty"`
	Err       *Error `json:"err,omitempty"`

	Base int64 `json:"base,omitempty"`
	From int64 `json:"from,omitempty"`

	Code  int    `json:"code,omitempty"`
	Error string `json:"error,omitempty"`

	Level     string    `json:"level,omitempty"`
	Component string    `json:"component,omitempty"`
	Text      string    `json:"text,omitempty"`
	Time      time.Time `json:"time,omitzero"`

	Addr string `json:"addr,omitempty"`
	// Ticket 非空时不直连 Addr，而是向主进程取这张票对应的流（经出口节点拨好的）。
	Ticket string `json:"ticket,omitempty"`
	// Resumable 表示票对应的流是到出口端会话进程的载体，上面要跑续传协议；
	// Node 是出口节点，载体断开后凭它重新取。
	Resumable         bool   `json:"resumable,omitempty"`
	Node              string `json:"node,omitempty"`
	TimeoutMs         int    `json:"timeoutMs,omitempty"`
	User              string `json:"user,omitempty"`
	Password          string `json:"password,omitempty"`
	PrivateKey        string `json:"privateKey,omitempty"`
	Passphrase        string `json:"passphrase,omitempty"`
	KnownHostKey      string `json:"knownHostKey,omitempty"`
	AcceptFingerprint string `json:"acceptFingerprint,omitempty"`

	Cols int `json:"cols,omitempty"`
	Rows int `json:"rows,omitempty"`
	// Local 表示终端是本机的 shell，而不是到目标主机的 SSH。发给出口端会话进程的
	// connect 带上它，表示不连目标地址而是打开那台机器自己的终端；它的 hello 也带。
	Local bool `json:"local,omitempty"`
	// Remote 用在 start 里：终端在另一台 Agent 上，Ticket 是到那边会话进程的载体，
	// Node 是那台 Agent。不需要先 connect。
	Remote bool `json:"remote,omitempty"`
	// Attach 用在 start 里：终端是另一台 Agent（Node）上正在运行的会话，Attach 是它在那边的
	// 会话 ID。不需要先 connect。
	Attach string `json:"attach,omitempty"`
	// You 和 Held 用在 control 里：本机在对方那里是不是控制端，对方的会话有没有控制端。
	You  bool `json:"you,omitempty"`
	Held bool `json:"held,omitempty"`
	// Files 用在 start 里：不开终端，在刚连好的连接上打开 SFTP，会话是一个文件会话。
	Files bool `json:"files,omitempty"`
	// Client 用在发给出口端会话进程的 connect 和它的 hello 里：这条连接是远程客户端要的，
	// 不是本账号的另一台 Agent 要的（前者不受 Agent 之间的开关约束）。
	Client bool `json:"client,omitempty"`
	// 文件会话的传输任务：JobsDir 是任务落盘的目录，JobKey 是端点的标识（资产 ID），
	// Adopt 是上一个文件会话留下、交给这个会话接着管的任务。
	JobsDir string   `json:"jobsDir,omitempty"`
	JobKey  string   `json:"jobKey,omitempty"`
	Adopt   []string `json:"adopt,omitempty"`
	// Peer 和 PeerName 用在 peer、unpeer 里：传输任务的来源的标识和名称。
	Peer     string `json:"peer,omitempty"`
	PeerName string `json:"peerName,omitempty"`
	// Machine 和 MachineName 用在 log 里：这条日志说的不是会话自己的那台机器时带上
	// （跨主机复制时，记在来源名下的那几条）。
	Machine     string `json:"machine,omitempty"`
	MachineName string `json:"machineName,omitempty"`
}

// Error 是跨进程传递的连接错误。主进程要按错误的种类决定换不换路径，所以种类要传过去。
type Error struct {
	Kind        string `json:"kind"`
	Message     string `json:"message,omitempty"`
	Mismatch    bool   `json:"mismatch,omitempty"`
	Key         string `json:"key,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

// EncodeError 把连接目标时的错误转成可以传递的形式。
func EncodeError(err error) *Error {
	var hk *sshx.HostKeyError
	detail := func(sentinel error) string {
		return strings.TrimPrefix(strings.TrimPrefix(err.Error(), sentinel.Error()), ": ")
	}
	switch {
	case errors.As(err, &hk):
		return &Error{Kind: "host_key", Mismatch: hk.Mismatch, Key: hk.Key, Fingerprint: hk.Fingerprint}
	case errors.Is(err, sshx.ErrAuthFailed):
		return &Error{Kind: "auth"}
	case errors.Is(err, sshx.ErrNoCredential):
		return &Error{Kind: "no_credential"}
	case errors.Is(err, sshx.ErrBadPrivateKey):
		return &Error{Kind: "bad_key", Message: detail(sshx.ErrBadPrivateKey)}
	case errors.Is(err, sshx.ErrDialTimeout):
		return &Error{Kind: "timeout", Message: detail(sshx.ErrDialTimeout)}
	case errors.Is(err, sshx.ErrUnreachable):
		return &Error{Kind: "unreachable", Message: detail(sshx.ErrUnreachable)}
	case errors.Is(err, sshx.ErrHandshake):
		return &Error{Kind: "handshake", Message: detail(sshx.ErrHandshake)}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return &Error{Kind: "canceled"}
	}
	return &Error{Kind: "other", Message: err.Error()}
}

// Decode 还原成主进程里原来的错误类型。
func (e *Error) Decode() error {
	wrap := func(sentinel error) error {
		if e.Message == "" {
			return sentinel
		}
		return fmt.Errorf("%w: %s", sentinel, e.Message)
	}
	switch e.Kind {
	case "host_key":
		return &sshx.HostKeyError{Mismatch: e.Mismatch, Key: e.Key, Fingerprint: e.Fingerprint}
	case "auth":
		return sshx.ErrAuthFailed
	case "no_credential":
		return sshx.ErrNoCredential
	case "bad_key":
		return wrap(sshx.ErrBadPrivateKey)
	case "timeout":
		return wrap(sshx.ErrDialTimeout)
	case "unreachable":
		return wrap(sshx.ErrUnreachable)
	case "handshake":
		return wrap(sshx.ErrHandshake)
	case "canceled":
		return context.Canceled
	}
	return errors.New("会话进程报告错误: " + e.Message)
}

// Dial 连到主进程的内部接口，返回 WebSocket。query 里的参数随路径一起发出。
func Dial(ctx context.Context, socket, path string, query url.Values, sessionID, token string) (*websocket.Conn, error) {
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}}
	u := url.URL{Scheme: "ws", Host: "agent", Path: path, RawQuery: query.Encode()}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	h.Set("X-WebSSH-Session", sessionID)
	conn, resp, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPClient: client, HTTPHeader: h, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			if resp.StatusCode == http.StatusGone {
				return nil, ErrGone
			}
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return nil, &DialError{Status: resp.StatusCode, Message: strings.TrimSpace(string(body))}
		}
		return nil, err
	}
	conn.SetReadLimit(1 << 20)
	return conn, nil
}
