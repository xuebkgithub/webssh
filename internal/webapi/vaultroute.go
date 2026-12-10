package webapi

import (
	"encoding/json"
	"maps"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/xuebkgithub/webssh/internal/config"
	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// 经 Relay 访问 Vaultwarden（备用线路）在 Agent 这边的部分。约定见
// docs/端口转发与保险库中转方案.md 第 5 节。
//
// Relay 的地址和令牌存在保险库里，可是连不上保险库的时候正要用它们。所以每次解锁或同步之后，
// 把它们抄一份到数据目录的 vault-relay.json（权限 0600），之后启动时直接读这一份。

const vaultRelayFileName = "vault-relay.json"

// 副本的来历。
const (
	relayFromVault  = "vault"  // 从保险库里的 Relay 设置抄来的，跟着它变
	relayFromManual = "manual" // 首次配置时手填的；保险库里有 Relay 设置之后被它取代
)

type vaultRelayFile struct {
	Version int              `json:"version"`
	Source  string           `json:"source"`
	SavedAt time.Time        `json:"savedAt"`
	Relay   vault.RelayRoute `json:"relay"`
}

// vaultRouteState 是本机记着的 Relay 副本。保险库的请求途中会读它，所以这里不能碰保险库。
type vaultRouteState struct {
	mu     sync.RWMutex
	relay  vault.RelayRoute
	source string
}

func (s *Server) loadVaultRelay() {
	b, err := os.ReadFile(s.cfg.Path(vaultRelayFileName))
	if err != nil {
		return
	}
	var f vaultRelayFile
	if json.Unmarshal(b, &f) != nil || !f.Relay.Configured() {
		s.vaultLog.Warn("本机保存的 Relay 副本读不懂，已忽略", "file", vaultRelayFileName)
		return
	}
	s.vroute.mu.Lock()
	s.vroute.relay, s.vroute.source = f.Relay, f.Source
	s.vroute.mu.Unlock()
}

// vaultRelay 返回本机记着的 Relay。只读内存。
func (s *Server) vaultRelay() (vault.RelayRoute, bool) {
	s.vroute.mu.RLock()
	defer s.vroute.mu.RUnlock()
	rr := s.vroute.relay
	rr.User = s.cfg.Get().Email
	return rr, rr.Configured()
}

// vaultRouteMode 返回线路的设置，没写的按自动。
func (s *Server) vaultRouteMode() string {
	if m := s.cfg.Get().VaultRoute; vault.ValidRoute(m) {
		return m
	}
	return vault.RouteAuto
}

func (s *Server) setVaultRelay(rr vault.RelayRoute, source string) error {
	s.vroute.mu.Lock()
	defer s.vroute.mu.Unlock()
	if !rr.Configured() {
		if !s.vroute.relay.Configured() {
			return nil
		}
		s.vroute.relay, s.vroute.source = vault.RelayRoute{}, ""
		err := os.Remove(s.cfg.Path(vaultRelayFileName))
		if os.IsNotExist(err) {
			err = nil
		}
		return err
	}
	if s.vroute.source == source && s.vroute.relay.URL == rr.URL && s.vroute.relay.Token == rr.Token && s.vroute.relay.Pin == rr.Pin && maps.Equal(s.vroute.relay.Headers, rr.Headers) {
		return nil
	}
	b, err := json.MarshalIndent(vaultRelayFile{Version: 1, Source: source, SavedAt: time.Now().UTC(), Relay: rr}, "", "  ")
	if err != nil {
		return err
	}
	if err := config.WriteFileAtomic(s.cfg.Path(vaultRelayFileName), b); err != nil {
		return err
	}
	s.vroute.relay, s.vroute.source = rr, source
	return nil
}

// refreshVaultRelay 在解锁或同步之后让本机的副本跟上保险库里的 Relay 设置。
func (s *Server) refreshVaultRelay(acc *node.Account) {
	rr := vault.RelayRoute{URL: acc.Relay.URL, Token: acc.Relay.Token, Headers: maps.Clone(acc.Relay.Headers), Pin: acc.Relay.Pin}
	s.vroute.mu.RLock()
	source := s.vroute.source
	s.vroute.mu.RUnlock()
	if !rr.Configured() && source == relayFromManual {
		return // 保险库里还没有 Relay 设置，手填的那份接着用
	}
	if err := s.setVaultRelay(rr, relayFromVault); err != nil {
		s.vaultLog.Warn("保存 Relay 副本失败", "err", err)
	}
}

// applyVaultRoute 把线路的设置交给保险库的客户端。
func (s *Server) applyVaultRoute(set func(mode func() string, relay func() (vault.RelayRoute, bool), onSwitch func(string, error))) {
	set(s.vaultRouteMode, s.vaultRelay, func(via string, cause error) {
		if via == vault.ViaRelay {
			s.vaultLog.Warn("直连 Vaultwarden 不通，改经 Relay 中转", "cause", cause)
			return
		}
		s.vaultLog.Info("直连 Vaultwarden 恢复，不再经 Relay 中转")
	})
}

// vaultRouteView 是设置和状态里展示的线路情况。
func (s *Server) vaultRouteView() map[string]any {
	rr, has := s.vaultRelay()
	out := map[string]any{"mode": s.vaultRouteMode(), "relayKnown": has, "via": vault.ViaDirect}
	if has {
		// 地址里可能带着路径上的密钥，只留到主机。
		if u, err := url.Parse(rr.URL); err == nil {
			out["relayHost"] = u.Host
		}
	}
	if v := s.v(); v != nil {
		out["via"] = v.Status().Via
	}
	return out
}
