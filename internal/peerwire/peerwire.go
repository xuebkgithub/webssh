// Package peerwire 是"接入另一台 Agent 上的终端会话"时，两台 Agent 之间那条流上的帧。
//
// 流是隧道里的一条 attach@webssh 通道：一头是提供会话的 Agent 的主进程，另一头是接入一方的
// 会话进程。帧的外形和远程终端的一样（1 字节类型、4 字节长度、内容），类型另编号。
// 约定见 docs/接口与协议.md 的"接入会话的帧"一节。
//
//	提供的一方发：hello（第一帧）、data（输出）、control、size、notice、exit、gone
//	接入的一方发：data（键盘输入）、ack、resize、take
//
// data 的内容是原始字节，其余帧的内容是 JSON。不认识的类型由读的一方跳过。
package peerwire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Type 是帧的类型。
type Type byte

const (
	TypeHello   Type = 1  // Hello
	Data        Type = 2  // 原始字节
	TypeAck     Type = 3  // Ack
	TypeResize  Type = 4  // Size：接入的一方要把终端调成这个尺寸
	Take        Type = 5  // 没有内容：接管控制
	TypeControl Type = 6  // Control
	TypeSize    Type = 7  // Size：终端现在的尺寸
	TypeNotice  Type = 8  // Notice
	TypeExit    Type = 9  // Exit
	TypeGone    Type = 10 // Gone
)

// Max 是一帧内容的上限。
const Max = 64 << 10

// ErrTooLarge 表示一帧的内容超过了上限。
var ErrTooLarge = errors.New("peerwire: 帧太大")

// Hello 是提供的一方在流上发的第一帧。
type Hello struct {
	// Base 是接下来输出的绝对偏移。比接入时要求的偏移大，说明中间有输出已被覆盖。
	Base int64 `json:"base"`
	// Control 是接入的一方现在是不是控制端；Controlled 是会话有没有控制端。
	Control    bool `json:"control"`
	Controlled bool `json:"controlled"`
	Cols       int  `json:"cols"`
	Rows       int  `json:"rows"`
	// Title、Kind 是会话在提供一方的标题和种类。
	Title string `json:"title,omitempty"`
	Kind  string `json:"kind,omitempty"`
	// Notice 是会话当前的提示，没有时为空。
	Notice string `json:"notice,omitempty"`
}

// Ack 是接入的一方已经收到的绝对偏移，提供的一方据此做流量控制。
type Ack struct {
	Offset int64 `json:"offset"`
}

// Size 是终端的尺寸。
type Size struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

// Control 是角色变化：You 是接入的一方是不是控制端，Held 是会话有没有控制端。
type Control struct {
	You  bool `json:"you"`
	Held bool `json:"held"`
}

// Notice 是会话的提示变了，Text 为空表示提示已消除。
type Notice struct {
	Text string `json:"text"`
}

// Exit 是会话结束。Error 非空时是连接中断而不是正常退出。
type Exit struct {
	Code  int    `json:"code"`
	Error string `json:"error,omitempty"`
}

// Gone 是提供的一方不再提供这条流，之后它会关闭通道。
type Gone struct {
	Reason string `json:"reason"`
}

// Gone 的原因，也用作拒绝通道时的原因。
const (
	// ReasonDisabled：提供的一方关掉了放行的开关。不要再试。
	ReasonDisabled = "PEER_SESSIONS_DISABLED"
	// ReasonSessionGone：会话已经不存在，或者不对其他 Agent 可见。不要再试。
	ReasonSessionGone = "SESSION_GONE"
	// ReasonSlow：接入的一方处理太慢被断开。可以按偏移重新接上。
	ReasonSlow = "SLOW_CONSUMER"
)

// Write 写出一帧。调用方保证同一时刻只有一个 goroutine 在写。
func Write(w io.Writer, typ Type, payload []byte) error {
	if len(payload) > Max {
		return fmt.Errorf("%w（%d 字节）", ErrTooLarge, len(payload))
	}
	buf := make([]byte, 5+len(payload))
	buf[0] = byte(typ)
	binary.BigEndian.PutUint32(buf[1:], uint32(len(payload)))
	copy(buf[5:], payload)
	_, err := w.Write(buf)
	return err
}

// WriteJSON 写出一帧，内容是 v 的 JSON。
func WriteJSON(w io.Writer, typ Type, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return Write(w, typ, b)
}

// Read 读一帧。流在两帧之间结束返回 io.EOF，在一帧中间结束返回 io.ErrUnexpectedEOF。
func Read(r io.Reader) (Type, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n > Max {
		return 0, nil, fmt.Errorf("%w（%d 字节）", ErrTooLarge, n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return Type(head[0]), payload, nil
}

// Decode 把一帧的内容解成 v。
func Decode(payload []byte, v any) error {
	return json.Unmarshal(payload, v)
}
