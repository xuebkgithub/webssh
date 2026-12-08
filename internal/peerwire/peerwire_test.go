package peerwire

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestDataRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, Data, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	typ, payload, err := Read(&buf)
	if err != nil || typ != Data || string(payload) != "hello" {
		t.Fatalf("%v %q %v", typ, payload, err)
	}
	if _, _, err := Read(&buf); err != io.EOF {
		t.Fatalf("读完之后应是 EOF: %v", err)
	}
}

func TestEmptyPayload(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, Take, nil); err != nil {
		t.Fatal(err)
	}
	typ, payload, err := Read(&buf)
	if err != nil || typ != Take || len(payload) != 0 {
		t.Fatalf("%v %q %v", typ, payload, err)
	}
}

func TestJSONRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	in := Hello{Base: 1 << 40, Control: true, Controlled: true, Cols: 120, Rows: 30, Title: "web-1", Kind: "local", Notice: "正在重新接上"}
	if err := WriteJSON(&buf, TypeHello, in); err != nil {
		t.Fatal(err)
	}
	typ, payload, err := Read(&buf)
	if err != nil || typ != TypeHello {
		t.Fatalf("%v %v", typ, err)
	}
	var out Hello
	if err := Decode(payload, &out); err != nil || out != in {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestEachMessageRoundTrips(t *testing.T) {
	cases := []struct {
		typ Type
		in  any
		out any
	}{
		{TypeAck, Ack{Offset: 123456789012}, &Ack{}},
		{TypeResize, Size{Cols: 100, Rows: 40}, &Size{}},
		{TypeSize, Size{Cols: 90, Rows: 20}, &Size{}},
		{TypeControl, Control{You: false, Held: true}, &Control{}},
		{TypeNotice, Notice{Text: ""}, &Notice{}},
		{TypeExit, Exit{Code: -1, Error: "连接中断"}, &Exit{}},
		{TypeGone, Gone{Reason: ReasonDisabled}, &Gone{}},
	}
	for _, c := range cases {
		var buf bytes.Buffer
		if err := WriteJSON(&buf, c.typ, c.in); err != nil {
			t.Fatal(err)
		}
		typ, payload, err := Read(&buf)
		if err != nil || typ != c.typ {
			t.Fatalf("%v %v", typ, err)
		}
		if err := Decode(payload, c.out); err != nil {
			t.Fatalf("类型 %d: %v", c.typ, err)
		}
	}
}

func TestOversizedFrameRejected(t *testing.T) {
	if err := Write(io.Discard, Data, make([]byte, Max+1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("写超长的帧应报错: %v", err)
	}
	// 对端声称长度超过上限：不分配、不读内容，直接报错。
	head := []byte{byte(Data), 0x7f, 0xff, 0xff, 0xff}
	if _, _, err := Read(bytes.NewReader(head)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("读超长的帧应报错: %v", err)
	}
}

func TestMaxSizedFrameAccepted(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, Data, make([]byte, Max)); err != nil {
		t.Fatal(err)
	}
	if _, payload, err := Read(&buf); err != nil || len(payload) != Max {
		t.Fatalf("%d %v", len(payload), err)
	}
}

func TestTruncatedFrame(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, Data, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	whole := buf.Bytes()
	for _, cut := range []int{2, 7} { // 断在帧头里、断在内容里
		if _, _, err := Read(bytes.NewReader(whole[:cut])); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("截断在 %d 应是 ErrUnexpectedEOF: %v", cut, err)
		}
	}
}

func TestUnknownTypeIsReadable(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, Type(200), []byte("future")); err != nil {
		t.Fatal(err)
	}
	if err := Write(&buf, Data, []byte("x")); err != nil {
		t.Fatal(err)
	}
	// 不认识的类型照常读出来，由调用方跳过；后面的帧不受影响。
	typ, _, err := Read(&buf)
	if err != nil || typ != Type(200) {
		t.Fatalf("%v %v", typ, err)
	}
	if typ, payload, err := Read(&buf); err != nil || typ != Data || string(payload) != "x" {
		t.Fatalf("%v %q %v", typ, payload, err)
	}
}

func TestDecodeBadJSON(t *testing.T) {
	var h Hello
	if err := Decode([]byte("{"), &h); err == nil {
		t.Fatal("坏的内容应报错")
	}
}
