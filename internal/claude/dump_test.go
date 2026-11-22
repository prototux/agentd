package claude

import (
	"os"
	"testing"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/jsonl"
)

// TestDump prints the messages of a transcript (DUMP=<path> go test -run TestDump -v).
func TestDump(t *testing.T) {
	path := os.Getenv("DUMP")
	if path == "" {
		t.Skip("DUMP not set")
	}
	lines, _, err := (&jsonl.Tailer{Path: path}).Next()
	if err != nil {
		t.Fatal(err)
	}
	p := NewParser("x")
	for _, l := range lines {
		for _, m := range p.Feed(l) {
			b, _ := event.Encode(m, 0)
			s := string(b)
			if len(s) > 160 {
				s = s[:160]
			}
			t.Log(s)
		}
	}
}
