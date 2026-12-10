package relay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// 中转和流量统计。
//
// 一条"中转"是一次配对连接，或一条盲管道方式的保险库中转连接。每条中转有一份
// 记录（relayRec），转发循环往它的原子计数里加；每个用户另有一份累计值
// （statsStore），中转结束时把它的字节数并进去，定时写进数据目录。
//
// 上行指发起端发往对端（出口节点或保险库上游）的方向，下行相反。

const (
	relayTunnel = "tunnel"
	relayVault  = "vault"

	relayPairing int32 = 0
	relayActive  int32 = 1
)

// relayRec 是一条正在进行的中转。除了几个原子量，其余字段建立之后不变。
type relayRec struct {
	id     string // 公开的编号，和配对用的连接 ID 无关
	kind   string
	scope  string
	node   string
	source string
	since  time.Time
	cancel context.CancelFunc
	epoch  uint64 // 建立它的请求通过认证时所属用户的 epoch，见 Server.statsFloor

	state      atomic.Int32
	lastActive atomic.Int64 // UnixNano
	up, down   atomic.Int64

	// sess 是发起端报上来的会话，见 sessions.go。
	sess relaySessions
}

func (r *relayRec) touch() { r.lastActive.Store(time.Now().UnixNano()) }

// RelayStat 是一条中转此刻的情况。
type RelayStat struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// User 是所属用户的邮箱，用共享令牌的是空串。
	User       string    `json:"user"`
	Node       string    `json:"node"`
	Source     string    `json:"source"`
	State      string    `json:"state"`
	Since      time.Time `json:"since"`
	LastActive time.Time `json:"lastActive"`
	BytesUp    int64     `json:"bytesUp"`
	BytesDown  int64     `json:"bytesDown"`
	// Sessions 是这条中转最近一次上报的会话数。没有报过时是 nil：不知道，不是零。
	Sessions *int `json:"sessions"`
}

func (r *relayRec) stat() RelayStat {
	state := "pairing"
	if r.state.Load() == relayActive {
		state = "active"
	}
	st := RelayStat{ID: r.id, Kind: r.kind, User: r.scope, Node: r.node, Source: r.source, State: state,
		Since: r.since, LastActive: time.Unix(0, r.lastActive.Load()), BytesUp: r.up.Load(), BytesDown: r.down.Load()}
	if total, _, reported := r.sess.snapshot(false); reported {
		st.Sessions = &total
	}
	return st
}

// addRelay 登记一条中转。cancel 是它的处理函数的取消函数：取消后两端都断开。
// 调用的人在处理函数返回时调用 endRelay。
func (s *Server) addRelay(kind string, who principal, node, source string, cancel context.CancelFunc) *relayRec {
	idb := make([]byte, 8)
	_, _ = rand.Read(idb)
	rec := &relayRec{id: hex.EncodeToString(idb), kind: kind, scope: who.scope, node: node, source: source,
		since: time.Now(), cancel: cancel, epoch: who.epoch}
	rec.touch()
	s.mu.Lock()
	s.relays[rec.id] = rec
	s.mu.Unlock()
	return rec
}

// endRelay 把一条中转从登记里去掉，并把它的字节数并进所属用户的累计值。
// 先并进累计、再从登记里去掉：这之间查询会把它算两次，反过来会漏算；
// 所以两步在同一把锁（mu）下做，查询累计值时也先取这把锁。
func (s *Server) endRelay(rec *relayRec) {
	s.mu.Lock()
	delete(s.relays, rec.id)
	if rec.epoch >= s.statsFloor[rec.scope] {
		s.stats.add(rec.scope, rec.up.Load(), rec.down.Load())
		s.stats.seen(rec.scope)
	}
	s.mu.Unlock()
}

// addTraffic 把不属于任何中转的流量（反向代理的请求）计入 who 的累计。
func (s *Server) addTraffic(who principal, up, down int64) {
	s.mu.Lock()
	if who.epoch >= s.statsFloor[who.scope] {
		s.stats.add(who.scope, up, down)
	}
	s.mu.Unlock()
}

// Relays 返回此刻的全部中转，按开始时间从新到旧。
func (s *Server) Relays() []RelayStat {
	s.mu.Lock()
	out := make([]RelayStat, 0, len(s.relays))
	for _, r := range s.relays {
		out = append(out, r.stat())
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Since.Equal(out[j].Since) {
			return out[i].Since.After(out[j].Since)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// CloseRelay 断开一条中转的两端。它不存在时返回 false。不改变用户的状态。
func (s *Server) CloseRelay(id string) bool {
	s.mu.Lock()
	rec := s.relays[id]
	s.mu.Unlock()
	if rec == nil {
		return false
	}
	rec.cancel()
	s.log.Info("中转被管理员关闭", "relay", id, "kind", rec.kind, "user", rec.scope, "node", rec.node)
	return true
}

// Traffic 是一个用户（或共享令牌一组）的累计流量和出现的时间。
type Traffic struct {
	BytesUp   int64     `json:"bytesUp"`
	BytesDown int64     `json:"bytesDown"`
	FirstSeen time.Time `json:"firstSeen"`
	LastSeen  time.Time `json:"lastSeen"`
}

// trafficAll 返回每个范围的累计值：已经结束的，加上正在进行的中转到此刻为止的。
func (s *Server) trafficAll() map[string]Traffic {
	s.mu.Lock()
	out := s.stats.snapshot()
	for _, r := range s.relays {
		if r.epoch < s.statsFloor[r.scope] {
			continue // 所属用户已被删除，这条中转正在退出
		}
		t := out[r.scope]
		t.BytesUp += r.up.Load()
		t.BytesDown += r.down.Load()
		out[r.scope] = t
	}
	// 此刻有连接的范围，最近一次"有连接"就是现在：一直连着的节点不该显示成很久以前。
	now := time.Now().UTC().Truncate(time.Second)
	for scope := range s.conns {
		t := out[scope]
		if t.FirstSeen.IsZero() {
			t.FirstSeen = now
		}
		t.LastSeen = now
		out[scope] = t
	}
	s.mu.Unlock()
	return out
}

// Traffic 返回一个范围的累计值。scope 是邮箱，共享令牌一组是空串。
func (s *Server) Traffic(scope string) Traffic { return s.trafficAll()[scope] }

// TotalTraffic 返回全体的累计流量。
func (s *Server) TotalTraffic() Traffic {
	var sum Traffic
	for _, t := range s.trafficAll() {
		sum.BytesUp += t.BytesUp
		sum.BytesDown += t.BytesDown
	}
	return sum
}

// FlushStats 把累计统计写进文件。没有变化时不写。写进文件的值含正在进行的中转
// 到此刻为止的流量（不然一条长时间不断的中转在异常退出时会全部丢掉），这部分不加回
// 内存里的累计值，所以不会重复计。
func (s *Server) FlushStats() error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	// 有进行中的中转时也要写：它们的计数一直在变，却不经过累计值的"有变化"标记。
	s.mu.Lock()
	live := len(s.relays) > 0
	s.mu.Unlock()
	if !s.stats.takeDirty() && !live {
		return nil
	}
	if err := s.stats.save(s.trafficAll()); err != nil {
		s.stats.markDirty() // 下次再试
		return err
	}
	return nil
}

// RunStats 每隔 interval 写一次统计，直到 ctx 结束，结束时再写一次。写不了只记警告。
func (s *Server) RunStats(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	warned := false
	flush := func() {
		if err := s.FlushStats(); err != nil {
			if !warned {
				s.log.Warn("流量统计写不进文件，统计只留在内存里，转发不受影响", "err", err)
			}
			warned = true
		} else {
			warned = false
		}
	}
	for {
		select {
		case <-ctx.Done():
			flush()
			return
		case <-t.C:
			flush()
		}
	}
}

// statsStore 是每个范围的累计值。它有自己的锁；同时要取 Server.mu 时先取 Server.mu。
type statsStore struct {
	path string

	mu    sync.Mutex
	m     map[string]*Traffic
	dirty bool
}

type statsFile struct {
	Version int                `json:"version"`
	Users   map[string]Traffic `json:"users"` // 键是邮箱，共享令牌一组是空串
}

const statsFileVersion = 1

// loadStats 读统计文件。path 为空表示只放在内存里。读不了或内容不对时从零开始：
// 统计不是凭据，丢了不影响任何人连接。
func loadStats(path string, log *slog.Logger) *statsStore {
	st := &statsStore{path: path, m: map[string]*Traffic{}}
	if path == "" {
		return st
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return st
	}
	var f statsFile
	if err == nil {
		if err = json.Unmarshal(raw, &f); err == nil && f.Version != statsFileVersion {
			err = fmt.Errorf("不认识的版本 %d", f.Version)
		}
	}
	if err != nil {
		log.Warn("流量统计文件读不了，累计值从零开始", "file", path, "err", err)
		return st
	}
	for scope, t := range f.Users {
		if t.BytesUp < 0 || t.BytesDown < 0 {
			continue
		}
		t := t
		st.m[scope] = &t
	}
	return st
}

// seen 记下一个范围此刻有连接。
func (st *statsStore) seen(scope string) {
	now := time.Now().UTC().Truncate(time.Second)
	st.mu.Lock()
	t := st.m[scope]
	if t == nil {
		t = &Traffic{FirstSeen: now}
		st.m[scope] = t
	}
	if !t.LastSeen.Equal(now) {
		t.LastSeen = now
		st.dirty = true
	}
	st.mu.Unlock()
}

func (st *statsStore) add(scope string, up, down int64) {
	if up == 0 && down == 0 {
		return
	}
	st.mu.Lock()
	t := st.m[scope]
	if t == nil {
		now := time.Now().UTC().Truncate(time.Second)
		t = &Traffic{FirstSeen: now, LastSeen: now}
		st.m[scope] = t
	}
	t.BytesUp += up
	t.BytesDown += down
	st.dirty = true
	st.mu.Unlock()
}

func (st *statsStore) remove(scope string) {
	st.mu.Lock()
	if _, ok := st.m[scope]; ok {
		delete(st.m, scope)
		st.dirty = true
	}
	st.mu.Unlock()
}

// keep 只留下 ok 认的范围。丢掉了东西的话下次落盘会把文件也改过来。
func (st *statsStore) keep(ok func(scope string) bool) {
	st.mu.Lock()
	for scope := range st.m {
		if !ok(scope) {
			delete(st.m, scope)
			st.dirty = true
		}
	}
	st.mu.Unlock()
}

func (st *statsStore) snapshot() map[string]Traffic {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make(map[string]Traffic, len(st.m))
	for k, t := range st.m {
		out[k] = *t
	}
	return out
}

func (st *statsStore) takeDirty() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	d := st.dirty
	st.dirty = false
	return d
}

func (st *statsStore) markDirty() {
	st.mu.Lock()
	st.dirty = true
	st.mu.Unlock()
}

// save 把给定的值写进文件。先写临时文件再改名。
func (st *statsStore) save(all map[string]Traffic) error {
	if st.path == "" {
		return nil
	}
	body, _ := json.MarshalIndent(statsFile{Version: statsFileVersion, Users: all}, "", "  ")
	return writePrivateFile(st.path, append(body, '\n'))
}

// writePrivateFile 原子地写一个只有属主能读的文件。
func writePrivateFile(path string, body []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // 改名成功后它已经不在了
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// countingBody 数读过的字节数。
type countingBody struct {
	io.ReadCloser
	n atomic.Int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n.Add(int64(n))
	return n, err
}
