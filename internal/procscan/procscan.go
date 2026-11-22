// Package procscan answers "is this process still the one that wrote that record?" and lists coding
// agent processes from /proc (Linux only), for sessions that no registry or hook reports.
package procscan

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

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

// Flag returns the value of --name or -n in args ("--name v" or "--name=v").
func Flag(args []string, names ...string) string {
	for i, a := range args {
		for _, n := range names {
			if a == n && i+1 < len(args) {
				return args[i+1]
			}
			if strings.HasPrefix(a, n+"=") {
				return a[len(n)+1:]
			}
		}
	}
	return ""
}
