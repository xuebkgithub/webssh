// Package sshx 封装到目标主机的 SSH 连接：主机公钥校验、密码与私钥认证、
// 交互式终端。凭据只来自调用方（保险库），不读取本机 ~/.ssh。
package sshx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

var (
	// ErrAuthFailed 表示密码或私钥被目标主机拒绝。调用方不应换路径重试。
	ErrAuthFailed = errors.New("sshx: 认证失败")
	// ErrDialTimeout 表示连接目标地址超时。
	ErrDialTimeout = errors.New("sshx: 连接超时")
	// ErrUnreachable 表示目标地址连不上（拒绝连接、无路由等）。
	ErrUnreachable = errors.New("sshx: 网络不可达")
	// ErrNoCredential 表示资产既没有密码也没有私钥。
	ErrNoCredential = errors.New("sshx: 资产没有可用的密码或私钥")
	// ErrHandshake 表示 SSH 握手没有完成（对方中途断开、不是 SSH 服务等），此时没有发送凭据。
	ErrHandshake = errors.New("sshx: 握手失败")
	// ErrBadPrivateKey 表示私钥解析失败或口令不对。
	ErrBadPrivateKey = errors.New("sshx: 私钥无法解析或口令不正确")
)

// HostKeyError 表示主机公钥校验没有通过。发生在发送任何凭据之前。
type HostKeyError struct {
	// Mismatch 为 true 表示与已信任的公钥不一致；false 表示还没有信任过这台主机。
	Mismatch    bool
	Key         string // "算法 公钥base64"，与 known_hosts 的后两列相同
	Fingerprint string // SHA256:...
}

func (e *HostKeyError) Error() string {
	if e.Mismatch {
		return "sshx: 主机公钥与已信任的不一致（" + e.Fingerprint + "）"
	}
	return "sshx: 尚未信任的主机公钥（" + e.Fingerprint + "）"
}

// Target 是一次连接需要的全部信息。
type Target struct {
	User       string
	Password   string
	PrivateKey string
	Passphrase string
	// KnownHostKey 是已信任的主机公钥（"算法 公钥base64"）。为空表示首次连接。
	KnownHostKey string
	// AcceptFingerprint 是用户刚确认过的指纹。只在 KnownHostKey 为空时使用：
	// 握手时主机给出的公钥指纹与它一致才继续。
	AcceptFingerprint string
}

// FormatHostKey 把公钥写成 "算法 公钥base64"。
func FormatHostKey(k ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

// algorithmsFor 返回某种主机公钥类型对应的签名算法，用来让主机出示我们信任的那一把。
func algorithmsFor(keyType string) []string {
	switch keyType {
	case ssh.KeyAlgoRSA:
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	default:
		return []string{keyType}
	}
}

// DialTCP 直连目标地址，并把失败归类为超时或不可达。
func DialTCP(ctx context.Context, addr string, timeout time.Duration) (net.Conn, error) {
	d := net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() || errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w: %s", ErrDialTimeout, addr)
		}
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	return conn, nil
}

// Connect 在已建立的连接上完成 SSH 握手和认证。返回主机实际出示的公钥。
// 主机公钥不被信任时返回 *HostKeyError，此时没有发送任何凭据。
// 出错时 conn 会被关闭。
func Connect(ctx context.Context, conn net.Conn, addr string, t Target) (*ssh.Client, string, error) {
	var auth []ssh.AuthMethod
	if strings.TrimSpace(t.PrivateKey) != "" {
		signer, err := parseKey(t.PrivateKey, t.Passphrase)
		if err != nil {
			conn.Close()
			return nil, "", err
		}
		auth = append(auth, ssh.PublicKeys(signer))
	}
	if t.Password != "" {
		auth = append(auth, ssh.Password(t.Password))
		// 不少主机把密码登录实现成键盘交互，只回答不回显的那一个提示。
		auth = append(auth, ssh.KeyboardInteractive(func(_, _ string, questions []string, echos []bool) ([]string, error) {
			answers := make([]string, len(questions))
			for i := range questions {
				if !echos[i] {
					answers[i] = t.Password
				}
			}
			return answers, nil
		}))
	}
	if len(auth) == 0 {
		conn.Close()
		return nil, "", ErrNoCredential
	}

	var presented string
	var hkErr *HostKeyError
	cfg := &ssh.ClientConfig{
		User:    t.User,
		Auth:    auth,
		Timeout: 15 * time.Second,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			presented = FormatHostKey(key)
			fp := ssh.FingerprintSHA256(key)
			if t.KnownHostKey != "" {
				if presented == normalizeHostKey(t.KnownHostKey) {
					return nil
				}
				hkErr = &HostKeyError{Mismatch: true, Key: presented, Fingerprint: fp}
				return hkErr
			}
			if t.AcceptFingerprint != "" && t.AcceptFingerprint == fp {
				return nil
			}
			hkErr = &HostKeyError{Key: presented, Fingerprint: fp}
			return hkErr
		},
	}
	if t.KnownHostKey != "" {
		if keyType, _, ok := strings.Cut(normalizeHostKey(t.KnownHostKey), " "); ok {
			cfg.HostKeyAlgorithms = algorithmsFor(keyType)
		}
	} else {
		// 首次连接优先要 Ed25519 的公钥，之后一直信任这一把。
		cfg.HostKeyAlgorithms = []string{
			ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521,
			ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA,
		}
	}

	// 握手没有 context 版本，用截止时间和取消时关闭连接来中断。
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	stop()
	if err != nil {
		conn.Close()
		if hkErr != nil {
			return nil, presented, hkErr
		}
		if ctx.Err() != nil {
			return nil, presented, ctx.Err()
		}
		msg := err.Error()
		switch {
		case strings.Contains(msg, "unable to authenticate"),
			// 主机不发任何提示就直接拒绝键盘交互认证（OpenSSH 配 PAM 时常见）。SSH 库把它
			// 当成协议错误；键盘交互排在最后，走到这里说明前面的方式都已被拒绝。
			strings.Contains(msg, "unexpected message type 51 (expected 60)"):
			return nil, presented, ErrAuthFailed
		case strings.Contains(msg, "no common algorithm for host key"):
			// 主机不再提供我们信任的那种公钥，按公钥不一致处理。
			return nil, presented, &HostKeyError{Mismatch: true, Fingerprint: "主机没有出示已信任类型的公钥"}
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, presented, fmt.Errorf("%w: SSH 握手", ErrDialTimeout)
		}
		return nil, presented, fmt.Errorf("%w: %v", ErrHandshake, err)
	}
	conn.SetDeadline(time.Time{})
	return ssh.NewClient(c, chans, reqs), presented, nil
}

func normalizeHostKey(s string) string {
	f := strings.Fields(s)
	if len(f) >= 2 {
		return f[0] + " " + f[1]
	}
	return strings.TrimSpace(s)
}

func parseKey(pemText, passphrase string) (ssh.Signer, error) {
	pemBytes := []byte(strings.TrimSpace(pemText) + "\n")
	signer, err := ssh.ParsePrivateKey(pemBytes)
	if err == nil {
		return signer, nil
	}
	var missing *ssh.PassphraseMissingError
	if errors.As(err, &missing) {
		if passphrase == "" {
			return nil, fmt.Errorf("%w: 私钥有口令但没有填写", ErrBadPrivateKey)
		}
		signer, err = ssh.ParsePrivateKeyWithPassphrase(pemBytes, []byte(passphrase))
		if err == nil {
			return signer, nil
		}
	}
	return nil, ErrBadPrivateKey
}

// Shell 是一个带伪终端的交互式会话。
type Shell struct {
	client  *ssh.Client
	session *ssh.Session
	Stdin   io.WriteCloser
	Stdout  io.Reader
	done    chan struct{}
	once    sync.Once
	rtt     atomic.Int64 // 最近一次保活的往返时间，纳秒
}

// Read 读取终端输出。
func (s *Shell) Read(p []byte) (int, error) { return s.Stdout.Read(p) }

// Write 写入键盘输入。
func (s *Shell) Write(p []byte) (int, error) { return s.Stdin.Write(p) }

// StartShell 申请伪终端并启动登录 shell，同时开始保活。
func StartShell(client *ssh.Client, cols, rows int) (*Shell, error) {
	sess, err := client.NewSession()
	if err != nil {
		return nil, err
	}
	modes := ssh.TerminalModes{ssh.ECHO: 1, ssh.TTY_OP_ISPEED: 115200, ssh.TTY_OP_OSPEED: 115200}
	if err := sess.RequestPty("xterm-256color", rows, cols, modes); err != nil {
		sess.Close()
		return nil, err
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		sess.Close()
		return nil, err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		sess.Close()
		return nil, err
	}
	if err := sess.Shell(); err != nil {
		sess.Close()
		return nil, err
	}
	s := &Shell{client: client, session: sess, Stdin: stdin, Stdout: stdout, done: make(chan struct{})}
	go s.keepalive()
	return s, nil
}

// KeepaliveInterval 是保活的间隔。每次保活顺带量一次往返时间，界面上的延迟就是它，
// 所以比单纯为了探活要密一些。
var KeepaliveInterval = 10 * time.Second

func (s *Shell) keepalive() {
	// 刚连上就量一次，界面不用等一个间隔才有延迟可看。
	t := time.NewTimer(time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			sent := time.Now()
			if _, _, err := s.client.SendRequest("keepalive@openssh.com", true, nil); err != nil {
				s.client.Close()
				return
			}
			s.rtt.Store(int64(time.Since(sent)))
			t.Reset(KeepaliveInterval)
		}
	}
}

// RTT 返回最近一次保活请求的往返时间：从这里到目标主机，含途经的出口节点。
// 还没有量过时为 0。
func (s *Shell) RTT() time.Duration { return time.Duration(s.rtt.Load()) }

// Resize 通知远端窗口尺寸变化。
func (s *Shell) Resize(cols, rows int) error {
	return s.session.WindowChange(rows, cols)
}

// Wait 等远端进程结束，返回退出码。连接中断时返回 -1 和错误。
func (s *Shell) Wait() (int, error) {
	err := s.session.Wait()
	if err == nil {
		return 0, nil
	}
	var ee *ssh.ExitError
	if errors.As(err, &ee) {
		return ee.ExitStatus(), nil
	}
	var missing *ssh.ExitMissingError
	if errors.As(err, &missing) {
		return -1, errors.New("连接中断")
	}
	return -1, err
}

// Close 关闭会话和底层连接。
func (s *Shell) Close() {
	s.once.Do(func() { close(s.done) })
	s.session.Close()
	s.client.Close()
}
