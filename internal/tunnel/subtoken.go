package tunnel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// 子令牌：账号的 Agent 向 Relay 申请发给远程客户端的受限令牌。接口见 Relay 的
// POST /v1/subtokens 和 DELETE /v1/subtokens/{id}。

var (
	// ErrSubtokenExpired 表示子令牌已过期（Relay 回 SUBTOKEN_EXPIRED），要重新向 Agent 取。
	ErrSubtokenExpired = errors.New("tunnel: Relay 子令牌已过期")
	// ErrSubtokenForbidden 表示子令牌无权做这件事（Relay 回 SUBTOKEN_FORBIDDEN）。
	ErrSubtokenForbidden = errors.New("tunnel: Relay 子令牌无权这样做")
	// ErrSubtokenUnsupported 表示 Relay 版本太旧，没有子令牌接口。
	ErrSubtokenUnsupported = errors.New("tunnel: 这个 Relay 的版本不支持子令牌，请先升级 Relay")
)

// SubtokenGrant 是 Relay 签发（或轮换）的一枚子令牌。Token 是明文，只在签发时出现一次。
type SubtokenGrant struct {
	ID      string    `json:"id"`
	Token   string    `json:"token"`
	Expires time.Time `json:"expires"`
}

// subtokenRequest 向 Relay 发一个子令牌接口的请求，返回状态码和响应体。
func subtokenRequest(ctx context.Context, c RelayConfig, method, path string, body any) (*http.Response, []byte, error) {
	if !c.Configured() {
		return nil, nil, ErrNotConfigured
	}
	u, err := c.AdminURL(path, "", "")
	if err != nil {
		return nil, nil, err
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: 地址无效", ErrRelayUnavailable)
	}
	req.Header = c.header("")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTPClient().Do(req)
	if err != nil {
		if ce := certError(err); ce != nil {
			return nil, nil, ce
		}
		return nil, nil, fmt.Errorf("%w: %v", ErrRelayUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp, raw, nil
}

// failure 把非成功的响应转成错误（沿用 relayError 的映射）。
func failure(resp *http.Response, raw []byte) error {
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return relayError(resp, nil)
}

func errorCode(raw []byte) string {
	var b struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(raw, &b)
	return b.Code
}

// CreateSubtoken 向 Relay 申请一枚绑定到 node 的子令牌。connect 是它可以连接的节点（可空），
// ttl 不超过 30 天。c 里的令牌必须是账号自己的令牌，子令牌不能再签发子令牌。
func CreateSubtoken(ctx context.Context, c RelayConfig, node string, connect []string, ttl time.Duration, label string) (SubtokenGrant, error) {
	if connect == nil {
		connect = []string{}
	}
	resp, raw, err := subtokenRequest(ctx, c, http.MethodPost, "/v1/subtokens", map[string]any{
		"node": node, "connect": connect, "ttlSeconds": int64(ttl / time.Second), "label": label,
	})
	if err != nil {
		return SubtokenGrant{}, err
	}
	if resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK {
		var g SubtokenGrant
		if json.Unmarshal(raw, &g) != nil || g.ID == "" || g.Token == "" {
			return SubtokenGrant{}, fmt.Errorf("%w: 响应无法解析", ErrRelayUnavailable)
		}
		return g, nil
	}
	if resp.StatusCode == http.StatusNotFound && errorCode(raw) != "NOT_FOUND" {
		return SubtokenGrant{}, ErrSubtokenUnsupported
	}
	return SubtokenGrant{}, failure(resp, raw)
}

// DeleteSubtoken 让 Relay 删除一枚子令牌并断开它的连接。令牌已不存在（404）视为成功。
func DeleteSubtoken(ctx context.Context, c RelayConfig, id string) error {
	resp, raw, err := subtokenRequest(ctx, c, http.MethodDelete, "/v1/subtokens/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK, http.StatusNotFound:
		return nil
	}
	return failure(resp, raw)
}

// RelayDial 经 Relay 拨一条到出口节点的数据连接，即 RelayTransport 的单次形式。
func RelayDial(ctx context.Context, c RelayConfig, nodeID string) (net.Conn, error) {
	ws, err := dialWS(ctx, c, "/v1/connect", url.Values{"node": {nodeID}}, "")
	if err != nil {
		return nil, err
	}
	return wsNetConn(ws), nil
}
