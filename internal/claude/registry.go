package claude

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/procscan"
)

// RegEntry is one live session in Claude Code's registry, ~/.claude/sessions/<pid>.json (observed in
// 2.1.280; docs/server-protocols.md §6). Peer tokens live in a separate .key file that agentd does not
// read until it delivers prompts.
type RegEntry struct {
	PID                 int    `json:"pid"`
	SessionID           string `json:"sessionId"`
	Cwd                 string `json:"cwd"`
	ProcStart           string `json:"procStart"`
	Version             string `json:"version"`
	Kind                string `json:"kind"`
	Entrypoint          string `json:"entrypoint"`
	MessagingSocketPath string `json:"messagingSocketPath"`
	Name                string `json:"name"`
	Status              string `json:"status"` // busy | idle | waiting
	UpdatedAt           int64  `json:"updatedAt"`
}

// State maps the registry status onto the API's idle | busy | awaiting.
func (e RegEntry) State() string {
	switch e.Status {
	case "busy":
		return event.SessionBusy
	case "waiting":
		return event.SessionAwaiting
	}
	return event.SessionIdle
}

// registry reads the session registry, keeping only entries whose process still runs (a crash leaves
// the file behind; pid + procStart tell a reused pid apart). It caches the result briefly because
// listing and status calls read it many times per request.
type registry struct {
	dir  string
	proc procscan.Scanner
	ttl  time.Duration

	mu      sync.Mutex
	at      time.Time
	entries map[string]RegEntry // by session id
	all     map[string][]RegEntry
	pids    map[int]bool
}

func (r *registry) load() (map[string]RegEntry, map[int]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries != nil && time.Since(r.at) < r.ttl {
		return r.entries, r.pids
	}
	entries, all, pids := map[string]RegEntry{}, map[string][]RegEntry{}, map[int]bool{}
	files, _ := filepath.Glob(filepath.Join(r.dir, "*.json"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var e RegEntry
		if json.Unmarshal(b, &e) != nil || e.SessionID == "" || e.PID <= 0 {
			continue
		}
		// The file is named after the pid; a mismatch means it is not a registry record.
		if strings.TrimSuffix(filepath.Base(f), ".json") != itoa(e.PID) || !r.proc.Alive(e.PID, e.ProcStart) {
			continue
		}
		pids[e.PID] = true
		all[e.SessionID] = append(all[e.SessionID], e)
		if old, ok := entries[e.SessionID]; !ok || e.UpdatedAt > old.UpdatedAt {
			entries[e.SessionID] = e
		}
	}
	r.entries, r.all, r.pids, r.at = entries, all, pids, time.Now()
	return entries, pids
}

func (r *registry) get(id string) (RegEntry, bool) {
	entries, _ := r.load()
	e, ok := entries[id]
	return e, ok
}

// other returns an entry for the session from a process other than pid: a terminal that resumed a
// session agentd hosts.
func (r *registry) other(id string, pid int) (RegEntry, bool) {
	r.load()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.all[id] {
		if e.PID != pid {
			return e, true
		}
	}
	return RegEntry{}, false
}

// fresh reads a session's entry now, bypassing the cache: for decisions that a 500 ms old status
// must not make (typing into a pane that may show a dialog).
func (r *registry) fresh(id string) (RegEntry, bool) {
	r.mu.Lock()
	r.entries = nil
	r.mu.Unlock()
	return r.get(id)
}
