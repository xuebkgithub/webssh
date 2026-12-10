package relay

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// 会话上报。
//
// 一条中转里跑着哪些通道，Relay 自己看不出来（隧道是端到端加密的）。发起端的 Agent 在
// 中转连接上用文本帧把此刻的通道列表报上来，每一帧都是完整的列表；Relay 只留最近一帧，
// 放在内存里，随中转结束而丢弃。内容是 Agent 自报的，这里只做大小上的限制和字符串的清洗，
// 不验证真假。约定见 docs/接口与协议.md 第 5 节。

const (
	sessionFrameMax  = 64 << 10 // 一帧的字节数上限
	sessionItemsMax  = 200      // 一帧里取多少项
	sessionTotalMax  = 100000   // total 的上限：自报的数，不让它大得离谱
	sessionTargetMax = 255      // 字符数
	sessionNameMax   = 128      // 字符数

	sessionFramesPerSecond = 5     // 一条中转上每秒收多少帧，多的忽略
	sessionSinceSlack      = 86400 // 自报的开始时间最多比现在晚这么多秒（时钟不准的余地）

	sessionFrameType  = "sessions"
	sessionCloseType  = "close-session"
	sessionFrameProto = 1
	sessionKindOther  = "other"
)

var sessionKinds = map[string]bool{"ssh": true, "shell": true, "attach": true, "files": true, "tcp": true, "udp": true}

// sessionItem 是上报里的一条通道，已经清洗过。
type sessionItem struct {
	ID     uint32
	Kind   string
	Target string
	Name   string
	Since  time.Time
}

// parseSessionReport 解析一帧上报。ok 为假时这一帧整个不算数（太大、不是约定的格式），
// 调用的人保留上一帧的内容。个别不合规的项只丢掉那一项。
func parseSessionReport(data []byte) (total int, items []sessionItem, ok bool) {
	if len(data) > sessionFrameMax {
		return 0, nil, false
	}
	var frame struct {
		T     string            `json:"t"`
		V     int               `json:"v"`
		Total int64             `json:"total"`
		Items []json.RawMessage `json:"items"`
	}
	if json.Unmarshal(data, &frame) != nil || frame.T != sessionFrameType || frame.V != sessionFrameProto {
		return 0, nil, false
	}
	seen := map[uint32]bool{}
	now := time.Now()
	for i, raw := range frame.Items {
		if i >= sessionItemsMax {
			break
		}
		var it struct {
			ID     json.RawMessage `json:"id"`
			Kind   string          `json:"kind"`
			Target string          `json:"target"`
			Name   string          `json:"name"`
			Since  int64           `json:"since"`
		}
		if json.Unmarshal(raw, &it) != nil {
			continue
		}
		// 只认十进制的正整数：小数、带引号的、负数都不要。
		id, err := strconv.ParseUint(string(it.ID), 10, 32)
		if err != nil || id == 0 || seen[uint32(id)] {
			continue
		}
		seen[uint32(id)] = true
		kind := it.Kind
		if !sessionKinds[kind] {
			kind = sessionKindOther
		}
		// 开始时间也是自报的：早于 1970 年、晚于明天的（包括年份大到编不成 JSON 的）不采信，
		// 记成收到这一帧的时刻。
		since := now
		if it.Since > 0 && it.Since <= now.Unix()+sessionSinceSlack {
			since = time.Unix(it.Since, 0)
		}
		items = append(items, sessionItem{ID: uint32(id), Kind: kind, Target: cleanReported(it.Target, sessionTargetMax),
			Name: cleanReported(it.Name, sessionNameMax), Since: since})
	}
	n := frame.Total
	if n < int64(len(items)) {
		n = int64(len(items))
	}
	if n > sessionTotalMax {
		n = sessionTotalMax
	}
	return int(n), items, true
}

// cleanReported 清洗一个由别的用户的 Agent 报上来、之后要显示给管理员的字符串：去掉控制字符、
// 不可见的格式字符（改变书写方向的、零宽的都在里面）和行、段分隔符，截到 max 个字符。
// 和 Agent 一侧显示对方文字之前的清洗（internal/webapi 的 clipText）是同一条规则。
func cleanReported(s string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= max {
			break
		}
		if r == unicode.ReplacementChar || unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			continue
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// relaySessions 是一条中转上最近一帧上报的内容。
type relaySessions struct {
	mu       sync.Mutex
	reported bool // 收到过合规的上报：这条连接的 Agent 认识文本帧
	total    int
	items    []sessionItem
	// 限速：sec 这一秒里已经收了 frames 帧。
	sec    int64
	frames int
	// send 往发起端写一个文本帧，中转对接之后才有。
	send func([]byte) error
	// closing 是正在等 Agent 断开的会话。ended 表示中转已经结束。
	closing map[uint32]*closeWait
	ended   bool
}

// closeWait 是一次"请 Agent 断开会话"的等待。几个请求断开同一个会话时共用一个。
type closeWait struct {
	done        chan struct{}
	once        sync.Once
	relayClosed bool // 在 done 关闭之前写定
}

// finish 给出这次等待的结果，只有第一次调用算数，返回是不是这一次定的。
func (w *closeWait) finish(relayClosed bool) (won bool) {
	w.once.Do(func() {
		w.relayClosed = relayClosed
		close(w.done)
		won = true
	})
	return won
}

// snapshot 返回最近一帧的内容。withItems 为假时不复制列表。
func (rs *relaySessions) snapshot(withItems bool) (total int, items []sessionItem, reported bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if withItems {
		items = append(items, rs.items...)
	}
	return rs.total, items, rs.reported
}

// report 处理发起端发来的一个文本帧，now 是收到的时刻。这一帧被记下时返回 true；
// 太大、格式不对或超过了每秒的帧数时被忽略，上一帧的内容保留。
func (r *relayRec) report(data []byte, now time.Time) bool {
	rs := &r.sess
	rs.mu.Lock()
	if sec := now.Unix(); sec != rs.sec {
		rs.sec, rs.frames = sec, 0
	}
	rs.frames++
	// 有人在等某个会话断开时不限速：反映结果的那一帧被丢掉的话，等的人会以为 Agent 没有照做。
	// 这只在管理员刚发过断开请求的几秒里成立，那些请求自己有速率限制。
	over := rs.frames > sessionFramesPerSecond && len(rs.closing) == 0
	rs.mu.Unlock()
	if over {
		return false
	}
	// 解析不在锁里做：查询的人只等换列表的那一下。
	total, items, ok := parseSessionReport(data)
	if !ok {
		return false
	}
	rs.mu.Lock()
	rs.reported, rs.total, rs.items = true, total, items
	// 新的一帧里没有了的会话：等它断开的人可以走了。
	for id, w := range rs.closing {
		if !hasSession(items, id) {
			delete(rs.closing, id)
			w.finish(false)
		}
	}
	rs.mu.Unlock()
	return true
}

func hasSession(items []sessionItem, id uint32) bool {
	for _, it := range items {
		if it.ID == id {
			return true
		}
	}
	return false
}

// setSender 在中转对接之后登记往发起端写文本帧的办法。
func (rs *relaySessions) setSender(send func([]byte) error) {
	rs.mu.Lock()
	rs.send = send
	rs.mu.Unlock()
}

// end 在中转结束时调用：还在等的会话都算断开了。
func (rs *relaySessions) end() {
	rs.mu.Lock()
	rs.ended, rs.send = true, nil
	for id, w := range rs.closing {
		delete(rs.closing, id)
		w.finish(false)
	}
	rs.mu.Unlock()
}

// beginClose 开始等会话 id 断开。它不在最近一帧上报里（包括这条连接根本没有报过）时 ok 为假。
// first 为真表示这是第一个等它的人，要由他去发请求；send 是发请求的办法。
func (rs *relaySessions) beginClose(id uint32) (w *closeWait, send func([]byte) error, first, ok bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	// 没有报过的连接上什么都不发：旧版 Agent 收到文本帧会断线。
	if !rs.reported || rs.ended || rs.send == nil || !hasSession(rs.items, id) {
		return nil, nil, false, false
	}
	if w = rs.closing[id]; w != nil {
		return w, nil, false, true
	}
	w = &closeWait{done: make(chan struct{})}
	if rs.closing == nil {
		rs.closing = map[uint32]*closeWait{}
	}
	rs.closing[id] = w
	return w, rs.send, true, true
}

// giveUp 在等待到期时把它从表里拿掉。
// 这条中转马上要被关掉，此后不再接受新的等待：免得取消生效之前又来一个请求，
// 白等一场还得到"没有关闭中转"的结果。
func (rs *relaySessions) giveUp(id uint32, w *closeWait) {
	rs.mu.Lock()
	if rs.closing[id] == w {
		delete(rs.closing, id)
	}
	rs.ended = true
	rs.mu.Unlock()
}

const sessionCloseWaitDefault = 5 * time.Second

// parseSessionID 把会话的公开编号拆成中转的编号和上报里的编号。
func parseSessionID(id string) (relay string, n uint32, ok bool) {
	relay, num, found := strings.Cut(id, ".")
	if !found || !validRelayID(relay) || num == "" || num[0] == '0' || num[0] == '+' || num[0] == '-' {
		return "", 0, false
	}
	v, err := strconv.ParseUint(num, 10, 32)
	if err != nil || v == 0 {
		return "", 0, false
	}
	return relay, uint32(v), true
}

// CloseSession 请报了会话 id 的那台 Agent 断开它，并等到有结果：新的一帧上报里没有它了，
// 或中转结束了，或等够了时间。等够了时间它还在，就断开整条中转，relayClosed 为真。
// id 的写法不对、不是此刻存在的会话时 found 为假，不向任何连接发东西。不改变用户的状态。
func (s *Server) CloseSession(id string) (found, relayClosed bool) {
	found, relayClosed, _ = s.closeSession(id)
	return found, relayClosed
}

// closeSession 是 CloseSession 的实现。mine 为真表示中转是这一次调用关掉的（几个调用同时
// 等同一个会话时只有一个为真），审计据此只记一条。
func (s *Server) closeSession(id string) (found, relayClosed, mine bool) {
	relayID, n, ok := parseSessionID(id)
	if !ok {
		return false, false, false
	}
	s.mu.Lock()
	rec := s.relays[relayID]
	s.mu.Unlock()
	if rec == nil {
		return false, false, false
	}
	w, send, first, ok := rec.sess.beginClose(n)
	if !ok {
		return false, false, false
	}
	if !first {
		<-w.done
		return true, w.relayClosed, false
	}
	s.log.Info("管理员请求断开会话", "relay", relayID, "session", n, "user", rec.scope, "node", rec.node)
	msg, _ := json.Marshal(map[string]any{"t": sessionCloseType, "id": n})
	// 期限从发请求之前算起：对方不读数据时写要等到超时，不能在期限之外再加上这一段。
	wait := s.sessionCloseWait
	if wait <= 0 {
		wait = sessionCloseWaitDefault
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	var closedHere atomic.Bool
	giveUp := func(why string) {
		rec.sess.giveUp(n, w)
		if w.finish(true) {
			closedHere.Store(true)
			rec.cancel()
			s.log.Warn(why+"，已关闭整条中转", "relay", relayID, "session", n, "user", rec.scope, "node", rec.node)
		}
	}
	go func() {
		// 请求写不出去：这条连接已经不能用了（写到一半超时，底下的库会把它关掉），
		// 中转保不住，如实算作关了整条中转。
		if send(msg) != nil {
			giveUp("断开会话的请求发不出去")
		}
	}()
	select {
	case <-w.done:
	case <-t.C:
		giveUp("Agent 没有按要求断开会话")
		<-w.done
	}
	return true, w.relayClosed, closedHere.Load()
}

// sessionSnapshot 返回这条中转最近一帧的会话数和列表。
func (r *relayRec) sessionSnapshot() (total int, items []sessionItem) {
	total, items, _ = r.sess.snapshot(true)
	return total, items
}

// SessionStat 是一个报上来的会话。除了 ID、Relay、User、Node、Source 是 Relay 自己知道的，
// 其余都是 Agent 自报的。
type SessionStat struct {
	// ID 是中转的编号、一个点和这个会话在上报里的编号。
	ID     string    `json:"id"`
	Relay  string    `json:"relay"`
	User   string    `json:"user"`
	Node   string    `json:"node"`
	Source string    `json:"source"`
	Kind   string    `json:"kind"`
	Target string    `json:"target"`
	Name   string    `json:"name"`
	Since  time.Time `json:"since"`
}

func sessionID(relay string, n uint32) string { return relay + "." + strconv.FormatUint(uint64(n), 10) }

// Sessions 返回此刻各条中转报上来的全部会话，按开始时间从新到旧。
func (s *Server) Sessions() []SessionStat {
	s.mu.Lock()
	recs := make([]*relayRec, 0, len(s.relays))
	for _, r := range s.relays {
		recs = append(recs, r)
	}
	s.mu.Unlock()
	out := []SessionStat{}
	for _, r := range recs {
		_, items := r.sessionSnapshot()
		for _, it := range items {
			out = append(out, SessionStat{ID: sessionID(r.id, it.ID), Relay: r.id, User: r.scope, Node: r.node, Source: r.source,
				Kind: it.Kind, Target: it.Target, Name: it.Name, Since: it.Since})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Since.Equal(out[j].Since) {
			return out[i].Since.After(out[j].Since)
		}
		return out[i].ID < out[j].ID
	})
	return out
}
