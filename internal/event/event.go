// Package event is the client-facing message vocabulary of the even-terminal API (§4 of
// even-terminal-api.md): the 14 message types a session emits on /events and /messages.
//
// Every message is a small struct; Encode adds the "type" tag (and the buffer id for /messages) so the
// structs stay plain data.
package event

import (
	"bytes"
	"encoding/json"
	"strconv"
)

// Message is one session message.
type Message interface {
	// Type is the wire "type" tag.
	Type() string
}

// Status states.
const (
	StateBusy       = "busy"
	StateIdle       = "idle"
	StateThinkStart = "think_start"
	StateThinkEnd   = "think_end"
	StateTextStart  = "text_start"
	StateTextEnd    = "text_end"
)

// Session states as /status, /messages and /sessions report them.
const (
	SessionIdle     = "idle"
	SessionBusy     = "busy"
	SessionAwaiting = "awaiting"
)

type Status struct {
	State     string `json:"state"`
	SessionID string `json:"sessionId,omitempty"`
	Provider  string `json:"provider,omitempty"`
}

type UserPrompt struct {
	Text string `json:"text"`
}

type TextDelta struct {
	Text string `json:"text"`
}

type ToolStart struct {
	Name   string `json:"name"`
	ToolID string `json:"toolId"`
}

type ToolDetail struct {
	Input  any    `json:"input"`
	Output string `json:"output"`
}

type ToolEnd struct {
	Name    string     `json:"name"`
	ToolID  string     `json:"toolId"`
	Summary string     `json:"summary"`
	Detail  ToolDetail `json:"detail"`
}

type TaskProgress struct {
	Completed int    `json:"completed"`
	Total     int    `json:"total"`
	Current   string `json:"current,omitempty"`
}

type Option struct {
	Text string `json:"text"`
	Key  string `json:"key"`
}

type PermissionRequest struct {
	ToolName    string   `json:"toolName"`
	Description string   `json:"description"`
	Detail      string   `json:"detail"`
	ToolUseID   string   `json:"toolUseId"`
	Options     []Option `json:"options"`
	Suggestions any      `json:"suggestions,omitempty"`
	// AgentID and AgentLabel name the subagent that asks (agentd extension, S11); empty for the main
	// conversation.
	AgentID    string `json:"agentId,omitempty"`
	AgentLabel string `json:"agentLabel,omitempty"`
}

type PermissionResult struct {
	ToolName string `json:"toolName"`
	Summary  string `json:"summary"`
	// Decision is allowed, always or denied; expired (agentd) when the request ended unanswered.
	Decision string `json:"decision"`
	// ToolUseID names the request this resolves (agentd extension).
	ToolUseID string `json:"toolUseId,omitempty"`
	// Auto marks a decision the "always allow Bash" policy made without reaching the phone: no
	// permission_request precedes it (agentd extension).
	Auto bool `json:"auto,omitempty"`
}

type QuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Preview     string `json:"preview,omitempty"`
}

type Question struct {
	Question    string           `json:"question"`
	Header      string           `json:"header,omitempty"`
	MultiSelect bool             `json:"multiSelect"`
	Options     []QuestionOption `json:"options"`
}

type UserQuestion struct {
	Questions  []Question `json:"questions"`
	ToolUseID  string     `json:"toolUseId"`
	AgentID    string     `json:"agentId,omitempty"`
	AgentLabel string     `json:"agentLabel,omitempty"`
}

type QuestionAnswer struct {
	Answers map[string]string `json:"answers"`
	// ToolUseID names the question this resolves (agentd extension); no answers means it expired.
	ToolUseID string `json:"toolUseId,omitempty"`
}

type Notification struct {
	Title   string `json:"title,omitempty"`
	Message string `json:"message"`
}

type RunningStats struct {
	DurationMs   int64 `json:"durationMs"`
	InputTokens  int64 `json:"inputTokens"`
	OutputTokens int64 `json:"outputTokens"`
}

// Result ends a turn. Pointer fields are omitted when the source does not know them (transcripts
// carry no cost, for example).
type Result struct {
	Success      bool     `json:"success"`
	Text         string   `json:"text"`
	SessionID    string   `json:"sessionId,omitempty"`
	CostUsd      *float64 `json:"costUsd,omitempty"`
	Provider     string   `json:"provider,omitempty"`
	Turns        *int     `json:"turns,omitempty"`
	DurationMs   *int64   `json:"durationMs,omitempty"`
	InputTokens  *int64   `json:"inputTokens,omitempty"`
	OutputTokens *int64   `json:"outputTokens,omitempty"`
}

type Error struct {
	Message string `json:"message"`
}

func (Status) Type() string            { return "status" }
func (UserPrompt) Type() string        { return "user_prompt" }
func (TextDelta) Type() string         { return "text_delta" }
func (ToolStart) Type() string         { return "tool_start" }
func (ToolEnd) Type() string           { return "tool_end" }
func (TaskProgress) Type() string      { return "task_progress" }
func (PermissionRequest) Type() string { return "permission_request" }
func (PermissionResult) Type() string  { return "permission_result" }
func (UserQuestion) Type() string      { return "user_question" }
func (QuestionAnswer) Type() string    { return "question_answer" }
func (Notification) Type() string      { return "notification" }
func (RunningStats) Type() string      { return "running_stats" }
func (Result) Type() string            { return "result" }
func (Error) Type() string             { return "error" }
func (AgentUpdate) Type() string       { return "agent_update" }
func (WorkflowUpdate) Type() string    { return "workflow_update" }

// Encode returns the wire JSON of m: {"type":...,<fields>}, or {"id":n,"type":...,<fields>} when id > 0
// (the /messages form; on SSE the id travels in the "id:" line instead).
func Encode(m Message, id int64) ([]byte, error) {
	body, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.Grow(len(body) + 32)
	b.WriteByte('{')
	if id > 0 {
		b.WriteString(`"id":`)
		b.WriteString(strconv.FormatInt(id, 10))
		b.WriteByte(',')
	}
	b.WriteString(`"type":`)
	t, _ := json.Marshal(m.Type())
	b.Write(t)
	if rest := bytes.TrimSpace(body[1:]); len(rest) > 1 { // body is "{...}"; rest "}" means no fields
		b.WriteByte(',')
		b.Write(rest)
	} else {
		b.WriteByte('}')
	}
	return b.Bytes(), nil
}

// Ptr returns a pointer to v, for the optional Result fields.
func Ptr[T any](v T) *T { return &v }
