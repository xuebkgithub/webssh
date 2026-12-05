package forward

import (
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
)

// SOCKS5（RFC 1928）里只实现 CONNECT，认证只有"不认证"和用户名密码（RFC 1929）。
// BIND 和 UDP ASSOCIATE 回"不支持的命令"。

const (
	socksVersion    = 5
	socksNoAuth     = 0
	socksUserPass   = 2
	socksNoMethods  = 0xff
	socksCmdConnect = 1
	socksAtypIPv4   = 1
	socksAtypDomain = 3
	socksAtypIPv6   = 4

	socksReplyOK          = 0
	socksReplyFailure     = 1
	socksReplyUnreachable = 4
	socksReplyBadCommand  = 7
	socksReplyBadAddr     = 8
)

// socksHandshake 完成协商和认证，读出客户端要连的目标（域名原样返回，由出口节点解析）。
// 调用方拨完目标后用 reply 告诉客户端成没成。username 和 password 都不为空时要求认证。
func socksHandshake(c net.Conn, username, password string) (target string, reply func(ok bool), err error) {
	head := make([]byte, 2)
	if _, err := io.ReadFull(c, head); err != nil {
		return "", nil, err
	}
	if head[0] != socksVersion {
		return "", nil, fmt.Errorf("不是 SOCKS5（版本 %d）", head[0])
	}
	methods := make([]byte, int(head[1]))
	if _, err := io.ReadFull(c, methods); err != nil {
		return "", nil, err
	}
	want := byte(socksNoAuth)
	if username != "" && password != "" {
		want = socksUserPass
	}
	offered := false
	for _, m := range methods {
		if m == want {
			offered = true
		}
	}
	if !offered {
		c.Write([]byte{socksVersion, socksNoMethods})
		if want == socksUserPass {
			return "", nil, errors.New("客户端没有提供用户名密码认证")
		}
		return "", nil, errors.New("客户端不接受免认证")
	}
	if _, err := c.Write([]byte{socksVersion, want}); err != nil {
		return "", nil, err
	}
	if want == socksUserPass {
		if err := socksAuth(c, username, password); err != nil {
			return "", nil, err
		}
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(c, req); err != nil {
		return "", nil, err
	}
	send := func(code byte) {
		// 绑定地址一律回 0.0.0.0:0，客户端用不到它。
		c.Write([]byte{socksVersion, code, 0, socksAtypIPv4, 0, 0, 0, 0, 0, 0})
	}
	if req[0] != socksVersion {
		return "", nil, errors.New("请求的版本不对")
	}
	var host string
	switch req[3] {
	case socksAtypIPv4, socksAtypIPv6:
		n := net.IPv4len
		if req[3] == socksAtypIPv6 {
			n = net.IPv6len
		}
		ip := make([]byte, n)
		if _, err := io.ReadFull(c, ip); err != nil {
			return "", nil, err
		}
		host = net.IP(ip).String()
	case socksAtypDomain:
		l := make([]byte, 1)
		if _, err := io.ReadFull(c, l); err != nil {
			return "", nil, err
		}
		name := make([]byte, int(l[0]))
		if _, err := io.ReadFull(c, name); err != nil {
			return "", nil, err
		}
		host = string(name)
	default:
		send(socksReplyBadAddr)
		return "", nil, errors.New("不认识的地址类型")
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(c, pb); err != nil {
		return "", nil, err
	}
	port := int(binary.BigEndian.Uint16(pb))
	if req[1] != socksCmdConnect {
		send(socksReplyBadCommand)
		return "", nil, fmt.Errorf("不支持的命令 %d", req[1])
	}
	if host == "" || port == 0 {
		send(socksReplyBadAddr)
		return "", nil, errors.New("目标地址无效")
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), func(ok bool) {
		if ok {
			send(socksReplyOK)
		} else {
			send(socksReplyUnreachable)
		}
	}, nil
}

func socksAuth(c net.Conn, username, password string) error {
	head := make([]byte, 2)
	if _, err := io.ReadFull(c, head); err != nil {
		return err
	}
	if head[0] != 1 {
		return errors.New("认证请求的版本不对")
	}
	user := make([]byte, int(head[1]))
	if _, err := io.ReadFull(c, user); err != nil {
		return err
	}
	l := make([]byte, 1)
	if _, err := io.ReadFull(c, l); err != nil {
		return err
	}
	pass := make([]byte, int(l[0]))
	if _, err := io.ReadFull(c, pass); err != nil {
		return err
	}
	// 两项都比完再下结论，不让比较的时间透露哪一项不对。
	okUser := subtle.ConstantTimeCompare(user, []byte(username))
	okPass := subtle.ConstantTimeCompare(pass, []byte(password))
	if okUser&okPass != 1 {
		c.Write([]byte{1, 1})
		return errors.New("用户名或密码不对")
	}
	_, err := c.Write([]byte{1, 0})
	return err
}
