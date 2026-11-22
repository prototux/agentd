package inject

import (
	"strings"
	"sync"
	"time"
)

// DefaultStopTTL is how long a queued prompt waits for its session's turn to end. A turn that was
// interrupted (Escape fires no Stop hook) or a session that ended without SessionEnd must not hand
// an old instruction to a later turn, days after it was sent.
const DefaultStopTTL = 30 * time.Minute

// StopQueue holds phone prompts for terminal sessions that have no other way in. The Stop hook takes
// them when the session's turn ends and returns them as a "block" reason, so Claude goes on with them
// ("Stop hook feedback: <text>").
type StopQueue struct {
	TTL time.Duration    // DefaultStopTTL when zero
	Now func() time.Time // tests
	mu  sync.Mutex
	q   map[string][]queued
}

type queued struct {
	text string
	at   time.Time
}

func (s *StopQueue) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Push queues a prompt for a session.
func (s *StopQueue) Push(id, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.q == nil {
		s.q = map[string][]queued{}
	}
	s.q[id] = append(s.q[id], queued{text, s.now()})
}

// Pop takes every queued prompt of a session, joined by blank lines ("" when none). Prompts older
// than the TTL are dropped instead; stale says how many.
func (s *StopQueue) Pop(id string) (text string, stale int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ttl := s.TTL
	if ttl <= 0 {
		ttl = DefaultStopTTL
	}
	var texts []string
	for _, q := range s.q[id] {
		if s.now().Sub(q.at) > ttl {
			stale++
			continue
		}
		texts = append(texts, q.text)
	}
	delete(s.q, id)
	return strings.Join(texts, "\n\n"), stale
}

// Clear drops a session's queued prompts (it ended) and says how many there were.
func (s *StopQueue) Clear(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.q[id])
	delete(s.q, id)
	return n
}

// Len is how many prompts wait for a session.
func (s *StopQueue) Len(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.q[id])
}
