package provider

import (
	"context"
	"errors"

	"github.com/prototux/agentd/internal/event"
)

// ErrAgentNotFound answers an agentId the session does not have.
var ErrAgentNotFound = errors.New("Agent not found")

// AgentTracker reports a session's subagents and workflow runs (S11). The hub polls it while someone
// watches them.
type AgentTracker interface {
	// Poll returns the current state of every agent and run (all of them, not only changes).
	Poll(ctx context.Context) ([]event.Agent, []event.Workflow, error)
}

// AgentAdapter is implemented by adapters whose sessions have subagents (Claude; pi has none).
type AgentAdapter interface {
	// TrackAgents returns a tracker for a known session.
	TrackAgents(ctx context.Context, id string) (AgentTracker, error)
	// HasAgent reports whether the session has an agent of this id.
	HasAgent(ctx context.Context, id, agentID string) bool
	// FollowAgent returns a follower for one agent's transcript, in the session message vocabulary;
	// ErrAgentNotFound when the session has no such agent.
	FollowAgent(ctx context.Context, id, agentID string) (Follower, error)
}

// ValidAgentID reports whether id can name an agent: the same alphabet as a session id.
func ValidAgentID(id string) bool { return ValidID(id) }
