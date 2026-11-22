// Package inject delivers prompts to agent sessions that run in a terminal agentd does not own: typed
// into their tmux pane, posted to Claude Code's cross-session inbox socket, or queued for the Stop hook
// (docs/server-protocols.md §3-§5).
package inject

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"net.prototux/agentd/internal/ids"
	"net.prototux/agentd/internal/procscan"
)

// SessionPrefix names the tmux sessions that "agentd claude|pi" creates.
const SessionPrefix = "agentd-"

// Pane is one tmux pane.
type Pane struct {
	ID      string // %3
	PID     int    // the pane's first process
	Session string // tmux session name
	InMode  bool   // copy mode or another mode that would swallow keys
}

// Tmux finds the pane a process runs in and types into it. It talks to the user's default tmux server.
type Tmux struct {
	Bin  string // "tmux"
	Proc procscan.Scanner
	// Run runs tmux with args and optional stdin; tests replace it.
	Run func(stdin []byte, args ...string) ([]byte, error)
	TTL time.Duration // list-panes cache (1 s)

	mu    sync.Mutex
	at    time.Time
	panes []Pane
}

func (t *Tmux) run(stdin []byte, args ...string) ([]byte, error) {
	if t.Run != nil {
		return t.Run(stdin, args...)
	}
	bin := t.Bin
	if bin == "" {
		bin = "tmux"
	}
	cmd := exec.Command(bin, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("tmux %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// Panes lists every pane of the default server (none when no server runs).
func (t *Tmux) Panes() []Pane {
	t.mu.Lock()
	defer t.mu.Unlock()
	ttl := t.TTL
	if ttl <= 0 {
		ttl = time.Second
	}
	if t.panes != nil && time.Since(t.at) < ttl {
		return t.panes
	}
	out, err := t.run(nil, "list-panes", "-a", "-F", "#{pane_id}\t#{pane_pid}\t#{session_name}\t#{pane_in_mode}")
	panes := []Pane{}
	if err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			f := strings.Split(line, "\t")
			if len(f) != 4 {
				continue
			}
			pid, _ := strconv.Atoi(f[1])
			panes = append(panes, Pane{ID: f[0], PID: pid, Session: f[2], InMode: f[3] == "1"})
		}
	}
	t.panes, t.at = panes, time.Now()
	return panes
}

// PaneFor finds the pane whose process is pid or one of its ancestors (the agent may run under a
// shell in the pane).
func (t *Tmux) PaneFor(pid int) (Pane, bool) {
	if pid <= 0 {
		return Pane{}, false
	}
	panes := t.Panes()
	if len(panes) == 0 {
		return Pane{}, false
	}
	byPID := map[int]Pane{}
	for _, p := range panes {
		byPID[p.PID] = p
	}
	proc := t.Proc
	if proc.Root == "" {
		proc = procscan.Default
	}
	for i := 0; pid > 1 && i < 64; i++ {
		if p, ok := byPID[pid]; ok {
			return p, true
		}
		pid = proc.Parent(pid)
	}
	return Pane{}, false
}

// SendText types text into a pane and presses Enter. One line goes as literal keys (verified with
// Claude Code); several lines go as a bracketed paste, so their newlines do not submit early.
func (t *Tmux) SendText(p Pane, text string) error {
	text = strings.TrimRight(text, "\r\n")
	if strings.TrimSpace(text) == "" {
		return errors.New("empty prompt")
	}
	if p.InMode {
		if _, err := t.run(nil, "send-keys", "-t", p.ID, "-X", "cancel"); err != nil {
			return err
		}
	}
	if strings.ContainsAny(text, "\r\n") {
		buf := "agentd-" + ids.Hex(6)
		if _, err := t.run([]byte(text), "load-buffer", "-b", buf, "-"); err != nil {
			return err
		}
		if _, err := t.run(nil, "paste-buffer", "-d", "-p", "-b", buf, "-t", p.ID); err != nil {
			return err
		}
	} else if _, err := t.run(nil, "send-keys", "-t", p.ID, "-l", text); err != nil {
		return err
	}
	// Enter as its own key press: sent with the text, the TUI can take it as part of a paste.
	time.Sleep(50 * time.Millisecond)
	_, err := t.run(nil, "send-keys", "-t", p.ID, "Enter")
	return err
}

// Interrupt presses Escape in the pane (Claude Code and pi stop the running turn).
func (t *Tmux) Interrupt(p Pane) error {
	_, err := t.run(nil, "send-keys", "-t", p.ID, "Escape")
	return err
}
