package jsonl

import (
	"os"
	"path/filepath"
	"testing"
)

func appendFile(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func TestTailerBuffersPartialLines(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.jsonl")
	appendFile(t, p, "{\"a\":1}\n{\"b\"")
	tl := &Tailer{Path: p}
	lines, reset, err := tl.Next()
	if err != nil || reset || len(lines) != 1 || string(lines[0]) != `{"a":1}` {
		t.Fatalf("first: %q %v %v", lines, reset, err)
	}
	appendFile(t, p, ":2}\n\n")
	lines, _, _ = tl.Next()
	if len(lines) != 1 || string(lines[0]) != `{"b":2}` {
		t.Fatalf("second: %q", lines)
	}
	lines, _, _ = tl.Next()
	if len(lines) != 0 {
		t.Fatalf("nothing new: %q", lines)
	}
}

func TestTailerResetsOnTruncation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.jsonl")
	appendFile(t, p, "{\"a\":1}\n{\"a\":2}\n")
	tl := &Tailer{Path: p}
	tl.Next()
	os.WriteFile(p, []byte("{\"c\":3}\n"), 0o600)
	lines, reset, _ := tl.Next()
	if !reset || len(lines) != 1 || string(lines[0]) != `{"c":3}` {
		t.Fatalf("got %q reset=%v", lines, reset)
	}
}

func TestHeadAndTail(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.jsonl")
	appendFile(t, p, "11111\n22222\n33333\n44")
	head, _ := ReadHead(p, 9)
	if len(head) != 1 || string(head[0]) != "11111" {
		t.Fatalf("head %q", head)
	}
	tail, _ := ReadTail(p, 10)
	if len(tail) != 1 || string(tail[0]) != "33333" {
		t.Fatalf("tail %q", tail)
	}
	all, _ := ReadTail(p, 1000)
	if len(all) != 3 {
		t.Fatalf("all %q", all)
	}
}

func TestTailerLimitAndReplacedFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.jsonl")
	os.WriteFile(p, []byte("{\"a\":1}\n{\"a\":2}\n{\"a\":3}\n"), 0o600)
	tl := &Tailer{Path: p, Limit: 8}
	if lines, _, _ := tl.Next(); len(lines) != 1 || string(lines[0]) != `{"a":1}` {
		t.Fatalf("limited read %q", lines)
	}
	if lines, _, _ := tl.Next(); len(lines) != 2 {
		t.Fatalf("rest %q", lines)
	}
	// Replaced by a file of the same size: a reset, not a read from the old offset.
	tmp := p + ".new"
	os.WriteFile(tmp, []byte("{\"b\":1}\n{\"b\":2}\n{\"b\":3}\n"), 0o600)
	os.Rename(tmp, p)
	lines, reset, _ := tl.Next()
	if !reset || len(lines) != 3 || string(lines[0]) != `{"b":1}` {
		t.Fatalf("replaced: reset %v, %q", reset, lines)
	}
}

func TestEachStreamsAndReportsReset(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.jsonl")
	appendFile(t, p, "{\"a\":1}\n{\"b\":2}\n{\"c\"")
	resets := 0
	var got []string
	tl := &Tailer{Path: p, OnReset: func() { resets++; got = nil }}
	collect := func(line []byte) { got = append(got, string(line)) }
	if reset, err := tl.Each(collect); err != nil || reset || len(got) != 2 {
		t.Fatalf("first: %q %v %v", got, reset, err)
	}
	// Replaced by a shorter file: OnReset runs before the new file's lines.
	os.WriteFile(p, []byte("{\"z\":0}\n"), 0o600)
	if reset, _ := tl.Each(collect); !reset || resets != 1 || len(got) != 1 || got[0] != `{"z":0}` {
		t.Fatalf("after reset: %q %v %d", got, reset, resets)
	}
}
