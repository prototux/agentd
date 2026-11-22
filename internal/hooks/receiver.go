// Package hooks connects terminal Claude Code sessions to agentd through Claude Code's global hooks:
// the receiver at /hooks/claude, the relay command the hooks run, and the installer that edits
// settings.json (docs/server-protocols.md §3).
//
// Every hook is a command hook ("agentd hooks relay"): SessionStart cannot be an HTTP hook, and a
// command can read the shared secret from a 0600 file, so the secret never sits in settings.json
// (0644) or in each terminal's environment. Everything fails open: agentd down, a bad secret or a silent
// phone leave Claude Code behaving as without hooks.
package hooks

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"net.prototux/agentd/internal/approval"
	"net.prototux/agentd/internal/event"
	"net.prototux/agentd/internal/inject"
	"net.prototux/agentd/internal/provider"
)

// Path is where the receiver is mounted.
const Path = "/hooks/claude"

// Header carries the shared secret.
const Header = "X-Agentd-Hook"

// DefaultWait is how long a PermissionRequest waits for the phone. The terminal dialog is open the
// whole time (Claude Code shows it in parallel), so waiting long costs nothing.
const DefaultWait = 120 * time.Second

// Input is the part of a hook call agentd reads.
type Input struct {
	SessionID      string          `json:"session_id"`
	TranscriptPath string          `json:"transcript_path"`
	Cwd            string          `json:"cwd"`
	Event          string          `json:"hook_event_name"`
	ToolName       string          `json:"tool_name"`
	ToolInput      map[string]any  `json:"tool_input"`
	ToolUseID      string          `json:"tool_use_id"`
	Suggestions    json.RawMessage `json:"permission_suggestions"`
	StopHookActive bool            `json:"stop_hook_active"`
	Reason         string          `json:"reason"`
}

// Receiver answers the relay. It accepts loopback connections that carry the secret only.
type Receiver struct {
	Secret string
	Broker *approval.Broker
	Stop   *inject.StopQueue
	Sink   provider.Sink
	// Hosted reports sessions agentd runs itself: their permission host (stdio) asks the phone, so the
	// global hook stays out of the way.
	Hosted func(id string) bool
	Wait   time.Duration
	Log    *slog.Logger

	mu   sync.Mutex
	seen map[string]time.Time // sessions that called a hook, until SessionEnd
}

// Hooked reports whether a session has called a hook since it started (its permission requests reach
// the phone).
func (rc *Receiver) Hooked(id string) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	_, ok := rc.seen[id]
	return ok
}

func (rc *Receiver) mark(in Input) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.seen == nil {
		rc.seen = map[string]time.Time{}
	}
	if in.Event == "SessionEnd" {
		delete(rc.seen, in.SessionID)
		return
	}
	rc.seen[in.SessionID] = time.Now()
}

func (rc *Receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !loopback(r.RemoteAddr) {
		http.Error(w, "loopback only", http.StatusForbidden)
		return
	}
	if rc.Secret == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get(Header)), []byte(rc.Secret)) != 1 {
		rc.log().Warn("hook call with a bad secret", "remote", r.RemoteAddr)
		http.Error(w, "bad secret", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var in Input
	data, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil || json.Unmarshal(data, &in) != nil {
		writeOutput(w, nil) // fail open
		return
	}
	if in.Event == "Ping" { // agentd hooks status
		writeOutput(w, map[string]any{"agentd": true})
		return
	}
	if in.SessionID == "" {
		writeOutput(w, nil)
		return
	}
	rc.mark(in)
	switch in.Event {
	case "PermissionRequest":
		writeOutput(w, rc.permission(r.Context(), in))
	case "Stop":
		writeOutput(w, rc.stop(in))
	default:
		writeOutput(w, nil)
	}
}

// permission holds the hook until the phone answers, the wait ends or Claude Code drops the call (the
// user answered in the terminal); only a phone answer decides.
func (rc *Receiver) permission(ctx context.Context, in Input) any {
	if rc.Broker == nil || (rc.Hosted != nil && rc.Hosted(in.SessionID)) {
		return nil
	}
	if rc.Sink != nil {
		rc.Sink.Touch(ctx, in.SessionID) // the transcript backlog first, then the request
	}
	wait := rc.Wait
	if wait <= 0 {
		wait = DefaultWait
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	req := approval.Request{
		SessionID: in.SessionID, Provider: "claude", ToolName: in.ToolName, ToolUseID: in.ToolUseID,
		Input: in.ToolInput, Suggestions: in.Suggestions, Note: "Not answered from the phone: answer in the terminal",
	}
	if in.ToolName == "AskUserQuestion" {
		req.Kind, req.Questions = approval.Question, approval.Questions(in.ToolInput)
	}
	ans, ok := rc.Broker.Ask(ctx, req)
	if !ok {
		return nil
	}
	return PermissionOutput(req, ans)
}

// PermissionOutput is the PermissionRequest hook answer for a phone decision (§3 of
// docs/server-protocols.md).
func PermissionOutput(req approval.Request, ans approval.Answer) any {
	decision := map[string]any{"behavior": "allow"}
	switch {
	case req.Kind == approval.Question:
		decision["updatedInput"] = approval.WithAnswers(req.Input, ans.Answers)
	case !ans.Allowed():
		decision = map[string]any{"behavior": "deny", "message": "Denied from the phone"}
	case ans.Decision == approval.AllowAlways && len(req.Suggestions) > 0:
		decision["updatedPermissions"] = req.Suggestions
	}
	return map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PermissionRequest", "decision": decision}}
}

// stop hands queued phone prompts to Claude when its turn ends.
func (rc *Receiver) stop(in Input) any {
	if rc.Stop == nil {
		return nil
	}
	text := rc.Stop.Pop(in.SessionID)
	if text == "" {
		return nil
	}
	if rc.Sink != nil {
		rc.Sink.Publish(in.SessionID, event.Notification{Title: "Delivered", Message: "Your queued message reached the session"})
	}
	return map[string]string{"decision": "block", "reason": text}
}

func (rc *Receiver) log() *slog.Logger {
	if rc.Log != nil {
		return rc.Log
	}
	return slog.Default()
}

func writeOutput(w http.ResponseWriter, v any) {
	if v == nil {
		v = map[string]any{}
	}
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

func loopback(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
