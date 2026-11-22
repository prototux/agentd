package claude

import (
	"context"
	"errors"
	"io/fs"
	"sync"
	"time"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/jsonl"
	"github.com/prototux/agentd/internal/provider"
)

const (
	// statsEvery is the running_stats period while a turn runs (as even-terminal: 10 s).
	statsEvery = 10 * time.Second
	// idlePolls is how many consecutive polls the registry must say "idle" before an open turn is
	// closed without a transcript marker; it gives Claude Code time to flush the last records.
	idlePolls = 2
)

// follower tails one transcript. The transcript gives the content; the registry gives the live state,
// which closes turns that the transcript does not close (-p sessions have no turn_duration record) and
// reports busy periods that write no prompt (a compaction, a peer message not yet flushed).
//
// While agentd hosts the session, its process output is the source (richer: token deltas, permission
// requests) and the follower only keeps its place in the transcript, so nothing shows twice.
type follower struct {
	mu     sync.Mutex // Poll (the hub) and drain (a hosted process ending) run on different goroutines
	a      *Adapter
	id     string
	tail   *jsonl.Tailer
	parser *Parser

	backlogDone bool
	// skipBacklog: the session was hosted earlier in this run, so the hub already has its content:
	// up to skipUntil (the transcript size when the process ended) when known, else all of it.
	skipBacklog bool
	skipUntil   int64
	liveBusy    bool // a busy status was published from the registry, not from a prompt
	idleCount   int
	busyCount   int
	lastStats   time.Time
	now         func() time.Time
}

func newFollower(a *Adapter, id string) *follower {
	return &follower{a: a, id: id, parser: NewParser(id), now: time.Now}
}

func (f *follower) Poll(_ context.Context) ([]event.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.a.IsHosted(f.id) {
		f.skipBacklog = false
		f.skip()
		f.backlogDone = true
		return nil, nil
	}
	if f.skipBacklog {
		f.skipBacklog = false
		if f.skipUntil <= 0 {
			f.skip()
			f.backlogDone = true
			return nil, nil
		}
		f.skipTo(f.skipUntil) // then publish what came after, below
		f.parser.closeTurn()
	}
	var msgs []event.Message
	if f.tail == nil {
		if p, ok := f.a.path(f.id); ok {
			f.tail = &jsonl.Tailer{Path: p}
		}
	}
	if f.tail != nil {
		lines, reset, err := f.tail.Next()
		if reset {
			f.parser = NewParser(f.id)
		}
		for _, l := range lines {
			msgs = append(msgs, f.parser.Feed(l)...)
		}
		if len(lines) > 0 {
			f.idleCount = 0 // the transcript still moves: not idle yet, whatever the registry says
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return msgs, err
		}
	}
	backlog := !f.backlogDone
	f.backlogDone = true

	e, live := f.a.reg.get(f.id)
	state := event.SessionIdle
	if live {
		state = e.State()
	}
	switch {
	case state != event.SessionIdle:
		f.idleCount = 0
		f.busyCount++
		// Debounced like idle: right after a turn the registry may still say busy for a moment.
		if !f.parser.InTurn() && !f.liveBusy && (backlog || f.busyCount >= idlePolls) {
			f.liveBusy = true
			msgs = append(msgs, event.Status{State: event.StateBusy, SessionID: f.id, Provider: Name})
		}
	default:
		f.busyCount = 0
		f.idleCount++
		// The backlog of an idle or ended session closes at once; a live turn waits for the flush.
		if backlog || f.idleCount >= idlePolls {
			if f.parser.InTurn() {
				msgs = append(msgs, f.parser.EndTurn()...)
			} else if f.liveBusy {
				msgs = append(msgs, event.Status{State: event.StateIdle, SessionID: f.id, Provider: Name})
			}
			f.liveBusy = false
		}
	}
	if f.parser.InTurn() {
		f.liveBusy = false // the parser owns the turn now
		// The first ticker message comes 10 s into the turn, then every 10 s.
		if now := f.now(); !backlog && now.Sub(later(f.lastStats, f.parser.TurnStart())) >= statsEvery {
			f.lastStats = now
			msgs = append(msgs, f.parser.TurnStats(now))
		}
	}
	return msgs, nil
}

// skip reads what the transcript gained and feeds it to the parser without publishing it.
func (f *follower) skip() {
	if f.tail == nil {
		if p, ok := f.a.path(f.id); ok {
			f.tail = &jsonl.Tailer{Path: p}
		}
	}
	if f.tail == nil {
		return
	}
	lines, _, _ := f.tail.Next()
	for _, l := range lines {
		f.parser.Feed(l)
	}
}

// skipTo feeds the transcript up to a file position to the parser without publishing it.
func (f *follower) skipTo(offset int64) {
	if f.tail == nil {
		if p, ok := f.a.path(f.id); ok {
			f.tail = &jsonl.Tailer{Path: p}
		}
	}
	if f.tail == nil {
		return
	}
	f.tail.Limit = offset
	lines, _, _ := f.tail.Next()
	for _, l := range lines {
		f.parser.Feed(l)
	}
}

// drain catches up with what a hosted process wrote, then starts from a clean turn state: the host
// already published all of it.
func (f *follower) drain() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.skip()
	f.parser.closeTurn()
	f.liveBusy, f.idleCount, f.busyCount = false, 0, 0
	f.backlogDone = true
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

var _ provider.Follower = (*follower)(nil)
