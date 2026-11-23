package codex

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/prototux/agentd/internal/procscan"
	"github.com/prototux/agentd/internal/provider"
)

// Liveness (docs/protocols/codex.md §6.2): every process writing a thread holds an exclusive flock on
// $CODEX_HOME/thread-writer-locks/<threadId>.lock. agentd never takes that lock, not even for an
// instant (a Codex starting at that moment would fail with "already has an active writer"); it looks
// the lock file's inode up in /proc/locks, which also names the owner:
//
//	lock held by agentd's own child     hosted
//	lock held by the shared daemon      terminal, watch only (daemon driving is an owner decision)
//	lock held by another process        terminal (an embedded TUI: tmux when it has a pane)
//	no lock file, or nobody holds it    ended
//	lock file but /proc/locks unreadable unknown (force needed to resume)

// owner is what the lock table says about one thread.
type owner struct {
	liveness provider.Liveness
	pid      int  // the lock holder
	daemon   bool // the holder is Codex's shared app-server daemon
	tui      int  // the TUI process to type into, 0 when none is known
}

// liveScan caches one look at the locks and processes.
type liveScan struct {
	at     time.Time
	owners map[string]owner
}

// flockHolder is one FLOCK WRITE entry of /proc/locks.
type flockHolder struct {
	pid          int
	major, minor uint64
	hasDevice    bool
}

// parseLocks reads /proc/locks lines such as
//
//	1: FLOCK  ADVISORY  WRITE 12345 08:02:1310723 0 EOF
//
// (device numbers in hex, the inode in decimal) and returns the exclusive flock holders by inode.
// Blocked waiters ("1: -> FLOCK …") hold nothing and are skipped.
func parseLocks(data []byte) map[uint64][]flockHolder {
	out := map[uint64][]flockHolder{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 6 || f[1] == "->" || f[1] != "FLOCK" || f[3] != "WRITE" {
			continue
		}
		pid, err := strconv.Atoi(f[4])
		if err != nil {
			continue
		}
		parts := strings.Split(f[5], ":")
		if len(parts) != 3 {
			continue
		}
		ino, err := strconv.ParseUint(parts[2], 10, 64)
		if err != nil {
			continue
		}
		h := flockHolder{pid: pid}
		maj, err1 := strconv.ParseUint(parts[0], 16, 64)
		mnr, err2 := strconv.ParseUint(parts[1], 16, 64)
		if err1 == nil && err2 == nil {
			h.major, h.minor, h.hasDevice = maj, mnr, true
		}
		out[ino] = append(out[ino], h)
	}
	return out
}

// holder finds who holds the flock on path. The device must match when both are known; a filesystem
// that reports another device in stat than in the lock table (btrfs subvolumes) still matches by inode
// alone when the device of no holder matches, which errs on the side of "live".
func holder(locks map[uint64][]flockHolder, path string) (flockHolder, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return flockHolder{}, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return flockHolder{}, false
	}
	cands := locks[st.Ino]
	if len(cands) == 0 {
		return flockHolder{}, false
	}
	maj, mnr := procscan.DevMajorMinor(uint64(st.Dev))
	for _, h := range cands {
		if h.hasDevice && h.major == maj && h.minor == mnr {
			return h, true
		}
	}
	return cands[0], true
}

// daemonPID reads $CODEX_HOME/app-server-daemon/app-server.pid ({"pid": N, …}, §6.3); 0 when there is no
// running daemon.
func (a *Adapter) daemonPID() int {
	b, err := os.ReadFile(filepath.Join(a.opts.Home, "app-server-daemon", "app-server.pid"))
	if err != nil {
		return 0
	}
	var v struct {
		PID int `json:"pid"`
	}
	if json.Unmarshal(b, &v) != nil || !a.opts.Proc.Alive(v.PID, "") {
		return 0
	}
	return v.PID
}

// isTUICommand tells an interactive codex from its other modes (exec runs, app-servers, MCP servers).
func isTUICommand(args []string) bool {
	if procscan.Program(args) != "codex" {
		return false
	}
	for _, mode := range []string{"app-server", "exec", "e", "mcp-server", "mcp", "queue"} {
		if slices.Contains(args[1:], mode) {
			return false
		}
	}
	return true
}

// isTUI reports whether pid runs an interactive codex.
func (a *Adapter) isTUI(pid int) bool {
	raw, err := os.ReadFile(filepath.Join(a.opts.Proc.Root, strconv.Itoa(pid), "cmdline"))
	return err == nil && isTUICommand(strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00"))
}

// tuis lists codex TUI processes that name a thread on their command line (codex resume <id>, codex fork
// <id>); a new TUI session has no id in its arguments.
func (a *Adapter) tuis() map[string]int {
	out := map[string]int{}
	for _, p := range a.opts.Proc.Find(isTUICommand) {
		for _, arg := range p.Args[1:] {
			if provider.ValidID(arg) && len(arg) >= 32 { // a thread UUID
				out[arg] = p.PID
			}
		}
	}
	return out
}

// isHostedPID reports whether pid is one of agentd's app-server children or a descendant of one (the
// npm "codex" is a node wrapper that runs the native binary).
func (a *Adapter) isHostedPID(pid int) bool {
	a.hmu.Lock()
	roots := map[int]bool{}
	for _, h := range a.hosts {
		if p := h.pid(); p > 0 {
			roots[p] = true
		}
	}
	a.hmu.Unlock()
	for i := 0; pid > 1 && i < 16; i++ {
		if roots[pid] {
			return true
		}
		pid = a.opts.Proc.Parent(pid)
	}
	return false
}

// liveness maps thread ids with a lock file to their owner (cached for ProcTTL).
func (a *Adapter) liveness() map[string]owner {
	a.mu.Lock()
	if a.scan.owners != nil && time.Since(a.scan.at) < a.opts.ProcTTL {
		out := a.scan.owners
		a.mu.Unlock()
		return out
	}
	a.mu.Unlock()

	out := map[string]owner{}
	dir := filepath.Join(a.opts.Home, "thread-writer-locks")
	entries, _ := os.ReadDir(dir)
	if len(entries) > 0 {
		raw, err := os.ReadFile(a.opts.Locks)
		locks := parseLocks(raw)
		daemon := a.daemonPID()
		var tuis map[string]int
		for _, e := range entries {
			id, ok := strings.CutSuffix(e.Name(), ".lock")
			if !ok || !provider.ValidID(id) {
				continue
			}
			if err != nil {
				out[id] = owner{liveness: provider.Unknown}
				continue
			}
			h, held := holder(locks, filepath.Join(dir, e.Name()))
			if !held {
				continue // a stale file: the writer exited (§6.2)
			}
			o := owner{liveness: provider.Terminal, pid: h.pid}
			switch {
			case a.isHostedPID(h.pid):
				o.liveness = provider.Hosted
			case daemon > 0 && h.pid == daemon:
				o.daemon = true
				if tuis == nil {
					tuis = a.tuis()
				}
				o.tui = tuis[id]
			case a.isTUI(h.pid):
				o.tui = h.pid // an embedded TUI writes its thread itself
			}
			out[id] = o
		}
	}
	a.mu.Lock()
	a.scan = liveScan{at: time.Now(), owners: out}
	a.mu.Unlock()
	return out
}

// forgetLiveness drops the cached scan (a hosted process started or ended).
func (a *Adapter) forgetLiveness() {
	a.mu.Lock()
	a.scan = liveScan{}
	a.mu.Unlock()
}
