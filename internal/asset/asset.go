// Package asset 负责 Bitwarden 条目和 SSH 资产模型之间的互转。
// 字段约定见 docs/接口与协议.md 第 2 节。
package asset

import (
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
)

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

// FromItem 把条目转成资产。不是资产的条目（不是 Login、第一条地址不是 ssh://、
// 无法读取）返回 false。
func FromItem(it vault.Item) (Asset, bool) {
	if it.Type != vault.CipherLogin || it.Unreadable != "" || len(it.URIs) == 0 {
		return Asset{}, false
	}
	host, port, ok := ParseURI(it.URIs[0])
	if !ok {
		return Asset{}, false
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
	a.HasPassword = a.Password != ""
	a.HasPrivateKey = strings.TrimSpace(a.PrivateKey) != ""
	a.HasPassphrase = a.Passphrase != ""
	return a, true
}

// Validate 检查资产的必填项和取值范围。
func (a Asset) Validate() error {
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
	return nil
}

// Apply 把资产写进条目，只动 WebSSH 管理的字段。条目里其余的地址和自定义字段保留。
func (a Asset) Apply(it *vault.Item) {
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
}

func setOrRemove(it *vault.Item, name, value string, typ int) {
	if value == "" {
		it.RemoveField(name)
		return
	}
	it.SetField(name, value, typ)
}
