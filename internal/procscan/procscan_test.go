package procscan

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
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

func TestFlagSkipsFlags(t *testing.T) {
	if got := Flag([]string{"claude", "--resume", "--model", "x"}, "--resume"); got != "" {
		t.Fatalf("--resume took the next flag as its value: %q", got)
	}
	if got := Flag([]string{"claude", "--resume", "abc"}, "--resume"); got != "abc" {
		t.Fatal(got)
	}
	if got := Flag([]string{"pi", "--session=f.jsonl"}, "--session"); got != "f.jsonl" {
		t.Fatal(got)
	}
}

func TestRealStarted(t *testing.T) {
	p := Proc{PID: os.Getpid()}
	p.Start, _ = Default.StartTime(p.PID)
	at, ok := Default.Started(p)
	if !ok || time.Since(at) < 0 || time.Since(at) > time.Hour {
		t.Fatalf("this test started at %v (%v)", at, ok)
	}
}

func TestAttribute(t *testing.T) {
	root := t.TempDir()
	boot := time.Now().Add(-24 * time.Hour).Truncate(time.Second)
	os.WriteFile(filepath.Join(root, "stat"), []byte("cpu 1 2 3\nbtime "+strconv.FormatInt(boot.Unix(), 10)+"\n"), 0o644)
	sc := Scanner{Root: root}
	ticks := func(at time.Time) string { return strconv.FormatInt(int64(at.Sub(boot)/time.Second)*clockTicks, 10) }
	start := time.Now().Add(-time.Hour)
	p1 := Proc{PID: 10, Start: ticks(start)}
	p2 := Proc{PID: 11, Start: ticks(start.Add(time.Minute))}
	old := Candidate{ID: "old", Mod: start.Add(-48 * time.Hour)}
	today := Candidate{ID: "today", Mod: start.Add(30 * time.Minute)}
	other := Candidate{ID: "other", Mod: start.Add(40 * time.Minute)}

	if got, ok := sc.Started(p1); !ok || got.Sub(start).Abs() > time.Second {
		t.Fatalf("started %v, want %v", got, start)
	}
	// One process, one session written since it started: exact. The old one is not live.
	m := sc.Attribute([]Proc{p1}, []Candidate{old, today})
	if len(m) != 1 || !m["today"].Exact || m["today"].PID != 10 {
		t.Fatalf("%+v", m)
	}
	// Two sessions written since: both live, neither exact (either may be the process's).
	m = sc.Attribute([]Proc{p1}, []Candidate{old, today, other})
	if len(m) != 2 || m["today"].Exact || m["other"].Exact {
		t.Fatalf("%+v", m)
	}
	// Two processes: nothing is exact.
	m = sc.Attribute([]Proc{p1, p2}, []Candidate{old, today})
	if len(m) != 1 || m["today"].Exact {
		t.Fatalf("%+v", m)
	}
	// Nothing written since the start (pi -r picked an old session and waits): the newest counts as
	// live, not exact.
	m = sc.Attribute([]Proc{p1}, []Candidate{old})
	if len(m) != 1 || m["old"].Exact {
		t.Fatalf("%+v", m)
	}
}
