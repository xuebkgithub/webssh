package clienttoken

import (
	"reflect"
	"strings"
	"testing"
)

func TestTokenRoundTrip(t *testing.T) {
	in := Token{Client: "c-1", Secret: "sek", HostFP: "SHA256:abc", Gate: "g-1",
		RelayURL: "wss://r.example", RelayPin: "sha256:x", RelayHeaders: map[string]string{"A": "b"},
		RelayToken: "rt", RelayTokenID: "ri"}
	s := Encode(in)
	if !strings.HasPrefix(s, "wsc1.") {
		t.Fatalf("前缀不对: %s", s)
	}
	out, err := Decode(s)
	if err != nil || !reflect.DeepEqual(in, out) {
		t.Fatalf("got %+v err %v", out, err)
	}
	min := Token{Client: "c", Secret: "k", HostFP: "h"}
	out, err = Decode(Encode(min))
	if err != nil || !reflect.DeepEqual(min, out) {
		t.Fatalf("min: %+v %v", out, err)
	}
}

func TestTokenDecodeErrors(t *testing.T) {
	cases := map[string]string{
		"noprefix": "xyz.eyJjIjoiYSJ9",
		"badb64":   "wsc1.!!!SECRETINPUT",
		"badjson":  "wsc1.bm90anNvbg",
		"missing":  "wsc1." + strings.TrimPrefix(Encode(Token{Client: "c", Secret: "k"}), "wsc1."),
		"empty":    "",
	}
	for name, in := range cases {
		_, err := Decode(in)
		if err == nil {
			t.Errorf("%s: 应报错", name)
			continue
		}
		if in != "" && strings.Contains(err.Error(), in) {
			t.Errorf("%s: 错误信息含原文: %v", name, err)
		}
		if strings.Contains(err.Error(), "SECRETINPUT") {
			t.Errorf("%s: 错误信息含输入片段", name)
		}
	}
}
