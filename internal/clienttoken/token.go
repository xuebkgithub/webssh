// Package clienttoken 编解码远程客户端的加入令牌。Agent 和客户端共用，只依赖标准库。
package clienttoken

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

const prefix = "wsc1."

// Token 是令牌的内容。Secret、RelayToken 是秘密，不得写日志。
type Token struct {
	Client       string            `json:"c"`
	Secret       string            `json:"k"`
	HostFP       string            `json:"h"`
	Gate         string            `json:"g,omitempty"`
	RelayURL     string            `json:"r,omitempty"`
	RelayPin     string            `json:"rp,omitempty"`
	RelayHeaders map[string]string `json:"rh,omitempty"`
	RelayToken   string            `json:"rt,omitempty"`
	RelayTokenID string            `json:"ri,omitempty"`
}

// Encode 返回 "wsc1." + base64url(JSON)。
func Encode(t Token) string {
	b, _ := json.Marshal(t)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// Decode 解析令牌。错误信息不含令牌原文。
func Decode(s string) (Token, error) {
	var t Token
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, prefix) {
		return t, errors.New("客户端令牌格式不对：缺少 wsc1 前缀")
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s[len(prefix):], "="))
	if err != nil {
		return Token{}, errors.New("客户端令牌格式不对：编码错误")
	}
	if err := json.Unmarshal(b, &t); err != nil {
		return Token{}, errors.New("客户端令牌格式不对：内容错误")
	}
	if t.Client == "" || t.Secret == "" || t.HostFP == "" {
		return Token{}, errors.New("客户端令牌不完整")
	}
	return t, nil
}
