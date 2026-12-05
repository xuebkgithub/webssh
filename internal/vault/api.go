package vault

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"
)

var (
	// ErrInvalidCredentials 表示服务器拒绝了账号或主密码。
	ErrInvalidCredentials = errors.New("vault: 账号或主密码不正确")
	// ErrTwoFactorRequired 表示账号开启了两步验证，需要提供验证码。
	ErrTwoFactorRequired = errors.New("vault: 需要两步验证码")
	// ErrConflict 表示条目在服务器上已被改动，本地副本过期。
	ErrConflict = errors.New("vault: 条目已在别处被修改，请重新同步")
	// ErrRateLimited 表示服务器限制了登录频率，稍后再试。
	ErrRateLimited = errors.New("vault: 登录过于频繁，请稍后再试")
	// ErrNotLoggedIn 表示还没有访问令牌。
	ErrNotLoggedIn = errors.New("vault: 尚未登录")
)

// APIError 是服务器返回的非 2xx 响应。Message 可以展示给用户，不含凭据。
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("vault: 服务器返回 %d: %s", e.Status, e.Message)
}

// clientVersion 是向服务器声明的客户端版本。Vaultwarden 用它判断是否返回
// 较新的数据格式，过低会被隐藏部分条目类型。
const clientVersion = "2026.6.0"

// Client 是 Bitwarden 接口的 HTTP 客户端，只实现 WebSSH 用到的那几个接口。
type Client struct {
	BaseURL    string
	HTTP       *http.Client
	DeviceID   string
	DeviceName string
	UserAgent  string
	// Tuning 返回当前的超时和重试参数，每次请求时读取；为空用默认值。
	Tuning func() Tuning

	dialer *dialer
	route  *router
	// refreshing 保证同一时刻只有一个续期请求。用通道而不是互斥量，等的人可以按自己的期限放弃。
	refreshing chan struct{}

	mu           sync.Mutex
	accessToken  string
	refreshToken string
	expiresAt    time.Time
	gen          int // 每次 Logout 加一，让迟到的登录响应作废
}

func (c *Client) tuning() Tuning {
	if c.Tuning != nil {
		return c.Tuning().withDefaults()
	}
	return DefaultTuning
}

// NewClient 创建客户端。deviceID 是本机固定的 UUID。
func NewClient(baseURL, deviceID, deviceName string) *Client {
	c := &Client{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		DeviceID:   deviceID,
		DeviceName: deviceName,
		UserAgent:  "webssh-agent",
		refreshing: make(chan struct{}, 1),
	}
	// 没有总超时：每次请求按 Tuning().Request 单独计时，见 do。
	tr, d := newTransport(func() time.Duration { return c.tuning().Connect })
	c.dialer = d
	c.route = newRouter(c, tr)
	c.HTTP = &http.Client{Transport: c.route}
	return c
}

// do 发出请求并读完响应体，整个过程受 Tuning().Request 限制。
func (c *Client) do(req *http.Request, limit int64) (status int, body []byte, err error) {
	ctx, cancel := context.WithTimeout(req.Context(), c.tuning().Request)
	defer cancel()
	resp, err := c.HTTP.Do(req.WithContext(ctx))
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return 0, nil, &BodyError{Got: int64(len(body)), Err: err}
	}
	return resp.StatusCode, body, nil
}

func deviceType() string {
	switch runtime.GOOS {
	case "windows":
		return "6"
	case "darwin":
		return "7"
	default:
		return "8"
	}
}

func (c *Client) setCommonHeaders(req *http.Request) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Device-Type", deviceType())
	req.Header.Set("Bitwarden-Client-Name", "desktop")
	req.Header.Set("Bitwarden-Client-Version", clientVersion)
}

// Prelogin 取账号的 KDF 类型和参数。
func (c *Client) Prelogin(ctx context.Context, email string) (KDFParams, error) {
	body, _ := json.Marshal(map[string]string{"email": email})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/identity/accounts/prelogin", bytes.NewReader(body))
	if err != nil {
		return KDFParams{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.setCommonHeaders(req)
	var out struct {
		Kdf            KDFType `json:"kdf"`
		KdfIterations  int     `json:"kdfIterations"`
		KdfMemory      *int    `json:"kdfMemory"`
		KdfParallelism *int    `json:"kdfParallelism"`
	}
	if err := c.send(req, &out); err != nil {
		return KDFParams{}, err
	}
	p := KDFParams{Type: out.Kdf, Iterations: out.KdfIterations}
	if out.KdfMemory != nil {
		p.Memory = *out.KdfMemory
	}
	if out.KdfParallelism != nil {
		p.Parallelism = *out.KdfParallelism
	}
	return p, p.Validate()
}

// TokenResponse 是登录成功的响应。
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	// Key 是用主密钥保护的用户密钥（加密串）。
	Key string `json:"Key"`
}

// Login 用主密码哈希登录。totp 为空表示不带两步验证码。
func (c *Client) Login(ctx context.Context, email, passwordHash, totp string) (*TokenResponse, error) {
	form := url.Values{
		"grant_type":       {"password"},
		"username":         {email},
		"password":         {passwordHash},
		"scope":            {"api offline_access"},
		"client_id":        {"desktop"},
		"deviceType":       {deviceType()},
		"deviceIdentifier": {c.DeviceID},
		"deviceName":       {c.DeviceName},
	}
	if totp != "" {
		form.Set("twoFactorProvider", "0")
		form.Set("twoFactorToken", totp)
		form.Set("twoFactorRemember", "0")
	}
	tok, err := c.token(ctx, form, email)
	if err != nil {
		return nil, err
	}
	if tok.Key == "" {
		return nil, errors.New("vault: 登录响应里没有用户密钥")
	}
	return tok, nil
}

// refresh 用刷新令牌换新的访问令牌。stale 是调用方手里那个不能用了的令牌：
// 等到自己时如果令牌已经被别人换过，就不再发请求。
func (c *Client) refresh(ctx context.Context, stale string) (string, error) {
	select {
	case c.refreshing <- struct{}{}:
		defer func() { <-c.refreshing }()
	case <-ctx.Done():
		// 等别人续期等到了自己的期限：和连不上是一回事。
		return "", &url.Error{Op: "Post", URL: c.BaseURL + "/identity/connect/token", Err: ctx.Err()}
	}
	c.mu.Lock()
	tok, rt, fresh := c.accessToken, c.refreshToken, time.Until(c.expiresAt) >= 60*time.Second
	c.mu.Unlock()
	if tok == "" || rt == "" {
		return "", ErrNotLoggedIn
	}
	if tok != stale && fresh {
		return tok, nil
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rt},
		"client_id":     {"desktop"},
	}
	res, err := c.token(ctx, form, "")
	if err != nil {
		return "", err
	}
	return res.AccessToken, nil
}

// token 请求令牌并记下结果。请求期间不持有 c.mu，慢的时候不堵别的请求。
func (c *Client) token(ctx context.Context, form url.Values, email string) (*TokenResponse, error) {
	c.mu.Lock()
	gen := c.gen
	c.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/identity/connect/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	if email != "" {
		req.Header.Set("Auth-Email", base64.RawURLEncoding.EncodeToString([]byte(email)))
	}
	c.setCommonHeaders(req)
	status, raw, err := c.do(req, 4<<20)
	if err != nil {
		return nil, err
	}
	if status/100 != 2 {
		var e struct {
			Error             string          `json:"error"`
			ErrorDescription  string          `json:"error_description"`
			TwoFactorProvider json.RawMessage `json:"TwoFactorProviders"`
			ErrorModel        struct {
				Message string `json:"Message"`
			} `json:"ErrorModel"`
		}
		_ = json.Unmarshal(raw, &e)
		if status == http.StatusTooManyRequests {
			return nil, ErrRateLimited
		}
		if len(e.TwoFactorProvider) > 0 && string(e.TwoFactorProvider) != "null" {
			return nil, ErrTwoFactorRequired
		}
		msg := e.ErrorModel.Message
		if msg == "" {
			msg = e.ErrorDescription
		}
		// Vaultwarden 的 error 字段是空的，只能靠说明文字识别密码错误。
		if e.Error == "invalid_grant" || strings.Contains(msg, "Username or password is incorrect") {
			return nil, ErrInvalidCredentials
		}
		return nil, &APIError{Status: status, Message: msg}
	}
	var tok TokenResponse
	if err := json.Unmarshal(raw, &tok); err != nil {
		return nil, fmt.Errorf("vault: 解析登录响应: %w", err)
	}
	if tok.AccessToken == "" {
		return nil, errors.New("vault: 登录响应里没有访问令牌")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		// 等响应的时候已经锁定了，这份令牌不能留下。
		return nil, ErrNotLoggedIn
	}
	c.accessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		c.refreshToken = tok.RefreshToken
	}
	c.expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	return &tok, nil
}

// Logout 丢弃内存里的令牌。
func (c *Client) Logout() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accessToken, c.refreshToken, c.expiresAt = "", "", time.Time{}
	c.gen++
}

// bearer 返回可用的访问令牌，快过期时先续期。stale 非空表示这个令牌刚被服务器拒绝，要换一个。
func (c *Client) bearer(ctx context.Context, stale string) (string, error) {
	c.mu.Lock()
	tok, fresh := c.accessToken, time.Until(c.expiresAt) >= 60*time.Second
	c.mu.Unlock()
	if tok == "" {
		return "", ErrNotLoggedIn
	}
	if tok != stale && fresh {
		return tok, nil
	}
	if stale == "" {
		stale = tok
	}
	return c.refresh(ctx, stale)
}

// call 发起一个需要登录的 JSON 请求。遇到 401 时续期后重试一次。
func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}
	stale := ""
	for attempt := 0; ; attempt++ {
		tok, err := c.bearer(ctx, stale)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		c.setCommonHeaders(req)
		err = c.send(req, out)
		var apiErr *APIError
		if attempt == 0 && errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized {
			stale = tok
			continue
		}
		return err
	}
}

func (c *Client) send(req *http.Request, out any) error {
	status, raw, err := c.do(req, 256<<20)
	if err != nil {
		return err
	}
	if status/100 != 2 {
		var e struct {
			Message    string `json:"message"`
			ErrorModel struct {
				Message string `json:"message"`
			} `json:"errorModel"`
		}
		_ = json.Unmarshal(raw, &e)
		msg := e.ErrorModel.Message
		if msg == "" {
			msg = e.Message
		}
		if msg == "" {
			msg = http.StatusText(status)
		}
		if strings.Contains(msg, "out of date") {
			return ErrConflict
		}
		return &APIError{Status: status, Message: msg}
	}
	if out == nil {
		return nil
	}
	if p, ok := out.(*json.RawMessage); ok {
		*p = raw
		return nil
	}
	return json.Unmarshal(raw, out)
}

// Sync 全量拉取条目、文件夹和账号信息，返回原始响应。
func (c *Client) Sync(ctx context.Context) (json.RawMessage, error) {
	var raw json.RawMessage
	err := c.call(ctx, http.MethodGet, "/api/sync?excludeDomains=true", nil, &raw)
	return raw, err
}

// CreateCipher 新建条目，返回服务器保存后的条目。
func (c *Client) CreateCipher(ctx context.Context, body any) (json.RawMessage, error) {
	var raw json.RawMessage
	err := c.call(ctx, http.MethodPost, "/api/ciphers", body, &raw)
	return raw, err
}

// UpdateCipher 修改条目，返回服务器保存后的条目。
func (c *Client) UpdateCipher(ctx context.Context, id string, body any) (json.RawMessage, error) {
	var raw json.RawMessage
	err := c.call(ctx, http.MethodPut, "/api/ciphers/"+url.PathEscape(id), body, &raw)
	return raw, err
}

// GetCipher 读取一条条目在服务器上的当前内容。
func (c *Client) GetCipher(ctx context.Context, id string) (json.RawMessage, error) {
	var raw json.RawMessage
	err := c.call(ctx, http.MethodGet, "/api/ciphers/"+url.PathEscape(id), nil, &raw)
	return raw, err
}

// TrashCipher 把条目移入回收站。
func (c *Client) TrashCipher(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodPut, "/api/ciphers/"+url.PathEscape(id)+"/delete", nil, nil)
}

// CreateFolder 新建文件夹，name 是加密串。
func (c *Client) CreateFolder(ctx context.Context, encName string) (json.RawMessage, error) {
	var raw json.RawMessage
	err := c.call(ctx, http.MethodPost, "/api/folders", map[string]string{"name": encName}, &raw)
	return raw, err
}

// UpdateFolder 重命名文件夹。
func (c *Client) UpdateFolder(ctx context.Context, id, encName string) (json.RawMessage, error) {
	var raw json.RawMessage
	err := c.call(ctx, http.MethodPut, "/api/folders/"+url.PathEscape(id), map[string]string{"name": encName}, &raw)
	return raw, err
}

// DeleteFolder 删除文件夹，其中的条目变为无文件夹。
func (c *Client) DeleteFolder(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodDelete, "/api/folders/"+url.PathEscape(id), nil, nil)
}
