// Package inject delivers prompts to agent sessions that run in a terminal agentd does not own: typed
// into their tmux pane, posted to Claude Code's cross-session inbox socket, or queued for the Stop hook
// (docs/server-protocols.md §3-§5).
package inject

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prototux/agentd/internal/ids"
	"github.com/prototux/agentd/internal/procscan"
)

// SessionPrefix names the tmux sessions that "agentd claude|pi" creates.
const SessionPrefix = "agentd-"

// Pane is one tmux pane.
type Pane struct {
	ID      string // %3
	PID     int    // the pane's first process
	Session string // tmux session name
	InMode  bool   // copy mode or another mode that would swallow keys
	TTY     string // the pane's terminal, /dev/pts/N
}

// Tmux finds the pane a process runs in and types into it. It talks to the user's default tmux server.
type Tmux struct {
	Bin  string // "tmux"
	Proc procscan.Scanner
	// Run runs tmux with args and optional stdin; tests replace it.
	Run func(stdin []byte, args ...string) ([]byte, error)
	TTL time.Duration // list-panes cache (1 s)
	// TTYDev returns the device number of a terminal path; tests replace it (default: stat(2)).
	TTYDev func(path string) (uint64, bool)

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
	out, err := t.run(nil, "list-panes", "-a", "-F", "#{pane_id}\t#{pane_pid}\t#{session_name}\t#{pane_in_mode}\t#{pane_tty}")
	panes := []Pane{}
	if err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			f := strings.Split(line, "\t")
			if len(f) != 5 {
				continue
			}
			pid, _ := strconv.Atoi(f[1])
			panes = append(panes, Pane{ID: f[0], PID: pid, Session: f[2], InMode: f[3] == "1", TTY: f[4]})
		}
	}
	t.panes, t.at = panes, time.Now()
	return panes
}

// PaneFor finds the pane the process pid reads its keys from: a pane whose process is pid or one of
// its ancestors (the agent may run under a shell in the pane), and only while pid's controlling
// terminal is that pane's terminal and pid's process group is its foreground group. Otherwise keys
// would reach another program: a shell after Ctrl-Z, or whatever runs in the pane while the agent sits
// in an xterm or a screen window started from it.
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
	agent := pid
	for i := 0; pid > 1 && i < 64; i++ {
		if p, ok := byPID[pid]; ok {
			return p, t.owns(proc, agent, p)
		}
		pid = proc.Parent(pid)
	}
	return Pane{}, false
}

// owns reports whether pid is in the foreground of the pane's terminal.
func (t *Tmux) owns(proc procscan.Scanner, pid int, p Pane) bool {
	term, ok := proc.Terminal(pid)
	if !ok || term.TTY == 0 || term.PGroup != term.Foreground || p.TTY == "" {
		return false
	}
	devOf := t.TTYDev
	if devOf == nil {
		devOf = statDev
	}
	dev, ok := devOf(p.TTY)
	if !ok {
		return false
	}
	aMaj, aMin := procscan.DevMajorMinor(term.TTY)
	pMaj, pMin := procscan.DevMajorMinor(dev)
	return aMaj == pMaj && aMin == pMin
}

func statDev(path string) (uint64, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || fi.Mode()&os.ModeCharDevice == 0 {
		return 0, false
	}
	return uint64(st.Rdev), true
}

// SendText types text into a pane and presses Enter. One line goes as literal keys (verified with
// Claude Code); several lines go as a bracketed paste, so their newlines do not submit early.
func (t *Tmux) SendText(p Pane, text string) error {
	return t.SendTextWait(p, text, 50*time.Millisecond)
}

// SendTextWait is SendText with the pause before Enter given: Codex's TUI takes an Enter that follows
// fast typing within 120 ms as a newline (paste-burst detection), so it needs a longer one.
func (t *Tmux) SendTextWait(p Pane, text string, pause time.Duration) error {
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
	} else if _, err := t.run(nil, "send-keys", "-t", p.ID, "-l", "--", literal(text)); err != nil {
		return err
	}
	// Enter as its own key press: sent with the text, the TUI can take it as part of a paste.
	time.Sleep(pause)
	_, err := t.run(nil, "send-keys", "-t", p.ID, "Enter")
	return err
}

// literal protects an argument from tmux's own command parsing: "--" (in SendText) ends the options,
// so text starting with '-' is not taken for a flag, and a trailing ';' would end the command, so it is
// escaped as "\;" (tmux types it as ';').
func literal(text string) string {
	if strings.HasSuffix(text, ";") {
		return text[:len(text)-1] + `\;`
	}
	return text
}

// SendKey presses one key, named as tmux names it (C-c, Escape), in the pane: Hermes' classic CLI
// stops a turn on Ctrl+C.
func (t *Tmux) SendKey(p Pane, key string) error {
	_, err := t.run(nil, "send-keys", "-t", p.ID, key)
	return err
}

// Interrupt presses Escape in the pane (Claude Code and pi stop the running turn).
func (t *Tmux) Interrupt(p Pane) error {
	_, err := t.run(nil, "send-keys", "-t", p.ID, "Escape")
	return err
}
