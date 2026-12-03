// Package sshtest 提供测试用的进程内 SSH 服务器。
package sshtest

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
)

// Server 是进程内的 SSH 服务器：接受固定的密码和公钥，shell 把收到的每一行
// 加上 "echo:" 回显，窗口变化时输出 "size:列x行"。
type Server struct {
	Addr         string
	HostKey      ssh.Signer
	AuthAttempts atomic.Int32
}

// NewKey 生成一把 Ed25519 密钥。
func NewKey(t *testing.T) (ssh.Signer, ed25519.PrivateKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer, priv
}

// Start 启动测试服务器，测试结束时自动关闭。
func Start(t *testing.T, password string, authorized ssh.PublicKey) *Server {
	t.Helper()
	hostKey, _ := NewKey(t)
	s := &Server{HostKey: hostKey}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
			s.AuthAttempts.Add(1)
			if password != "" && string(p) == password {
				return nil, nil
			}
			return nil, errors.New("denied")
		},
		// 不发提示直接拒绝，模拟配了 PAM 的 OpenSSH 对错误账号的反应。
		KeyboardInteractiveCallback: func(ssh.ConnMetadata, ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
			return nil, errors.New("denied")
		},
		PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			s.AuthAttempts.Add(1)
			if authorized != nil && string(k.Marshal()) == string(authorized.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("denied")
		},
	}
	cfg.AddHostKey(hostKey)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s.Addr = ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c, cfg)
		}
	}()
	return s
}

func serve(c net.Conn, cfg *ssh.ServerConfig) {
	conn, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		c.Close()
		return
	}
	defer conn.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			nc.Reject(ssh.UnknownChannelType, "no")
			continue
		}
		ch, creqs, _ := nc.Accept()
		go func() {
			for r := range creqs {
				switch r.Type {
				case "pty-req":
					r.Reply(true, nil)
				case "window-change":
					cols := binary.BigEndian.Uint32(r.Payload[0:4])
					rows := binary.BigEndian.Uint32(r.Payload[4:8])
					fmt.Fprintf(ch, "size:%dx%d\n", cols, rows)
				case "shell":
					r.Reply(true, nil)
					go func() {
						sc := bufio.NewScanner(ch)
						for sc.Scan() {
							line := sc.Text()
							if line == "exit" {
								ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{7}))
								ch.Close()
								return
							}
							fmt.Fprintf(ch, "echo:%s\n", line)
						}
					}()
				default:
					if r.WantReply {
						r.Reply(false, nil)
					}
				}
			}
		}()
	}
}
