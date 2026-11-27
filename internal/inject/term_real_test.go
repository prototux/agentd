package inject

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/procscan"
	"github.com/prototux/agentd/internal/ptyrelay"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// startRelay runs script under a real pty relay (this test process is the relay, as "agentd claude"
// would be) and waits for its socket.
func startRelay(t *testing.T, script string) (term *Term, out *syncBuffer, done chan int) {
	t.Helper()
	dir := t.TempDir()
	stdin, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close(); stdin.Close() })
	out, done = &syncBuffer{}, make(chan int, 1)
	go func() { done <- ptyrelay.Run([]string{"/bin/sh", "-c", script}, dir, stdin, out, out) }()
	sock := ptyrelay.SocketPath(dir, os.Getpid())
	for i := 0; ; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if i > 200 {
			t.Fatalf("no relay socket; output %q", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	return &Term{Dir: dir}, out, done
}

func waitFor(t *testing.T, out *syncBuffer, want string) {
	t.Helper()
	for i := 0; i < 300; i++ {
		if strings.Contains(out.String(), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("output %q lacks %q", out.String(), want)
}

func TestRelayTypesAsTheUser(t *testing.T) {
	term, out, done := startRelay(t, `printf 'ready\n'; read a; echo "got:$a"; read b; echo "got2:$b"`)
	waitFor(t, out, "ready")

	// The agent is the relay's child: RelayFor walks up to this process's socket, and the shell is in
	// the foreground of the pty.
	pid := 0
	for _, p := range childPIDs(t) {
		pid = p
	}
	r, ok := term.RelayFor(pid)
	if !ok || !strings.HasPrefix(r.TTY, "/dev/pts/") {
		t.Fatalf("RelayFor(%d) = %+v, %v", pid, r, ok)
	}
	if rs := term.Relays(); len(rs) != 1 || rs[0].PID != pid || len(rs[0].Args) != 3 || rs[0].Args[0] != "/bin/sh" {
		t.Fatalf("Relays() = %+v", rs)
	}
	if err := term.SendText(r, "hello world", 10*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitFor(t, out, "got:hello world")

	// Without bracketed paste turned on, several lines are refused rather than submitted one by one.
	if err := term.SendText(r, "one\ntwo", 0); err == nil || !strings.Contains(err.Error(), "bracketed paste") {
		t.Fatalf("multi-line without paste mode: %v", err)
	}
	if err := term.SendText(r, "bye", 0); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d, output %q", code, out.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not end with its agent")
	}
	if !strings.Contains(out.String(), "got2:bye") {
		t.Fatalf("output %q", out.String())
	}
}

func TestRelayPastesSeveralLines(t *testing.T) {
	// Turning bracketed paste on is what Claude Code and pi do; the shell here just reads the bytes.
	term, out, _ := startRelay(t, `printf '\033[?2004hready\n'; read a; read b; echo "lines:$a|$b"`)
	waitFor(t, out, "ready")
	pid := 0
	for _, p := range childPIDs(t) {
		pid = p
	}
	r, ok := term.RelayFor(pid)
	if !ok {
		t.Fatal("no relay")
	}
	if err := term.SendText(r, "one\ntwo", 0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, out, "lines:\x1b[200~one|two\x1b[201~")
}

// childPIDs lists this process's children (the relays' agents).
func childPIDs(t *testing.T) []int {
	t.Helper()
	var out []int
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		if pid, err := strconv.Atoi(e.Name()); err == nil && procscan.Default.Parent(pid) == os.Getpid() {
			out = append(out, pid)
		}
	}
	if len(out) == 0 {
		t.Fatal("no child process")
	}
	return out
}
