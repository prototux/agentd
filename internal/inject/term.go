package inject

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/prototux/agentd/internal/procscan"
	"github.com/prototux/agentd/internal/ptyrelay"
)

// Relay is the pty relay ("agentd claude|pi" outside tmux) an agent runs under.
type Relay struct {
	Socket string
	TTY    string   // the agent's terminal, /dev/pts/N
	PID    int      // the agent's pid
	Args   []string // the agent's arguments as the relay started it
}

// Term finds the relay an agent runs under and types into it, as Tmux does for a pane.
type Term struct {
	Dir  string // socket directory; ptyrelay.Dir() when empty
	Proc procscan.Scanner
	// TTYDev returns the device number of a terminal path; tests replace it (default: stat(2)).
	TTYDev func(path string) (uint64, bool)

	mu   sync.Mutex
	info map[string]Relay // by socket and its mtime: a relay's pty and agent never change
}

func (t *Term) dir() string {
	if t.Dir != "" {
		return t.Dir
	}
	return ptyrelay.Dir()
}

// RelayFor finds the relay whose pty pid reads its keys from: a relay that is pid or one of its
// ancestors, and only while pid is in the foreground of that relay's pty (not after Ctrl-Z, not a
// program started from the agent's shell escape that took the terminal).
func (t *Term) RelayFor(pid int) (Relay, bool) {
	if pid <= 0 {
		return Relay{}, false
	}
	proc := t.Proc
	if proc.Root == "" {
		proc = procscan.Default
	}
	agent := pid
	for i := 0; pid > 1 && i < 64; i++ {
		sock := ptyrelay.SocketPath(t.dir(), pid)
		if fi, err := os.Stat(sock); err == nil {
			r, ok := t.relay(sock, fi.ModTime())
			if !ok {
				return Relay{}, false
			}
			return r, foreground(proc, agent, r.TTY, t.TTYDev)
		}
		pid = proc.Parent(pid)
	}
	return Relay{}, false
}

// relay asks the relay about itself once; a socket made later (a new relay with a reused pid) is
// asked again.
func (t *Term) relay(sock string, made time.Time) (Relay, bool) {
	key := sock + "@" + made.String()
	t.mu.Lock()
	r, ok := t.info[key]
	t.mu.Unlock()
	if ok {
		return r, true
	}
	resp, err := callRelay(sock, ptyrelay.Request{Type: "info"})
	if err != nil || resp.TTY == "" {
		return Relay{}, false // a socket left behind by a relay that was killed
	}
	r = Relay{Socket: sock, TTY: resp.TTY, PID: resp.PID, Args: resp.Args}
	t.mu.Lock()
	if t.info == nil {
		t.info = map[string]Relay{}
	}
	t.info[key] = r
	t.mu.Unlock()
	return r, true
}

// Relays lists the running relays whose agent is still in the foreground of its pty.
func (t *Term) Relays() []Relay {
	proc := t.Proc
	if proc.Root == "" {
		proc = procscan.Default
	}
	socks, _ := filepath.Glob(filepath.Join(t.dir(), "*.sock"))
	var out []Relay
	for _, sock := range socks {
		fi, err := os.Stat(sock)
		if err != nil {
			continue
		}
		if r, ok := t.relay(sock, fi.ModTime()); ok && foreground(proc, r.PID, r.TTY, t.TTYDev) {
			out = append(out, r)
		}
	}
	return out
}

// SendText types text into the relay's pty and presses Enter after pause (several lines go as a
// bracketed paste).
func (t *Term) SendText(r Relay, text string, pause time.Duration) error {
	_, err := callRelay(r.Socket, ptyrelay.Request{Type: "text", Text: text, PauseMs: int(pause / time.Millisecond)})
	return err
}

// Interrupt presses Escape in the relay's pty (Claude Code and pi stop the running turn).
func (t *Term) Interrupt(r Relay) error {
	_, err := callRelay(r.Socket, ptyrelay.Request{Type: "key", Key: "escape"})
	return err
}

func callRelay(sock string, req ptyrelay.Request) (ptyrelay.Response, error) {
	var resp ptyrelay.Response
	c, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		return resp, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if err := json.NewEncoder(c).Encode(req); err != nil {
		return resp, err
	}
	if err := json.NewDecoder(c).Decode(&resp); err != nil {
		return resp, err
	}
	if resp.Error != "" {
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

// foreground reports whether pid is in the foreground of the terminal at path.
func foreground(proc procscan.Scanner, pid int, path string, devOf func(string) (uint64, bool)) bool {
	term, ok := proc.Terminal(pid)
	if !ok || term.TTY == 0 || term.PGroup != term.Foreground || path == "" {
		return false
	}
	if devOf == nil {
		devOf = statDev
	}
	dev, ok := devOf(path)
	if !ok {
		return false
	}
	aMaj, aMin := procscan.DevMajorMinor(term.TTY)
	pMaj, pMin := procscan.DevMajorMinor(dev)
	return aMaj == pMaj && aMin == pMin
}
