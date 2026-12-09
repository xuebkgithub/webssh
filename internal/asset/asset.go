// Package asset 负责 Bitwarden 条目和 SSH 资产模型之间的互转。
// 字段约定见 docs/接口与协议.md 第 2 节。
package asset

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/xuebkgithub/webssh/internal/vault"
)

// 自定义字段名，区分大小写。
const (
	FieldPrivateKey = "private_key"
	FieldPassphrase = "passphrase"
	FieldHostKey    = "host_key"
	FieldExitNode   = "exit_node"
	FieldRoute      = "route"
	// 下面三个只有端口转发资产使用，见 docs/端口转发与保险库中转方案.md 第 4 节。
	FieldListenPort = "listen_port"
	FieldWeb        = "web"
	FieldListen     = "listen"
)

// 资产的种类。空串是 SSH 主机，其余三种是端口转发。
const (
	KindSSH    = ""
	KindTCP    = "tcp"
	KindUDP    = "udp"
	KindSOCKS5 = "socks5"
)

// socksHost 是 SOCKS5 转发的 URI 里固定的主机名：它没有固定的目标。
const socksHost = "exit"

// ListenNode 是一个监听节点上的设置。
type ListenNode struct {
	Auto bool `json:"auto"`           // 保险库解锁后在这个节点上自动启动
	Port int  `json:"port,omitempty"` // 这个节点上用的端口，0 表示用资产的默认值
	LAN  bool `json:"lan,omitempty"`  // 绑 0.0.0.0 而不是 127.0.0.1
}

// 路由取值。
const (
	RouteAuto   = "auto"
	RouteDirect = "direct"
	RouteRelay  = "relay"
)

// Asset 是一台主机。密码、私钥和口令只在 Agent 进程内使用，不会序列化给浏览器。
type Asset struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	FolderID string `json:"folderId"`
	Notes    string `json:"notes"`
	HostKey  string `json:"hostKey"`
	ExitNode string `json:"exitNode"`
	Route    string `json:"route"`

	// Kind 不为空时这是一条端口转发：Host、Port 是出口节点网络里的目标（SOCKS5 没有），
	// ExitNode 必填，Username、Password 只有 SOCKS5 用（客户端认证）。
	Kind       string                `json:"kind"`
	ListenPort int                   `json:"listenPort"`
	Web        string                `json:"web"`
	Listen     map[string]ListenNode `json:"listen,omitempty"`

	// Commands 是启动命令，只有 SSH 资产有：新建终端会话后依次写入终端。
	Commands []Command `json:"commands,omitempty"`

	Password   string `json:"-"`
	PrivateKey string `json:"-"`
	Passphrase string `json:"-"`

	HasPassword   bool `json:"hasPassword"`
	HasPrivateKey bool `json:"hasPrivateKey"`
	HasPassphrase bool `json:"hasPassphrase"`
}

// Addr 返回可拨号的 host:port。
func (a Asset) Addr() string {
	return net.JoinHostPort(a.Host, strconv.Itoa(a.Port))
}

// IsForward 报告这条资产是不是端口转发。
func (a Asset) IsForward() bool { return a.Kind != KindSSH }

// DefaultListenPort 返回没有按节点改写时本机监听的端口。
func (a Asset) DefaultListenPort() int {
	switch {
	case a.ListenPort > 0:
		return a.ListenPort
	case a.Kind == KindSOCKS5:
		return 1080
	case a.Port >= 1024:
		return a.Port
	}
	return a.Port + 10000
}

// parseForwardURI 解析 tcp://host:port、udp://host:port 和 socks5://exit。
func parseForwardURI(raw string) (kind, host string, port int, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return "", "", 0, false
	}
	switch u.Scheme {
	case KindSOCKS5:
		return KindSOCKS5, "", 0, true
	case KindTCP, KindUDP:
		n, err := strconv.Atoi(u.Port())
		if err != nil || n < 1 || n > 65535 {
			return "", "", 0, false
		}
		return u.Scheme, u.Hostname(), n, true
	}
	return "", "", 0, false
}

func formatForwardURI(kind, host string, port int) string {
	if kind == KindSOCKS5 {
		return KindSOCKS5 + "://" + socksHost
	}
	return kind + "://" + net.JoinHostPort(host, strconv.Itoa(port))
}

// ParseURI 解析 ssh://host:port，端口缺省 22。
func ParseURI(raw string) (host string, port int, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "ssh" || u.Hostname() == "" {
		return "", 0, false
	}
	port = 22
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", 0, false
		}
		port = n
	}
	return u.Hostname(), port, true
}

// FormatURI 生成 ssh://host:port。
func FormatURI(host string, port int) string {
	return "ssh://" + net.JoinHostPort(host, strconv.Itoa(port))
}

// FromItem 把条目转成资产。不是资产的条目（不是 Login、第一条地址不是 ssh:// 也不是
// 转发的那三种、无法读取）返回 false。
func FromItem(it vault.Item) (Asset, bool) {
	if it.Type != vault.CipherLogin || it.Unreadable != "" || len(it.URIs) == 0 {
		return Asset{}, false
	}
	host, port, ok := ParseURI(it.URIs[0])
	if !ok {
		return forwardFromItem(it)
	}
	a := Asset{
		ID: it.ID, Name: it.Name, Host: host, Port: port, Username: it.Username,
		FolderID: it.FolderID, Notes: it.Notes, Password: it.Password, Route: RouteAuto,
	}
	a.PrivateKey, _ = it.Field(FieldPrivateKey)
	a.Passphrase, _ = it.Field(FieldPassphrase)
	a.HostKey, _ = it.Field(FieldHostKey)
	a.ExitNode, _ = it.Field(FieldExitNode)
	if r, _ := it.Field(FieldRoute); r == RouteDirect || r == RouteRelay {
		a.Route = r
	}
	a.HostKey = strings.TrimSpace(a.HostKey)
	a.ExitNode = strings.TrimSpace(a.ExitNode)
	a.Commands = commandsFromItem(it)
	a.HasPassword = a.Password != ""
	a.HasPrivateKey = strings.TrimSpace(a.PrivateKey) != ""
	a.HasPassphrase = a.Passphrase != ""
	return a, true
}

func forwardFromItem(it vault.Item) (Asset, bool) {
	kind, host, port, ok := parseForwardURI(it.URIs[0])
	if !ok {
		return Asset{}, false
	}
	a := Asset{
		ID: it.ID, Name: it.Name, Kind: kind, Host: host, Port: port, Username: it.Username,
		FolderID: it.FolderID, Notes: it.Notes, Password: it.Password,
	}
	a.ExitNode, _ = it.Field(FieldExitNode)
	a.ExitNode = strings.TrimSpace(a.ExitNode)
	if p, _ := it.Field(FieldListenPort); p != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil && n >= 1 && n <= 65535 {
			a.ListenPort = n
		}
	}
	if w, _ := it.Field(FieldWeb); kind == KindTCP && (w == "http" || w == "https") {
		a.Web = w
	}
	if l, _ := it.Field(FieldListen); l != "" {
		// 解析不了就当没有选监听节点，不让一条写坏的字段挡住整条资产。
		json.Unmarshal([]byte(l), &a.Listen)
	}
	a.HasPassword = a.Password != ""
	return a, true
}

func (a Asset) validateForward() error {
	switch {
	case strings.TrimSpace(a.Name) == "":
		return errors.New("名称不能为空")
	case a.Kind != KindTCP && a.Kind != KindUDP && a.Kind != KindSOCKS5:
		return fmt.Errorf("资产类型无效: %q", a.Kind)
	case a.Kind != KindSOCKS5 && (strings.TrimSpace(a.Host) == "" || strings.ContainsAny(a.Host, " /@")):
		return errors.New("目标地址无效")
	case a.Kind != KindSOCKS5 && (a.Port < 1 || a.Port > 65535):
		return errors.New("目标端口应在 1 到 65535 之间")
	case strings.TrimSpace(a.ExitNode) == "":
		return errors.New("端口转发必须选择出口节点")
	case a.ListenPort < 0 || a.ListenPort > 65535:
		return errors.New("本机端口应在 1 到 65535 之间")
	case a.Web != "" && (a.Kind != KindTCP || (a.Web != "http" && a.Web != "https")):
		return errors.New("只有 TCP 转发可以标成网页，取值是 http 或 https")
	case a.Kind == KindSOCKS5 && (a.Username == "") != (a.Password == ""):
		return errors.New("SOCKS5 的用户名和密码要么都填，要么都不填")
	}
	for id, n := range a.Listen {
		switch {
		case strings.TrimSpace(id) == "":
			return errors.New("监听节点无效")
		case n.Port < 0 || n.Port > 65535:
			return errors.New("监听节点的端口应在 1 到 65535 之间")
		case n.LAN && a.Kind == KindSOCKS5 && a.Password == "":
			return errors.New("SOCKS5 转发要先设置用户名和密码，才能允许局域网设备连接")
		}
	}
	return nil
}

func (a Asset) applyForward(it *vault.Item) {
	it.Type = vault.CipherLogin
	it.Name = strings.TrimSpace(a.Name)
	it.Username = strings.TrimSpace(a.Username)
	it.Password = a.Password
	it.FolderID = a.FolderID
	it.Notes = a.Notes
	uri := formatForwardURI(a.Kind, strings.TrimSpace(a.Host), a.Port)
	if len(it.URIs) == 0 {
		it.URIs = []string{uri}
	} else {
		it.URIs[0] = uri
	}
	setOrRemove(it, FieldExitNode, a.ExitNode, vault.FieldText)
	port := ""
	if a.ListenPort > 0 {
		port = strconv.Itoa(a.ListenPort)
	}
	setOrRemove(it, FieldListenPort, port, vault.FieldText)
	setOrRemove(it, FieldWeb, a.Web, vault.FieldText)
	listen := ""
	if len(a.Listen) > 0 {
		b, _ := json.Marshal(a.Listen)
		listen = string(b)
	}
	setOrRemove(it, FieldListen, listen, vault.FieldText)
}

// Validate 检查资产的必填项和取值范围。
func (a Asset) Validate() error {
	if a.IsForward() {
		return a.validateForward()
	}
	switch {
	case strings.TrimSpace(a.Name) == "":
		return errors.New("名称不能为空")
	case strings.TrimSpace(a.Host) == "" || strings.ContainsAny(a.Host, " /@"):
		return errors.New("主机地址无效")
	case a.Port < 1 || a.Port > 65535:
		return errors.New("端口应在 1 到 65535 之间")
	case strings.TrimSpace(a.Username) == "":
		return errors.New("用户名不能为空")
	case a.Route != RouteAuto && a.Route != RouteDirect && a.Route != RouteRelay:
		return fmt.Errorf("路由取值无效: %q", a.Route)
	}
	return ValidateCommands(a.Commands)
}

// Apply 把资产写进条目，只动 WebSSH 管理的字段。条目里其余的地址和自定义字段保留。
func (a Asset) Apply(it *vault.Item) {
	if a.IsForward() {
		a.applyForward(it)
		return
	}
	it.Type = vault.CipherLogin
	it.Name = strings.TrimSpace(a.Name)
	it.Username = strings.TrimSpace(a.Username)
	it.Password = a.Password
	it.FolderID = a.FolderID
	it.Notes = a.Notes
	uri := FormatURI(strings.TrimSpace(a.Host), a.Port)
	if len(it.URIs) == 0 {
		it.URIs = []string{uri}
	} else {
		it.URIs[0] = uri
	}
	setOrRemove(it, FieldPrivateKey, a.PrivateKey, vault.FieldHidden)
	setOrRemove(it, FieldPassphrase, a.Passphrase, vault.FieldHidden)
	setOrRemove(it, FieldHostKey, a.HostKey, vault.FieldText)
	setOrRemove(it, FieldExitNode, a.ExitNode, vault.FieldText)
	it.SetField(FieldRoute, a.Route, vault.FieldText)
	applyCommands(it, a.Commands)
}

func setOrRemove(it *vault.Item, name, value string, typ int) {
	if value == "" {
		it.RemoveField(name)
		return
	}
	it.SetField(name, value, typ)
}
