package update

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// LatestVersion 读取并校验签名清单，只返回里面的版本号，不下载任何程序。
// Relay 用它做新版本提示。
func LatestVersion(ctx context.Context, baseURL, userAgent string) (string, error) {
	pub, err := ParsePublicKey(PublicKey)
	if err != nil {
		return "", err
	}
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	client := &http.Client{Timeout: 30 * time.Second}
	get := func(name string, limit int64) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/"+name, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", userAgent)
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("update: 下载 %s 失败: HTTP %d", name, resp.StatusCode)
		}
		return io.ReadAll(io.LimitReader(resp.Body, limit))
	}
	data, err := get("manifest.json", 1<<20)
	if err != nil {
		return "", err
	}
	sig, err := get("manifest.json.sig", 4096)
	if err != nil {
		return "", err
	}
	m, err := VerifyManifest(pub, data, sig)
	if err != nil {
		return "", err
	}
	return m.Version, nil
}
