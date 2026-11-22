package event

import "time"

// Agent states.
const (
	AgentRunning = "running"
	AgentDone    = "done"
	AgentFailed  = "failed"
)

// Agent kinds.
const (
	KindSubagent = "subagent" // started by the Agent tool
	KindWorkflow = "workflow" // started by a workflow run
)

// Agent is one subagent of a session (S11): what GET /sessions/:id/agents lists and agent_update
// carries. Times are ISO-8601 UTC with milliseconds, empty when unknown.
type Agent struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	RunID       string `json:"runId,omitempty"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	AgentType   string `json:"agentType,omitempty"`
	Phase       string `json:"phase,omitempty"`
	Model       string `json:"model,omitempty"`
	State       string `json:"state"`
	StartedAt   string `json:"startedAt,omitempty"`
	EndedAt     string `json:"endedAt,omitempty"`
	// UpdatedAt is the agent's latest record, so a client can tell a long tool call from a stalled agent.
	UpdatedAt  string `json:"updatedAt,omitempty"`
	LastAction string `json:"lastAction,omitempty"`
	ToolCount  int    `json:"toolCount"`
	// Tokens is the context size of the agent's latest model call, or the workflow's own count.
	Tokens *int64 `json:"tokens,omitempty"`
	// ToolUseID is the parent conversation's tool call that started a subagent (its tool_start toolId).
	ToolUseID string `json:"toolUseId,omitempty"`
}

// WorkflowPhase is one declared phase of a workflow run.
type WorkflowPhase struct {
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
}

// Workflow is one workflow run of a session (S11).
type Workflow struct {
	RunID        string          `json:"runId"`
	Name         string          `json:"name,omitempty"`
	Summary      string          `json:"summary,omitempty"`
	Phases       []WorkflowPhase `json:"phases"`
	CurrentPhase string          `json:"currentPhase,omitempty"`
	// AgentsDone and AgentsFailed count the agents that ended; AgentsTotal those started so far (the
	// run's own count once it wrote its summary).
	AgentsDone   int `json:"agentsDone"`
	AgentsFailed int `json:"agentsFailed"`
	AgentsTotal  int `json:"agentsTotal"`
	// Status is the run's own (completed, failed, ...) once it wrote one, else running.
	Status     string `json:"status"`
	StartedAt  string `json:"startedAt,omitempty"`
	EndedAt    string `json:"endedAt,omitempty"`
	DurationMs *int64 `json:"durationMs,omitempty"`
	Tokens     *int64 `json:"tokens,omitempty"`
	ToolCalls  *int   `json:"toolCalls,omitempty"`
}

// AgentUpdate is an agent's new state, sent only to /events clients that pass agents=1. It is not a
// session message: it has no buffer id and is not replayed, but every such client gets the current
// state of each agent when it connects.
type AgentUpdate struct {
	SessionID string `json:"sessionId"`
	Agent     Agent  `json:"agent"`
}

// WorkflowUpdate is a workflow run's new state, sent like AgentUpdate.
type WorkflowUpdate struct {
	SessionID string   `json:"sessionId"`
	Workflow  Workflow `json:"workflow"`
}

// Timestamp formats a time as the API does (ISO-8601 UTC with milliseconds); "" for the zero time.
func Timestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}
