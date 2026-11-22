package claude

import (
	"context"
	"errors"
	"io/fs"
	"time"

	"net.prototux/agentd/internal/event"
	"net.prototux/agentd/internal/jsonl"
	"net.prototux/agentd/internal/provider"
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
type follower struct {
	a      *Adapter
	id     string
	tail   *jsonl.Tailer
	parser *Parser

	backlogDone bool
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

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

var _ provider.Follower = (*follower)(nil)
