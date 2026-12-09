package tunnel

import (
	"context"
	"encoding/json"
	"errors"

	"golang.org/x/crypto/ssh"
)

// 版本 8：对端的端口转发。本账号的另一台 Agent 可以列出这台机器上的转发，启动或停止其中一条。
// 转发的设置在保险库里，这里传的只是"在这台机器上现在怎么样"和"启动、停止"这两个动作。
const (
	forwardsRequest   = "forwards@webssh"
	forwardCtlRequest = "forwardctl@webssh"
	// forwardsDisabled 是对端没有允许时应答里的错误码。
	forwardsDisabled = "PEER_FORWARDS_DISABLED"

	forwardStart = "start"
	forwardStop  = "stop"

	// forwardBusy 是对端正忙时应答里的错误码：这条隧道上同时在处理的转发请求已经到上限。
	forwardBusy = "BUSY"
	// forwardCtlLimit 是一条隧道上同时处理的转发请求（列出、启动、停止）的上限。
	// 正常使用时是一个人在点按钮，远到不了；它挡的是对方一口气发来一大批。
	forwardCtlLimit = 4
)

// validForwardID 检查对方给的转发 ID：1 到 64 个字母、数字、"-"、"_"（保险库的条目 ID 是 UUID）。
// 不合规的不往下传：它会进日志，也会被当成表的键。
func validForwardID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

var (
	// ErrForwardsUnsupported 表示对端的版本还不支持查看和启停它的端口转发。
	ErrForwardsUnsupported = errors.New("tunnel: 对端的 Agent 版本不支持查看和启停它的端口转发，请先更新它")
	// ErrForwardsDisabled 表示对端没有允许其他 Agent 查看和启停它的端口转发。
	ErrForwardsDisabled = errors.New("tunnel: 对端没有允许其他 Agent 查看和启停它的端口转发")
)

// ForwardCtlError 是对端没能启动一条转发的原因：Code 是它那边的错误码，Message 是给人看的说明。
type ForwardCtlError struct {
	Code    string
	Message string
}

func (e *ForwardCtlError) Error() string {
	return "tunnel: 对端没能启动转发（" + e.Code + "）：" + e.Message
}

// PeerForwards 是出口节点提供"其他 Agent 列出、启动、停止本机的端口转发"所需的几个钩子。
type PeerForwards struct {
	// Allowed 报告本机现在是否允许。
	Allowed func() bool
	// List 返回本机的端口转发，JSON 数组；locked 表示本机的保险库锁着，这时只有正在运行的。
	List func(from string) (forwards []byte, locked bool, err error)
	// Start 启动一条转发，返回监听的地址。没能启动时返回原因。
	Start func(id, from string) (listen string, err *ForwardCtlError)
	// Stop 停止一条转发，返回它在这之前是不是在运行。
	Stop func(id, from string) (stopped bool)
	// Denied 在因为没有允许而拒绝一个请求时调用：what 是 list、start 或 stop。可为 nil。
	Denied func(what, id, from string)
}

// forwardsQuery 是 forwards@webssh 请求的内容。
type forwardsQuery struct {
	From string
}

// forwardsReply 是它的应答（JSON）。
type forwardsReply struct {
	Error    string          `json:"error,omitempty"`
	Locked   bool            `json:"locked,omitempty"`
	Forwards json.RawMessage `json:"forwards,omitempty"`
}

// forwardCtl 是 forwardctl@webssh 请求的内容。Action 是 start 或 stop。
type forwardCtl struct {
	ID     string
	Action string
	From   string
}

// forwardCtlReply 是它的应答（JSON）。Error 为空表示做成了。
type forwardCtlReply struct {
	Error   string `json:"error,omitempty"`
	Message string `json:"message,omitempty"`
	Listen  string `json:"listen,omitempty"`
	Stopped bool   `json:"stopped,omitempty"`
}

func (e *Exit) forwardsAllowed() bool {
	p := e.PeerForwards
	return p != nil && p.Allowed != nil && p.Allowed()
}

// forwardsDenied 记下一次因为没有允许而拒绝的请求。有 Denied 钩子时交给它记（它知道怎么
// 收拾对方给的字符串，也负责不让同样的拒绝刷屏），没有时才在这里记。
func (e *Exit) forwardsDenied(what, id, from string) {
	if p := e.PeerForwards; p != nil && p.Denied != nil {
		p.Denied(what, id, from)
		return
	}
	// id 和 from 是对方给的，可能很长：进日志之前截短。
	e.Log.Warn("拒绝了其他 Agent 查看或启停本机端口转发的请求：本机没有允许", "what", what, "forward", clip(id), "from", clip(from))
}

// forwardRequest 处理一个 forwards@webssh 或 forwardctl@webssh 请求。列出要读保险库、问到出口
// 节点的路径，启动要开监听，停止要等连接关掉，都可能要一会儿，所以各在单独的任务里做，不占着
// 隧道的请求循环（保活也走它）。slots 限制这条隧道上同时在做的个数，满了马上答复"忙"。
func (e *Exit) forwardRequest(r *ssh.Request, slots chan struct{}) {
	list := r.Type == forwardsRequest
	select {
	case slots <- struct{}{}:
	default:
		var busy []byte
		if list {
			busy, _ = json.Marshal(forwardsReply{Error: forwardBusy})
		} else {
			busy, _ = json.Marshal(forwardCtlReply{Error: forwardBusy})
		}
		_ = r.Reply(true, busy)
		return
	}
	go func() {
		defer func() { <-slots }()
		if list {
			_ = r.Reply(true, e.forwardsList(r.Payload))
		} else {
			_ = r.Reply(true, e.forwardControl(r.Payload))
		}
	}()
}

// forwardsList 处理 forwards@webssh 请求，返回应答的内容。
func (e *Exit) forwardsList(payload []byte) []byte {
	reply := func(r forwardsReply) []byte {
		b, _ := json.Marshal(r)
		return b
	}
	var q forwardsQuery
	if err := ssh.Unmarshal(payload, &q); err != nil {
		return reply(forwardsReply{Error: "BAD_REQUEST"})
	}
	if !e.forwardsAllowed() || e.PeerForwards.List == nil {
		e.forwardsDenied("list", "", q.From)
		return reply(forwardsReply{Error: forwardsDisabled})
	}
	list, locked, err := e.PeerForwards.List(q.From)
	if err != nil {
		return reply(forwardsReply{Error: "INTERNAL"})
	}
	return reply(forwardsReply{Forwards: list, Locked: locked})
}

// forwardControl 处理 forwardctl@webssh 请求，返回应答的内容。
func (e *Exit) forwardControl(payload []byte) []byte {
	reply := func(r forwardCtlReply) []byte {
		b, _ := json.Marshal(r)
		return b
	}
	var q forwardCtl
	if err := ssh.Unmarshal(payload, &q); err != nil || (q.Action != forwardStart && q.Action != forwardStop) || !validForwardID(q.ID) {
		return reply(forwardCtlReply{Error: "BAD_REQUEST"})
	}
	p := e.PeerForwards
	if !e.forwardsAllowed() || p.Start == nil || p.Stop == nil {
		e.forwardsDenied(q.Action, q.ID, q.From)
		return reply(forwardCtlReply{Error: forwardsDisabled})
	}
	if q.Action == forwardStop {
		return reply(forwardCtlReply{Stopped: p.Stop(q.ID, q.From)})
	}
	listen, ferr := p.Start(q.ID, q.From)
	if ferr != nil {
		code := ferr.Code
		if code == "" {
			code = "FORWARD_FAILED"
		}
		return reply(forwardCtlReply{Error: code, Message: ferr.Message})
	}
	return reply(forwardCtlReply{Listen: listen})
}

// Forwards 列出指定节点上的端口转发，返回它给的 JSON 数组；locked 表示它的保险库锁着，
// 这时数组里只有正在运行的。from 是本机自报的节点 ID，对端只用来记日志。
// 对端版本太旧返回 ErrForwardsUnsupported，没有允许返回 ErrForwardsDisabled。
func (d *Dialer) Forwards(ctx context.Context, nodeID, from string) (forwards []byte, locked bool, err error) {
	var reply forwardsReply
	err = d.request(ctx, nodeID, 8, ErrForwardsUnsupported, forwardsRequest, func(int) ([]byte, error) {
		return ssh.Marshal(&forwardsQuery{From: from}), nil
	}, nil, &reply)
	if err != nil {
		return nil, false, err
	}
	switch reply.Error {
	case "":
	case forwardsDisabled:
		return nil, false, ErrForwardsDisabled
	default:
		return nil, false, &TargetError{Reason: reply.Error}
	}
	if len(reply.Forwards) == 0 {
		return []byte("[]"), reply.Locked, nil
	}
	return reply.Forwards, reply.Locked, nil
}

// StartForward 让指定的节点启动它的一条转发，返回它监听的地址。
// 没能启动时返回 *ForwardCtlError，里面是对端的错误码和原因。
func (d *Dialer) StartForward(ctx context.Context, nodeID, id, from string) (listen string, err error) {
	reply, err := d.forwardCtl(ctx, nodeID, forwardCtl{ID: id, Action: forwardStart, From: from})
	return reply.Listen, err
}

// StopForward 让指定的节点停止它的一条转发，返回它在这之前是不是在运行。
func (d *Dialer) StopForward(ctx context.Context, nodeID, id, from string) (stopped bool, err error) {
	reply, err := d.forwardCtl(ctx, nodeID, forwardCtl{ID: id, Action: forwardStop, From: from})
	return reply.Stopped, err
}

func (d *Dialer) forwardCtl(ctx context.Context, nodeID string, q forwardCtl) (forwardCtlReply, error) {
	var reply forwardCtlReply
	err := d.request(ctx, nodeID, 8, ErrForwardsUnsupported, forwardCtlRequest, func(int) ([]byte, error) {
		return ssh.Marshal(&q), nil
	}, nil, &reply)
	if err != nil {
		return reply, err
	}
	switch reply.Error {
	case "":
		return reply, nil
	case forwardsDisabled:
		return reply, ErrForwardsDisabled
	}
	return reply, &ForwardCtlError{Code: reply.Error, Message: reply.Message}
}
