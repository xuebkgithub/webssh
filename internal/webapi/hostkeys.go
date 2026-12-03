package webapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"sync"

	"github.com/xuebkgithub/webssh/internal/asset"
	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// pendingHostKeys 保存用户已确认、但还没能写回保险库的主机公钥
// （离线时首次连接，或写回时失败）。公钥不是秘密，明文存在本机。
type pendingHostKeys struct {
	path string
	mu   sync.Mutex
	keys map[string]string // 资产 ID -> 主机公钥
}

func newPendingHostKeys(path string) *pendingHostKeys {
	p := &pendingHostKeys{path: path, keys: map[string]string{}}
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &p.keys)
	}
	return p
}

func (p *pendingHostKeys) get(assetID string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.keys[assetID]
}

func (p *pendingHostKeys) set(assetID, key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if key == "" {
		delete(p.keys, assetID)
	} else {
		p.keys[assetID] = key
	}
	b, _ := json.MarshalIndent(p.keys, "", "  ")
	config.WriteFileAtomic(p.path, b)
}

// flush 把待写回的公钥写入保险库。条目已不存在或已有公钥的直接丢弃。
func (p *pendingHostKeys) flush(ctx context.Context, v *vault.Vault, log *slog.Logger) {
	p.mu.Lock()
	todo := make(map[string]string, len(p.keys))
	for k, val := range p.keys {
		todo[k] = val
	}
	p.mu.Unlock()
	for id, key := range todo {
		it, err := v.Item(id)
		if err != nil {
			if err == vault.ErrNotFound {
				p.set(id, "")
			}
			continue
		}
		if existing, _ := it.Field(asset.FieldHostKey); existing != "" {
			p.set(id, "")
			continue
		}
		it.SetField(asset.FieldHostKey, key, vault.FieldText)
		if _, err := v.SaveItem(ctx, it); err != nil {
			log.Warn("主机公钥写回保险库失败，稍后重试", "asset", id, "err", err)
			continue
		}
		p.set(id, "")
	}
}
