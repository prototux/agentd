package inject

import (
	"strings"
	"sync"
)

// StopQueue holds phone prompts for terminal sessions that have no other way in. The Stop hook takes
// them when the session's turn ends and returns them as a "block" reason, so Claude goes on with them
// ("Stop hook feedback: <text>").
type StopQueue struct {
	mu sync.Mutex
	q  map[string][]string
}

// Push queues a prompt for a session.
func (s *StopQueue) Push(id, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.q == nil {
		s.q = map[string][]string{}
	}
	s.q[id] = append(s.q[id], text)
}

// Pop takes every queued prompt of a session, joined by blank lines ("" when none).
func (s *StopQueue) Pop(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	texts := s.q[id]
	delete(s.q, id)
	return strings.Join(texts, "\n\n")
}

// Len is how many prompts wait for a session.
func (s *StopQueue) Len(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.q[id])
}
