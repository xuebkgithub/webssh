package files

import (
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"os"

	"github.com/pkg/sftp"
)

// 另一台 Agent 的磁盘：那台 Agent 的会话进程在一条流上提供 SFTP 服务（Serve），这边
// 用同一条流当 SFTP 客户端（OpenStream、AddStreamPeer）。于是它和 SSH 主机、本机磁盘
// 后面的代码完全一样。约定见 docs/命令行与文件管理方案.md 第 4.1 节。

// PeerNode 是另一台 Agent 的磁盘作为任务来源时的标识前缀，后面是节点 ID。
const PeerNode = "node:"

func localHome() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		if home, err = os.Getwd(); err != nil {
			home = string(os.PathSeparator)
		}
	}
	return home
}

// Serve 在 rw 上提供本机磁盘的 SFTP 服务，直到对方断开。身份是运行这个进程的用户，
// 一开始在它的主目录。对方做的写操作和读了哪些文件记进 log；log 可为 nil。
// 返回前关闭 rw。
func Serve(rw io.ReadWriteCloser, log *slog.Logger) error {
	var in io.Reader = rw
	if log != nil {
		in = &sniffer{r: rw, log: log}
	}
	srv, err := sftp.NewServer(struct {
		io.Reader
		io.WriteCloser
	}{in, rw}, sftp.WithServerWorkingDirectory(localHome()), sftp.WindowsRootEnumeratesDrives())
	if err != nil {
		rw.Close()
		return err
	}
	err = srv.Serve()
	srv.Close()
	rw.Close()
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return err
}

// OpenStream 把一条已经连到 SFTP 服务端的流打开成端点。流从此归端点所有。
func OpenStream(rw io.ReadWriteCloser, opt Options) (*Endpoint, error) {
	sc, err := sftp.NewClientPipe(rw, rw, sftp.UseConcurrentWrites(true), sftp.UseConcurrentReads(true))
	if err != nil {
		rw.Close()
		return nil, err
	}
	e := newEndpoint(nil, sc, opt)
	go func() {
		<-e.done
		rw.Close()
	}()
	return e, nil
}

// AddStreamPeer 把一条已经连到 SFTP 服务端的流登记成任务的来源。流从此归端点所有。
func (e *Endpoint) AddStreamPeer(key, name string, rw io.ReadWriteCloser) error {
	sc, err := sftp.NewClientPipe(rw, rw, sftp.UseConcurrentWrites(true), sftp.UseConcurrentReads(true))
	if err != nil {
		rw.Close()
		return err
	}
	e.addPeer(key, name, sc, func() { rw.Close() })
	return nil
}

// ---- 记下对方做了什么 ----

// SFTP 的包：4 字节长度，1 字节类型，4 字节请求号，然后是参数。这里只认要记的那几种。
const (
	pktOpen     = 3
	pktSetstat  = 9
	pktRemove   = 13
	pktMkdir    = 14
	pktRmdir    = 15
	pktRename   = 18
	pktSymlink  = 20
	pktExtended = 200

	// 包头里最多留这么多字节来看参数：路径不会比这更长，写文件的内容不用留。
	sniffKeep = 16 << 10
)

// sniffer 从对方发来的字节里认出各个请求，把要记的记进日志。它只看，不改。
// 结果（成没成功）不在这个方向上，所以记的是"对方要求做什么"。
type sniffer struct {
	r   io.Reader
	log *slog.Logger

	head []byte // 还没凑齐的长度
	body []byte // 这个包留下来看的部分
	want int    // body 要凑到多长
	skip int    // 这个包剩下不用看的字节数
}

func (s *sniffer) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	s.feed(p[:n])
	return n, err
}

func (s *sniffer) feed(b []byte) {
	for len(b) > 0 {
		switch {
		case s.skip > 0:
			n := min(s.skip, len(b))
			s.skip -= n
			b = b[n:]
		case s.want > 0:
			n := min(s.want-len(s.body), len(b))
			s.body = append(s.body, b[:n]...)
			b = b[n:]
			if len(s.body) == s.want {
				s.note(s.body)
				s.body, s.want = s.body[:0], 0
			}
		default:
			n := min(4-len(s.head), len(b))
			s.head = append(s.head, b[:n]...)
			b = b[n:]
			if len(s.head) == 4 {
				size := int(binary.BigEndian.Uint32(s.head))
				s.head = s.head[:0]
				s.want = min(size, sniffKeep)
				s.skip = size - s.want
				if s.want == 0 {
					s.skip = size
				}
			}
		}
	}
}

func (s *sniffer) note(pkt []byte) {
	if len(pkt) < 5 {
		return
	}
	typ, rest := pkt[0], pkt[5:]
	str := func() string {
		if len(rest) < 4 {
			rest = nil
			return ""
		}
		n := int(binary.BigEndian.Uint32(rest))
		if n > len(rest)-4 {
			rest = nil
			return ""
		}
		v := string(rest[4 : 4+n])
		rest = rest[4+n:]
		return v
	}
	switch typ {
	case pktOpen:
		p := str()
		if len(rest) < 4 {
			return
		}
		// 标志：1 读，2 写，4 追加，8 新建，16 清空。
		if flags := binary.BigEndian.Uint32(rest); flags&^1 != 0 {
			s.log.Info("写入文件", "path", p, "truncate", flags&16 != 0)
		} else {
			s.log.Info("读取文件", "path", p)
		}
	case pktRemove:
		s.log.Info("删除", "path", str())
	case pktRmdir:
		s.log.Info("删除目录", "path", str())
	case pktMkdir:
		s.log.Info("新建目录", "path", str())
	case pktRename:
		from := str()
		s.log.Info("改名或移动", "path", from, "to", str())
	case pktSetstat:
		s.log.Info("改属性", "path", str())
	case pktSymlink:
		// OpenSSH 的参数顺序和标准相反，两个都记下来，不分谁是谁。
		a := str()
		s.log.Info("建链接", "path", a, "other", str())
	case pktExtended:
		switch str() {
		case "posix-rename@openssh.com":
			from := str()
			s.log.Info("改名或移动", "path", from, "to", str(), "overwrite", true)
		case "hardlink@openssh.com":
			from := str()
			s.log.Info("建硬链接", "path", from, "to", str())
		}
	}
}
