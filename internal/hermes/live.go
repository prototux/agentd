package hermes

import (
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/prototux/agentd/internal/inject"
	"github.com/prototux/agentd/internal/procscan"
)

// Which terminal shows a session (docs/protocols/hermes.md §5). The gateway's live list says that a
// session is held, not by which process; tmux needs the process. A classic CLI started as
// "hermes --resume <id>" names its session; one started bare names none, and is matched by its
// directory when it is the only unnamed CLI there and exactly one held session is in that directory.
// Only the classic CLI is typed into: the Ink TUI's (--tui) keys are not documented [N]. The installed
// executable may be a Python entry script ("python3 …/bin/hermes") [N].

type procInfo struct {
	byID map[string]int // session id -> CLI pid
	tui  map[int]bool   // pids of Ink TUIs
}

type procCache struct {
	at    time.Time
	procs []procscan.Proc
}

// hermesArgs returns the arguments after the program when args run the hermes CLI.
func hermesArgs(args []string) ([]string, bool) {
	if len(args) == 0 {
		return nil, false
	}
	if procscan.Program(args) == "hermes" {
		if base := filepath.Base(args[0]); base == "node" || base == "bun" {
			return args[2:], true
		}
		return args[1:], true
	}
	if strings.HasPrefix(filepath.Base(args[0]), "python") && len(args) > 1 && filepath.Base(args[1]) == "hermes" {
		return args[2:], true
	}
	return nil, false
}

// interactive reports whether a hermes command line is an interactive client (no subcommand, or chat
// without a one-shot query): not the gateway, acp or a management command.
func interactive(rest []string) bool {
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") && rest[0] != "chat" {
		return false
	}
	return !slices.Contains(rest, "-q") && !slices.Contains(rest, "--query") && procscan.Flag(rest, "--query", "-q") == ""
}

func (a *Adapter) clients() []procscan.Proc {
	a.mu.Lock()
	c := a.procs
	a.mu.Unlock()
	if time.Since(c.at) < a.opts.TTL && !c.at.IsZero() {
		return c.procs
	}
	procs := a.opts.Proc.Find(func(args []string) bool {
		rest, ok := hermesArgs(args)
		return ok && interactive(rest)
	})
	a.mu.Lock()
	a.procs = procCache{at: time.Now(), procs: procs}
	a.mu.Unlock()
	return procs
}

// scan ties the held (live) sessions to CLI processes.
func (a *Adapter) scan(live map[string]row) procInfo {
	info := procInfo{byID: map[string]int{}, tui: map[int]bool{}}
	if len(live) == 0 {
		return info
	}
	unnamed := map[string][]int{} // cwd -> pids
	for _, p := range a.clients() {
		rest, _ := hermesArgs(p.Args)
		if slices.Contains(rest, "--tui") {
			info.tui[p.PID] = true
		}
		if id := procscan.Flag(rest, "--resume"); id != "" {
			if _, ok := live[id]; ok {
				info.byID[id] = p.PID
			}
			continue
		}
		if p.Cwd != "" {
			unnamed[filepath.Clean(p.Cwd)] = append(unnamed[filepath.Clean(p.Cwd)], p.PID)
		}
	}
	for cwd, pids := range unnamed {
		if len(pids) != 1 {
			continue
		}
		var match []string
		for id, r := range live {
			if _, named := info.byID[id]; !named && r.Cwd != "" && filepath.Clean(r.Cwd) == cwd {
				match = append(match, id)
			}
		}
		if len(match) == 1 {
			info.byID[match[0]] = pids[0]
		}
	}
	return info
}

// pane is the tmux pane of a classic CLI.
func (a *Adapter) pane(pid int) (inject.Pane, bool) {
	if a.opts.Tmux == nil || pid <= 0 {
		return inject.Pane{}, false
	}
	return a.opts.Tmux.PaneFor(pid)
}
