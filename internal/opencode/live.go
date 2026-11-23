package opencode

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"time"

	"github.com/prototux/agentd/internal/inject"
	"github.com/prototux/agentd/internal/procscan"
)

// Liveness (docs/protocols/opencode.md §1, §3): a session lives in the server that runs it, not in a
// process of its own, and no API says which TUI shows it. What agentd must not do is run a session in
// its server while another opencode server runs it too (S8: two writers). So it scans the opencode
// processes that are neither the server it uses nor one of their descendants:
//
//   - an "opencode serve" process (a --standalone client's private server, or one started by hand) is
//     another server on the same database: every session it does not name is "unknown" (force needed);
//   - a TUI or "run" client that names its session (--session <id>) and is not a client of the shared
//     service agentd uses (--standalone, or --server with another URL) runs that session elsewhere:
//     "terminal", typed into by tmux when it has a pane, never prompted through agentd's server.
//
// Process names and flags follow the CLI reference (§8, D cli/commands); the shape of the installed
// executable (a native binary or a node/bun script named opencode) is [I].

type procInfo struct {
	foreignServer bool
	terminal      map[string]int // session id -> pid of the client that names it
}

type procCache struct {
	at   time.Time
	key  string
	info procInfo
}

// subcommand is the first argument after the program, when it is not a flag.
func subcommand(args []string) string {
	i := 1
	if base := filepath.Base(args[0]); (base == "node" || base == "bun") && len(args) > 1 {
		i = 2
	}
	if i < len(args) && len(args[i]) > 0 && args[i][0] != '-' {
		return args[i]
	}
	return ""
}

func isOpencode(args []string) bool { return procscan.Program(args) == "opencode" }

// nonClients are subcommands that open no session (management commands).
var nonClients = []string{"serve", "service", "session", "api", "debug", "pair", "models", "auth", "upgrade", "uninstall", "stats", "export", "import"}

func hasArg(args []string, name string) bool { return slices.Contains(args, name) }

func sameServer(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && ua.Scheme == ub.Scheme && ua.Host == ub.Host
}

// scan classifies the opencode processes outside the servers agentd uses (cached ProcTTL).
func (a *Adapter) scan(ctx context.Context) procInfo {
	shared := a.shared(ctx)
	roots := map[int]bool{}
	key := ""
	if shared != nil {
		roots[shared.pid] = true
		key = shared.key()
	}
	if pid := a.ownPID(); pid > 0 {
		roots[pid] = true
		key += fmt.Sprintf("+%d", pid)
	}
	a.mu.Lock()
	c := a.procs
	a.mu.Unlock()
	if c.key == key && time.Since(c.at) < a.opts.ProcTTL {
		return c.info
	}
	info := procInfo{terminal: map[string]int{}}
	for _, p := range a.opts.Proc.Find(isOpencode) {
		if a.descends(p.PID, roots) {
			continue
		}
		sub := subcommand(p.Args)
		if sub == "serve" {
			info.foreignServer = true
			continue
		}
		if slices.Contains(nonClients, sub) {
			continue
		}
		id := procscan.Flag(p.Args, "--session", "-s")
		if !ours(id) {
			continue
		}
		if shared != nil && !hasArg(p.Args, "--standalone") {
			if srv := procscan.Flag(p.Args, "--server"); srv == "" || sameServer(srv, shared.url) {
				continue // a client of the server agentd uses: driving it there is driving the TUI
			}
		}
		info.terminal[id] = p.PID
	}
	a.mu.Lock()
	a.procs = procCache{at: time.Now(), key: key, info: info}
	a.mu.Unlock()
	return info
}

// descends reports whether pid is one of roots or a descendant (a node wrapper runs the real binary;
// a server runs tools as children).
func (a *Adapter) descends(pid int, roots map[int]bool) bool {
	for i := 0; pid > 1 && i < 16; i++ {
		if roots[pid] {
			return true
		}
		pid = a.opts.Proc.Parent(pid)
	}
	return false
}

func (a *Adapter) pane(pid int) (inject.Pane, bool) {
	if a.opts.Tmux == nil || pid <= 0 {
		return inject.Pane{}, false
	}
	return a.opts.Tmux.PaneFor(pid)
}
