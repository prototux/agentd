package procscan

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// fakeProc writes a minimal /proc/<pid> with stat, cmdline and a cwd link.
func fakeProc(t *testing.T, root string, pid int, comm string, start string, args ...string) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stat := strconv.Itoa(pid) + " (" + comm + ") S 1 1 1 0 -1 4194560 100 0 0 0 1 1 0 0 20 0 1 0 " + start + " 1000 100\n"
	os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644)
	cmd := ""
	for _, a := range args {
		cmd += a + "\x00"
	}
	os.WriteFile(filepath.Join(dir, "cmdline"), []byte(cmd), 0o644)
	os.Symlink("/work/"+comm, filepath.Join(dir, "cwd"))
}

func TestStartTimeAndAlive(t *testing.T) {
	root := t.TempDir()
	fakeProc(t, root, 42, "my (odd) name", "4241617", "claude")
	s := Scanner{Root: root}
	if st, ok := s.StartTime(42); !ok || st != "4241617" {
		t.Fatalf("StartTime = %q %v", st, ok)
	}
	if !s.Alive(42, "4241617") || !s.Alive(42, "") {
		t.Fatal("should be alive")
	}
	if s.Alive(42, "1") {
		t.Fatal("reused pid must not count as alive")
	}
	if s.Alive(43, "") {
		t.Fatal("missing pid")
	}
}

func TestFindMatchesArgvNotComm(t *testing.T) {
	root := t.TempDir()
	fakeProc(t, root, 1, "claude", "10", "/opt/claude-code/bin/claude", "--resume", "abc")
	fakeProc(t, root, 2, "claude", "11", "ugrep", "-G", "x") // a helper with comm "claude"
	fakeProc(t, root, 3, "node", "12", "node", "/usr/bin/pi", "--session", "s1")
	s := Scanner{Root: root}
	claude := s.Find(func(a []string) bool { return Program(a) == "claude" })
	if len(claude) != 1 || claude[0].PID != 1 || Flag(claude[0].Args, "--resume", "-r") != "abc" || claude[0].Cwd != "/work/claude" {
		t.Fatalf("claude = %+v", claude)
	}
	pi := s.Find(func(a []string) bool { return Program(a) == "pi" })
	if len(pi) != 1 || Flag(pi[0].Args, "--session") != "s1" {
		t.Fatalf("pi = %+v", pi)
	}
}

func TestRealSelf(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc")
	}
	if !Default.Alive(os.Getpid(), "") {
		t.Fatal("this process should be alive")
	}
}
