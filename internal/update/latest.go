package update

import (
	"context"
	"fmt"
)

// LatestVersion 读取并校验签名清单，只返回里面的版本号，不下载任何程序。
// Relay 用它做新版本提示。net 里的加速前缀按顺序尝试，都不行再直连。
func LatestVersion(ctx context.Context, baseURL, userAgent string, net Net) (string, error) {
	pub, err := ParsePublicKey(PublicKey)
	if err != nil {
		return "", err
	}
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	client, err := newClient(net.Proxy)
	if err != nil {
		return "", fmt.Errorf("update: %w", err)
	}
	defer client.CloseIdleConnections()
	var last error
	for _, src := range sourcesFor(baseURL, net.Mirrors) {
		data, err := fetchSmall(ctx, client, src.base+"/manifest.json", userAgent, 1<<20)
		if err == nil {
			var sig []byte
			if sig, err = fetchSmall(ctx, client, src.base+"/manifest.json.sig", userAgent, 4096); err == nil {
				var m *Manifest
				if m, err = VerifyManifest(pub, data, sig); err == nil {
					return m.Version, nil
				}
			}
		}
		last = fmt.Errorf("update: %s读取版本清单失败: %w", src.label, err)
		if ctx.Err() != nil {
			break
		}
	}
	return "", last
}
