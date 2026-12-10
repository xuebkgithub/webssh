package tunnel

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"sync"
	"time"
)

// 会话上报。
//
// 隧道是端到端加密的，Relay 看不出一条中转里跑着几个终端、几条转发。发起端因此把隧道里
// 此刻的通道报给它：在到 Relay 的那条连接上发文本帧，每一帧都是完整的列表。Relay 也用
// 文本帧请这边结束其中一条。只有经 Relay 的隧道才上报（连接是 textConn），Tailscale
// 方式下没有 Relay，什么都不发。约定见 docs/接口与协议.md 第 5.2 节。
//
// 报上去的有目标地址和名称（资产、转发在保险库里的名称），Relay 的管理员看得到。

// Label 说明一条通道是什么，由拨号的人经 WithLabel 给出。
type Label struct {
	// Kind 是种类：ssh、shell、attach、files、tcp、udp。空表示按拨号的方法取默认值。
	Kind string
	// Target 是目标地址。空表示用拨号的地址（没有地址的方法就是空）。
	Target string
	// Name 是给人看的名称：资产、转发或对端节点的名称。
	Name string
	// End 是 Relay 的管理员要求断开这条通道时的做法，用于"通道只是某个会话的载体"的情况：
	// 只关通道的话，会话会自己再拨一条接回来，所以要由它去结束会话本身。它返回之后通道
	// 也会被关掉。为 nil 时只关通道。
	End func()
}

type labelKey struct{}

// WithLabel 让随后用这个 ctx 拨出的通道带上 l。
func WithLabel(ctx context.Context, l Label) context.Context {
	return context.WithValue(ctx, labelKey{}, l)
}

// labelFrom 取 ctx 里的标签，没给的字段用 def 的。
func labelFrom(ctx context.Context, def Label) Label {
	l, _ := ctx.Value(labelKey{}).(Label)
	if l.Kind == "" {
		l.Kind = def.Kind
	}
	if l.Target == "" {
		l.Target = def.Target
	}
	if l.Name == "" {
		l.Name = def.Name
	}
	return l
}

// Ender 是一个可以晚一点才知道怎么做的"结束"：拨号时会话还没有建起来，先把 Fire 放进
// Label.End，会话建好之后用 Set 填进真正的做法。还没填就被要求结束的，填的时候立即执行。
// 零值可用，做法最多执行一次。
type Ender struct {
	mu    sync.Mutex
	fn    func()
	fired bool
	done  bool
}

// Set 填入结束的做法。
func (e *Ender) Set(fn func()) {
	e.mu.Lock()
	e.fn = fn
	run := e.fired && !e.done && fn != nil
	if run {
		e.done = true
	}
	e.mu.Unlock()
	if run {
		fn()
	}
}

// Fire 要求结束。
func (e *Ender) Fire() {
	e.mu.Lock()
	e.fired = true
	fn := e.fn
	run := fn != nil && !e.done
	if run {
		e.done = true
	}
	e.mu.Unlock()
	if run {
		fn()
	}
}

// Fired 报告是不是已经被要求结束。
func (e *Ender) Fired() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fired
}

// ChannelInfo 是隧道里的一条通道。
type ChannelInfo struct {
	// ID 在这条隧道内唯一，从 1 递增，不重用。
	ID     uint32
	Kind   string
	Target string
	Name   string
	Since  time.Time
}

type tunnelChannel struct {
	info ChannelInfo
	end  func()
	conn interface{ Close() error }
}

const (
	// reportFrameMax 是一帧的字节数上限，比 Relay 收的 64 KiB 留一点余地。
	reportFrameMax = 60 << 10
	// urgentInterval 是"立即上报"的两帧之间至少隔多久：Relay 平时每秒只收 5 帧。
	urgentInterval = 250 * time.Millisecond
	// textFrameMax 是 Relay 发来的文本帧里会去解析的最大长度：断开的请求只有几十个字节。
	textFrameMax = 4 << 10
	// closeRequestsPerMinute 是一条隧道上每分钟最多照做多少个断开请求，多的忽略。
	closeRequestsPerMinute = 120

	reportInterval  = 500 * time.Millisecond // 两帧上报之间至少隔这么久
	reportItemsMax  = 200                    // 一帧最多带多少条，Relay 也只取这么多
	reportTargetMax = 255                    // 字符数，和 Relay 的上限一致：超出的它也会截掉
	reportNameMax   = 128
)

// channels 是一条隧道的通道表和上报的状态。
type channels struct {
	mu     sync.Mutex
	open   map[uint32]*tunnelChannel
	nextID uint32
	// text 不为 nil 表示这条隧道经 Relay，要上报。
	text textConn
	// dirty 表示通道表变了；urgent 表示不等间隔立即报一次。都只有一格。
	dirty, urgent chan struct{}
	// closeReq 是 Relay 要求结束的通道编号。
	closeReq chan uint32
	// 断开请求的限量：closeMinute 这一分钟里已经接受了 closeCount 个。由 mu 保护。
	closeMinute int64
	closeCount  int
	// force 为真时下一帧即使和上一帧一样也发（Relay 可能没收到上一帧）。由 mu 保护。
	force bool
}

func (c *channels) closeAccepted() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeCount
}

// resend 要求不等平时的间隔、不管内容有没有变，再报一次。
func (c *channels) resend() {
	c.mu.Lock()
	c.force = true
	c.mu.Unlock()
	poke(c.urgent)
}

func newChannels() *channels {
	return &channels{open: map[uint32]*tunnelChannel{}, dirty: make(chan struct{}, 1), urgent: make(chan struct{}, 1),
		closeReq: make(chan uint32, 64)}
}

func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// add 登记一条通道。连接由 ready 给出：它拿到编号、把连接准备好（关闭时要凭编号注销）
// 再交回来，这样通道一出现在表里就可以安全地被关闭。ready 在持锁时调用，不能再碰这张表。
func (c *channels) add(l Label, ready func(id uint32) interface{ Close() error }) uint32 {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.open[id] = &tunnelChannel{info: ChannelInfo{ID: id, Kind: l.Kind, Target: l.Target, Name: l.Name, Since: time.Now()}, end: l.End, conn: ready(id)}
	c.mu.Unlock()
	poke(c.dirty)
	return id
}

func (c *channels) remove(id uint32) {
	c.mu.Lock()
	delete(c.open, id)
	c.mu.Unlock()
	poke(c.dirty)
}

func (c *channels) get(id uint32) *tunnelChannel {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.open[id]
}

// list 返回此刻的通道，按开始的先后（也就是编号）。
func (c *channels) list() []ChannelInfo {
	c.mu.Lock()
	out := make([]ChannelInfo, 0, len(c.open))
	for _, ch := range c.open {
		out = append(out, ch.info)
	}
	c.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func clipRunes(s string, max int) string {
	n := 0
	for i := range s {
		if n == max {
			return s[:i]
		}
		n++
	}
	return s
}

// frame 编出一帧上报：完整的列表，超过上限时只带开始得最早的那些，total 仍是全部。
func (c *channels) frame() []byte {
	type item struct {
		ID     uint32 `json:"id"`
		Kind   string `json:"kind"`
		Target string `json:"target"`
		Name   string `json:"name"`
		Since  int64  `json:"since"`
	}
	all := c.list()
	items := make([]item, 0, min(len(all), reportItemsMax))
	for _, ch := range all {
		if len(items) == reportItemsMax {
			break
		}
		items = append(items, item{ID: ch.ID, Kind: ch.Kind, Target: clipRunes(ch.Target, reportTargetMax),
			Name: clipRunes(ch.Name, reportNameMax), Since: ch.Since.Unix()})
	}
	for {
		b, _ := json.Marshal(struct {
			T     string `json:"t"`
			V     int    `json:"v"`
			Total int    `json:"total"`
			Items []item `json:"items"`
		}{"sessions", 1, len(all), items})
		// 名称和目标长的时候 200 项可以超过 Relay 收的字节数，那样整帧都会被它丢掉：
		// 去掉后面的一部分再编，total 不变。
		if len(b) <= reportFrameMax || len(items) == 0 {
			return b
		}
		items = items[:len(items)*reportFrameMax/len(b)*9/10]
	}
}

// reportLoop 把通道表报给 Relay：隧道一建立就报一次（没有通道也报，Relay 靠它知道这边
// 认识文本帧），之后表变了才报，两帧之间至少隔 reportInterval；内容和上一帧一样时不发。
func (c *channels) reportLoop(stop <-chan struct{}) {
	var last []byte
	var lastSent time.Time
	send := func() {
		c.mu.Lock()
		force := c.force
		c.force = false
		c.mu.Unlock()
		b := c.frame()
		if !force && last != nil && bytes.Equal(b, last) {
			return
		}
		// 超时和隧道的数据帧一样宽：写到一半超时，底下的库会把整条连接关掉。
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := c.text.SendText(ctx, b)
		cancel()
		lastSent = time.Now()
		if err != nil {
			// 没发出去：过一会儿再试，不等下一次通道变化。连接要是断了，stop 会先到。
			last = nil
			poke(c.dirty)
			return
		}
		last = b
	}
	// pause 等到离上一帧至少过了 gap；wake 来了提前结束。被 stop 打断时返回 false。
	pause := func(gap time.Duration, wake <-chan struct{}) bool {
		wait := gap - time.Since(lastSent)
		if wait <= 0 {
			return true
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-stop:
			return false
		case <-wake:
			return true
		case <-t.C:
			return true
		}
	}
	send()
	for {
		select {
		case <-stop:
			return
		case <-c.urgent:
			// 立即上报也隔一小会儿：接连断开好几个会话时合成几帧，不超过 Relay 每秒收的帧数。
			if !pause(urgentInterval, nil) {
				return
			}
			send()
		case <-c.dirty:
			if !pause(reportInterval, c.urgent) || !pause(urgentInterval, nil) {
				return
			}
			send()
		}
	}
}

// onText 处理 Relay 发来的文本帧。它在读帧的协程里被调用，不能等：要结束的通道只是记下来，
// 由 closeLoop 去做。不认识的帧忽略。
func (c *channels) onText(data []byte) {
	if len(data) > textFrameMax {
		return
	}
	var m struct {
		T  string          `json:"t"`
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(data, &m) != nil || m.T != "close-session" {
		return
	}
	id, err := strconv.ParseUint(string(m.ID), 10, 32)
	if err != nil || id == 0 {
		return
	}
	// 限量：Relay（或者冒充它的人）不能无休止地让这边结束会话。超出的不照做；
	// Relay 等不到结果会关掉整条中转，那是它本来就做得到的事。
	c.mu.Lock()
	if minute := time.Now().Unix() / 60; minute != c.closeMinute {
		c.closeMinute, c.closeCount = minute, 0
	}
	over := c.closeCount >= closeRequestsPerMinute
	if !over {
		c.closeCount++
	}
	c.mu.Unlock()
	if over {
		return
	}
	select {
	case c.closeReq <- uint32(id):
	default: // 积压了几十个还没处理完：丢掉
	}
}

// closeLoop 逐个结束 Relay 要求断开的通道。
func (d *Dialer) closeLoop(nodeID string, c *channels, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case id := <-c.closeReq:
			ch := c.get(id)
			if ch == nil {
				// 已经不在了。Relay 还以为它在，多半是没收到上一帧：再报一次。
				c.resend()
				continue
			}
			d.nodeLog(nodeID).Warn("Relay 管理员断开了一条通道", "kind", ch.info.Kind, "name", ch.info.Name, "target", ch.info.Target)
			if d.OnRelayClose != nil {
				d.OnRelayClose(nodeID, ch.info)
			}
			// 先结束会话，再关通道：反过来的话会话会趁这个空当再拨一条。
			if ch.end != nil {
				ch.end()
			}
			_ = ch.conn.Close()
			c.resend() // 不等平时的间隔，报上去：Relay 在等
		}
	}
}

// Channels 返回到指定节点的隧道里此刻的通道，按开始的先后。没有隧道时为空。
func (d *Dialer) Channels(nodeID string) []ChannelInfo {
	d.mu.Lock()
	t := d.tunnels[nodeID]
	d.mu.Unlock()
	if t == nil {
		return nil
	}
	return t.chans.list()
}

// Reporting 报告到指定节点的隧道是不是在向 Relay 上报会话。
func (d *Dialer) Reporting(nodeID string) bool {
	d.mu.Lock()
	t := d.tunnels[nodeID]
	d.mu.Unlock()
	return t != nil && t.chans.text != nil
}

// handleText 把一个文本帧当作是从到指定节点的那条中转连接上收到的来处理。
func (d *Dialer) handleText(nodeID string, data []byte) {
	d.mu.Lock()
	t := d.tunnels[nodeID]
	d.mu.Unlock()
	if t != nil {
		t.chans.onText(data)
	}
}
