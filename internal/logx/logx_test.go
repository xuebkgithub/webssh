package logx

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHandlerFormatsComponentAndAttrs(t *testing.T) {
	s, err := Open("", nil)
	if err != nil {
		t.Fatal(err)
	}
	log := Component(s.Logger(), "connect")
	log.Info("连接成功", "asset", "a1", "took", 1500*time.Millisecond, "err", errors.New("x y"))
	s.Logger().Warn("没有模块")

	got, last := s.Since(0, "", "")
	if len(got) != 2 || last != 2 {
		t.Fatalf("got %d entries, last %d", len(got), last)
	}
	if got[0].Component != "connect" || got[0].Level != "info" || got[0].Msg != `连接成功 asset=a1 took=1.5s err="x y"` {
		t.Fatalf("unexpected entry: %+v", got[0])
	}
	if got[1].Component != "agent" || got[1].Level != "warn" {
		t.Fatalf("unexpected entry: %+v", got[1])
	}
}

func TestSinceFilters(t *testing.T) {
	s, _ := Open("", nil)
	a, b := Component(s.Logger(), "a"), Component(s.Logger(), "b")
	a.Info("1")
	b.Warn("2")
	a.Error("3")

	if got, _ := s.Since(1, "", ""); len(got) != 2 || got[0].Msg != "2" {
		t.Fatalf("after: %+v", got)
	}
	if got, _ := s.Since(0, "warn", ""); len(got) != 2 {
		t.Fatalf("level: %+v", got)
	}
	if got, last := s.Since(0, "", "b"); len(got) != 1 || last != 3 {
		t.Fatalf("component: %+v last %d", got, last)
	}
}

func TestDebugOnlyInRingWhenVerbose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.log")
	s, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	log := s.Logger()
	log.Debug("隐藏")
	s.SetVerbose(true)
	log.Debug("可见")
	s.Close()

	got, _ := s.Since(0, "", "")
	if len(got) != 1 || got[0].Msg != "可见" || got[0].Level != "debug" {
		t.Fatalf("ring: %+v", got)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "隐藏") || !strings.Contains(string(raw), "DEBUG [agent] 可见") {
		t.Fatalf("file should hold every level:\n%s", raw)
	}
}

func TestRingOverwritesOldest(t *testing.T) {
	s, _ := Open("", nil)
	s.ring = make([]Entry, 3)
	for _, m := range []string{"1", "2", "3", "4", "5"} {
		s.Logger().Info(m)
	}
	got, last := s.Since(0, "", "")
	if last != 5 || len(got) != 3 || got[0].Msg != "3" || got[2].Msg != "5" {
		t.Fatalf("got %+v last %d", got, last)
	}
}

func TestRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.log")
	s, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.MaxSize, s.Keep = 200, 2
	for i := 0; i < 40; i++ {
		s.Logger().Info("一条足够长的日志，用来触发轮转")
	}
	s.Close()

	for _, name := range []string{"agent.log", "agent.log.1", "agent.log.2"} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if fi.Size() > 200 {
			t.Fatalf("%s is %d bytes, over the limit", name, fi.Size())
		}
	}
	if _, err := os.Stat(path + ".3"); err == nil {
		t.Fatal("kept more old files than Keep")
	}
}
