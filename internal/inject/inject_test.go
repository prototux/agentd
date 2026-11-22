package inject

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/procscan"
)

// fakeStat writes /proc/<pid>/stat with a parent pid, a process group, a controlling terminal and
// that terminal's foreground group.
func fakeStat(t *testing.T, root string, pid, ppid, pgrp int, tty uint64, fg int) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	os.MkdirAll(dir, 0o755)
	stat := fmt.Sprintf("%d (x y) S %d %d %d %d %d 4194560 100 0 0 0 1 1 0 0 20 0 1 0 555 1000 100\n", pid, ppid, pgrp, pgrp, tty, fg)
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
}

type call struct {
	stdin string
	args  []string
}

const (
	pts1 = 136<<8 | 1 // /dev/pts/1, the pane's terminal
	pts9 = 136<<8 | 9 // another terminal
)

func fakeTmux(t *testing.T, panes string) (*Tmux, *[]call) {
	root := t.TempDir()
	fakeStat(t, root, 300, 200, 300, pts1, 300) // claude under the pane's shell, in the foreground
	fakeStat(t, root, 200, 100, 200, pts1, 300) // the pane's shell
	fakeStat(t, root, 100, 1, 100, 0, -1)
	fakeStat(t, root, 400, 1, 400, pts9, 400)   // not in tmux
	fakeStat(t, root, 500, 200, 500, pts1, 200) // stopped (Ctrl-Z): the shell has the foreground
	fakeStat(t, root, 600, 200, 600, pts9, 600) // in an xterm started from the pane's shell
	var calls []call
	tm := &Tmux{Proc: procscan.Scanner{Root: root}, Run: func(stdin []byte, args ...string) ([]byte, error) {
		calls = append(calls, call{string(stdin), args})
		if args[0] == "list-panes" {
			return []byte(panes), nil
		}
		return nil, nil
	}, TTYDev: func(path string) (uint64, bool) {
		return map[string]uint64{"/dev/pts/1": pts1, "/dev/pts/9": pts9}[path], path == "/dev/pts/1" || path == "/dev/pts/9"
	}}
	return tm, &calls
}

func TestPaneForAncestor(t *testing.T) {
	tm, _ := fakeTmux(t, "%1\t200\tagentd-claude-ab12\t0\t/dev/pts/1\n%2\t999\twork\t1\t/dev/pts/2\n")
	p, ok := tm.PaneFor(300)
	if !ok || p.ID != "%1" || p.Session != "agentd-claude-ab12" || p.TTY != "/dev/pts/1" {
		t.Fatalf("%+v %v", p, ok)
	}
	if _, ok := tm.PaneFor(400); ok {
		t.Fatal("process outside tmux mapped to a pane")
	}
	if _, ok := tm.PaneFor(0); ok {
		t.Fatal("pid 0 mapped")
	}
	if _, ok := tm.PaneFor(500); ok {
		t.Fatal("stopped process mapped: keys would go to the shell")
	}
	if _, ok := tm.PaneFor(600); ok {
		t.Fatal("process on another terminal mapped: keys would go to the pane's program")
	}
}

func TestSendTextAndInterrupt(t *testing.T) {
	tm, calls := fakeTmux(t, "")
	if err := tm.SendText(Pane{ID: "%1", InMode: true}, "say hi\n"); err != nil {
		t.Fatal(err)
	}
	want := []string{"send-keys -t %1 -X cancel", "send-keys -t %1 -l -- say hi", "send-keys -t %1 Enter"}
	check(t, *calls, want)

	*calls = nil
	if err := tm.SendText(Pane{ID: "%2"}, "line one\nline two"); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 3 || (*calls)[0].args[0] != "load-buffer" || (*calls)[0].stdin != "line one\nline two" ||
		(*calls)[1].args[0] != "paste-buffer" || !strings.Contains(strings.Join((*calls)[1].args, " "), "-p") ||
		(*calls)[1].args[4] != (*calls)[0].args[2] {
		t.Fatalf("multi-line: %+v", *calls)
	}

	*calls = nil
	if err := tm.Interrupt(Pane{ID: "%3"}); err != nil {
		t.Fatal(err)
	}
	check(t, *calls, []string{"send-keys -t %3 Escape"})
	if err := tm.SendText(Pane{ID: "%3"}, "  \n"); err == nil {
		t.Fatal("empty text sent")
	}
}

func check(t *testing.T, calls []call, want []string) {
	t.Helper()
	if len(calls) != len(want) {
		t.Fatalf("calls %+v, want %v", calls, want)
	}
	for i, c := range calls {
		if got := strings.Join(c.args, " "); got != want[i] {
			t.Errorf("call %d: %q, want %q", i, got, want[i])
		}
	}
}

func TestInboxWireFormat(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan []string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var lines []string
		sc := bufio.NewScanner(c)
		for sc.Scan() {
			lines = append(lines, sc.Text())
		}
		got <- lines
	}()
	if err := Inbox(sock, "tok", "say hi"); err != nil {
		t.Fatal(err)
	}
	lines := <-got
	if len(lines) != 2 || lines[0] != `{"token":"tok","type":"auth"}` {
		t.Fatalf("%q", lines)
	}
	var m struct {
		MsgV     int    `json:"msgV"`
		MsgID    string `json:"msg_id"`
		Type     string `json:"type"`
		Priority string `json:"priority"`
		Message  struct{ Role, Content string }
	}
	if err := json.Unmarshal([]byte(lines[1]), &m); err != nil || m.MsgV != 1 || m.Type != "user" || m.Priority != "next" ||
		m.Message.Role != "user" || m.Message.Content != "say hi" || len(m.MsgID) != 36 {
		t.Fatalf("%s %v", lines[1], err)
	}
	if err := Inbox(filepath.Join(t.TempDir(), "none.sock"), "", "x"); err == nil {
		t.Fatal("dial of a missing socket succeeded")
	}
}

func TestPeerToken(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "42.abc.key"), []byte(`{"peerToken":"secret","procStart":"77"}`), 0o600)
	if tok, err := PeerToken(dir, 42, "77"); err != nil || tok != "secret" {
		t.Fatalf("%q %v", tok, err)
	}
	if _, err := PeerToken(dir, 42, "78"); err == nil {
		t.Fatal("token of a reused pid accepted")
	}
	if _, err := PeerToken(dir, 43, ""); err == nil {
		t.Fatal("missing key accepted")
	}
}

func TestStopQueue(t *testing.T) {
	now := time.Now()
	q := StopQueue{TTL: time.Minute, Now: func() time.Time { return now }}
	if text, _ := q.Pop("s"); text != "" {
		t.Fatal("empty queue popped text")
	}
	q.Push("s", "one")
	q.Push("s", "two")
	if q.Len("s") != 2 {
		t.Fatal(q.Len("s"))
	}
	if got, stale := q.Pop("s"); got != "one\n\ntwo" || stale != 0 {
		t.Fatalf("%q %d", got, stale)
	}
	if q.Len("s") != 0 {
		t.Fatal("not emptied")
	}
	// An old prompt (the turn was interrupted, the session resumed days later) is dropped.
	q.Push("s", "deploy to prod now")
	now = now.Add(2 * time.Minute)
	q.Push("s", "fresh")
	if got, stale := q.Pop("s"); got != "fresh" || stale != 1 {
		t.Fatalf("%q %d", got, stale)
	}
	q.Push("s", "x")
	if q.Clear("s") != 1 || q.Len("s") != 0 {
		t.Fatal("not cleared")
	}
}
