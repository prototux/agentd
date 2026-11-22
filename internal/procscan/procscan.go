// Package procscan answers "is this process still the one that wrote that record?" and lists coding
// agent processes from /proc (Linux only), for sessions that no registry or hook reports.
package procscan

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// clockTicks is USER_HZ, the unit of /proc/<pid>/stat's start time: 100 on every Linux architecture
// agentd targets (Go cannot call sysconf without cgo).
const clockTicks = 100

// Proc is one process.
type Proc struct {
	PID  int
	Args []string // argv
	Cwd  string   // empty when unreadable
	// Start is field 22 of /proc/<pid>/stat (start time in clock ticks since boot), as a string, the
	// way Claude Code's session registry stores it in procStart.
	Start string
}

// Scanner reads a procfs mount; Root is "/proc" unless a test points it elsewhere.
type Scanner struct{ Root string }

// Default scans the real /proc.
var Default = Scanner{Root: "/proc"}

// stat returns the fields of /proc/<pid>/stat after the command name, so f[0] is field 3 (state).
func (s Scanner) stat(pid int) ([]string, bool) {
	b, err := os.ReadFile(filepath.Join(s.Root, strconv.Itoa(pid), "stat"))
	if err != nil {
		return nil, false
	}
	// comm (field 2) is in parentheses and may contain spaces: count fields after the last ')'.
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return nil, false
	}
	return strings.Fields(string(b[i+1:])), true
}

// Parent returns the parent pid (field 4 of /proc/<pid>/stat), or 0.
func (s Scanner) Parent(pid int) int {
	f, ok := s.stat(pid)
	if !ok || len(f) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(f[1])
	return ppid
}

// Terminal describes a process's controlling terminal (fields 5, 7 and 8 of /proc/<pid>/stat).
type Terminal struct {
	PGroup     int    // the process's group
	TTY        uint64 // device number of the controlling terminal, 0 when none
	Foreground int    // the terminal's foreground process group, -1 when none
}

// Terminal returns the terminal fields of a process, or ok=false when it does not exist.
func (s Scanner) Terminal(pid int) (Terminal, bool) {
	f, ok := s.stat(pid)
	if !ok || len(f) < 6 {
		return Terminal{}, false
	}
	pg, err1 := strconv.Atoi(f[2])
	tty, err2 := strconv.ParseUint(f[4], 10, 64)
	fg, err3 := strconv.Atoi(f[5])
	if err1 != nil || err2 != nil || err3 != nil {
		return Terminal{}, false
	}
	return Terminal{PGroup: pg, TTY: tty, Foreground: fg}, true
}

// DevMajorMinor splits a Linux device number, as /proc/<pid>/stat's tty_nr and stat(2)'s st_rdev
// encode it, into major and minor.
func DevMajorMinor(dev uint64) (major, minor uint64) {
	major = (dev>>8)&0xfff | (dev>>32)&^0xfff
	minor = dev&0xff | (dev>>12)&^0xff
	return major, minor
}

// StartTime returns field 22 of /proc/<pid>/stat, or ok=false when the process does not exist.
func (s Scanner) StartTime(pid int) (string, bool) {
	f, ok := s.stat(pid)
	// After ')' come field 3 (state) onwards, so field 22 is f[19].
	if !ok || len(f) < 20 {
		return "", false
	}
	return f[19], true
}

// Alive reports whether pid runs and, when procStart is set, is the same process (not a reused pid).
func (s Scanner) Alive(pid int, procStart string) bool {
	if pid <= 0 {
		return false
	}
	st, ok := s.StartTime(pid)
	if !ok {
		return false
	}
	return procStart == "" || st == procStart
}

// Find lists the processes whose argv matches.
func (s Scanner) Find(match func(args []string) bool) []Proc {
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		return nil
	}
	var out []Proc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join(s.Root, e.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		if !match(args) {
			continue
		}
		p := Proc{PID: pid, Args: args}
		p.Cwd, _ = os.Readlink(filepath.Join(dir, "cwd"))
		p.Start, _ = s.StartTime(pid)
		out = append(out, p)
	}
	return out
}

// Program is the base name of argv[0], or of the script when argv[0] is an interpreter (node, bun):
// pi runs as "node /usr/bin/pi". Matching on argv and not on comm matters: Claude Code runs helpers
// (ugrep, ...) whose comm is still "claude".
func Program(args []string) string {
	if len(args) == 0 {
		return ""
	}
	base := filepath.Base(args[0])
	if (base == "node" || base == "bun") && len(args) > 1 && !strings.HasPrefix(args[1], "-") {
		return filepath.Base(args[1])
	}
	return base
}

// Flag returns the value of --name or -n in args ("--name v" or "--name=v"). A following argument that
// starts with '-' is the next flag, not a value ("claude --resume --model x" opens the picker).
func Flag(args []string, names ...string) string {
	for i, a := range args {
		for _, n := range names {
			if a == n && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				return args[i+1]
			}
			if strings.HasPrefix(a, n+"=") {
				return a[len(n)+1:]
			}
		}
	}
	return ""
}

// Started is when a process started (boot time plus its start ticks), ok=false when unknown.
func (s Scanner) Started(p Proc) (time.Time, bool) {
	ticks, err := strconv.ParseInt(p.Start, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	b, err := os.ReadFile(filepath.Join(s.Root, "stat"))
	if err != nil {
		return time.Time{}, false
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			boot, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return time.Time{}, false
			}
			return time.Unix(boot, 0).Add(time.Duration(ticks) * time.Second / clockTicks), true
		}
	}
	return time.Time{}, false
}

// Candidate is a session file a live process may have open.
type Candidate struct {
	ID  string
	Mod time.Time
}

// Match ties a session to a live process. Exact is false when the process cannot be told apart from
// other sessions of its directory: the session counts as live, but nothing may be typed into the
// process on its behalf (it may hold another conversation).
type Match struct {
	Proc
	Exact bool
}

// Attribute ties the sessions of one directory to the live processes of that directory that name no
// session (no --resume or --session-id argument and no registry entry). Every session written since
// the earliest of those processes started may be one of theirs, so all of them count as live: a
// session reported ended would be resumed by a second process, a fork. Only one process with one such
// session is an exact match. When nothing was written since, the newest session counts as live (the
// process may have resumed it). files are the directory's sessions that nothing else claims.
func (s Scanner) Attribute(procs []Proc, files []Candidate) map[string]Match {
	out := map[string]Match{}
	if len(procs) == 0 || len(files) == 0 {
		return out
	}
	var since time.Time
	known := true
	for _, p := range procs {
		t, ok := s.Started(p)
		if !ok {
			known = false
			break
		}
		if since.IsZero() || t.Before(since) {
			since = t
		}
	}
	var cands []Candidate
	newest := files[0]
	for _, f := range files {
		if f.Mod.After(newest.Mod) {
			newest = f
		}
		// A second of slack: the start time has a resolution of 10 ms, mtimes may be coarser.
		if !known || !f.Mod.Before(since.Add(-time.Second)) {
			cands = append(cands, f)
		}
	}
	written := len(cands) > 0
	if !written {
		cands = []Candidate{newest}
	}
	// Without a start time, a lone session is taken as the process's (the old behaviour).
	exact := len(procs) == 1 && len(cands) == 1 && (known && written || !known && len(files) == 1)
	for _, c := range cands {
		out[c.ID] = Match{Proc: procs[0], Exact: exact}
	}
	return out
}
