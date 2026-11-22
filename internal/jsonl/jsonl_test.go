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
