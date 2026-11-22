package inject

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRealTmux types into a pane of a private tmux server (its own TMUX_TMPDIR, never the user's
// server) running cat, and checks what cat received.
func TestRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("no tmux")
	}
	dir, err := os.MkdirTemp("/tmp", "agt") // the socket path must stay short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	t.Setenv("TMUX_TMPDIR", dir)
	t.Setenv("TMUX", "")
	out := filepath.Join(dir, "out.txt")
	if b, err := exec.Command("tmux", "new-session", "-d", "-s", SessionPrefix+"test", "-x", "120", "-y", "20", "/bin/sh", "-c", "stty -echo; cat > "+out).CombinedOutput(); err != nil {
		t.Fatalf("new-session: %v %s", err, b)
	}
	defer exec.Command("tmux", "kill-server").Run()

	tm := &Tmux{}
	var pane Pane
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		tm.panes = nil // no cache
		if panes := tm.Panes(); len(panes) == 1 {
			pane = panes[0]
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no pane")
		}
	}
	if p, ok := tm.PaneFor(pane.PID); !ok || p.ID != pane.ID || p.Session != SessionPrefix+"test" {
		t.Fatalf("PaneFor(%d) = %+v %v", pane.PID, p, ok)
	}
	if err := tm.SendText(pane, "say hi"); err != nil {
		t.Fatal(err)
	}
	if err := tm.SendText(pane, "line one\nline two"); err != nil {
		t.Fatal(err)
	}
	// tmux parses its arguments: a leading '-' must not be an option, a trailing ';' must stay.
	for _, text := range []string{"- fix the failing test", "-tx", "run make;", `a\;`} {
		if err := tm.SendText(pane, text); err != nil {
			t.Fatalf("%q: %v", text, err)
		}
	}
	want := "say hi\nline one\nline two\n- fix the failing test\n-tx\nrun make;\na\\;\n"
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(out)
		got := strings.ReplaceAll(string(b), "\r", "")
		if got == want {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cat got %q, want %q", got, want)
		}
	}
}
