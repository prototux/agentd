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
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/inject"
	"github.com/prototux/agentd/internal/provider"
)

// Path is where the receiver is mounted.
const Path = "/hooks/claude"

// Header carries the relay's proof that it holds the shared secret (auth.go).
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
	// AgentID and AgentType are set when the hook fires inside a subagent (S11).
	AgentID   string `json:"agent_id"`
	AgentType string `json:"agent_type"`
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
	// AgentLabel names a session's subagent for the phone (its description); nil or "" falls back to
	// the hook's agent_type.
	AgentLabel func(sessionID, agentID string) string
	Wait       time.Duration
	Log        *slog.Logger

	nonces nonces

	mu   sync.Mutex
	seen map[string]time.Time // sessions that called a hook, until SessionEnd
	// calls are the tool calls of a session between PreToolUse and PostToolUse (tool_use_id -> tool
	// name and input), so a PermissionRequest, which carries no tool_use_id, can be matched to one.
	calls map[string]map[string]string
	// dialogs are the permission dialogs a session has open in its terminal, by tool_use_id ("" when
	// the call could not be matched): from PermissionRequest to that call's PostToolUse, or to the end
	// of the turn.
	dialogs map[string]map[string]bool
}

// Hooked reports whether a session has called a hook since it started (its permission requests reach
// the phone).
func (rc *Receiver) Hooked(id string) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	_, ok := rc.seen[id]
	return ok
}

// DialogOpen reports whether the session may show a permission dialog in its terminal: keys typed
// into its pane would answer the dialog (Enter picks "Yes") instead of reaching the prompt.
func (rc *Receiver) DialogOpen(id string) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return len(rc.dialogs[id]) > 0
}

// mark records a hook call: the session is hooked, and its open tool calls and dialogs change. It
// returns the tool_use_id a PermissionRequest is about ("" when unknown).
func (rc *Receiver) mark(in Input) string {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.seen == nil {
		rc.seen, rc.calls, rc.dialogs = map[string]time.Time{}, map[string]map[string]string{}, map[string]map[string]bool{}
	}
	id := in.SessionID
	switch in.Event {
	case "SessionEnd":
		delete(rc.seen, id)
		delete(rc.calls, id)
		delete(rc.dialogs, id)
		return ""
	case "Stop", "UserPromptSubmit": // a turn ended or a new one starts: no dialog is open
		delete(rc.calls, id)
		delete(rc.dialogs, id)
	case "PreToolUse":
		if in.ToolUseID != "" {
			if rc.calls[id] == nil {
				rc.calls[id] = map[string]string{}
			}
			rc.calls[id][in.ToolUseID] = callKey(in.ToolName, in.ToolInput)
		}
	case "PostToolUse", "PostToolUseFailure":
		delete(rc.calls[id], in.ToolUseID)
		delete(rc.dialogs[id], in.ToolUseID)
	case "PermissionRequest":
		use := in.ToolUseID
		if use == "" {
			key := callKey(in.ToolName, in.ToolInput)
			for u, k := range rc.calls[id] {
				if k == key && !rc.dialogs[id][u] {
					use = u
					break
				}
			}
		}
		if rc.dialogs[id] == nil {
			rc.dialogs[id] = map[string]bool{}
		}
		rc.dialogs[id][use] = true
		rc.seen[id] = time.Now()
		return use
	}
	rc.seen[id] = time.Now()
	return ""
}

// callKey identifies a tool call by name and input (json.Marshal sorts map keys).
func callKey(tool string, input map[string]any) string {
	b, _ := json.Marshal(input)
	return tool + "\x00" + string(b)
}

func (rc *Receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Loopback peers only, and never a request a reverse proxy forwarded (it connects from loopback
	// on behalf of anyone).
	if !loopback(r.RemoteAddr) || r.Header.Get("Forwarded") != "" || r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Real-IP") != "" {
		http.Error(w, "loopback only", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	nonce, err := rc.nonces.verify(rc.Secret, r.Header.Get(Header), data, time.Now())
	if err != nil {
		rc.log().Warn("hook call refused", "remote", r.RemoteAddr, "reason", err)
		http.Error(w, "bad secret", http.StatusForbidden)
		return
	}
	reply := func(v any) {
		if v == nil {
			v = map[string]any{}
		}
		b, _ := json.Marshal(v)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(ReplyHeader, ReplyMAC(rc.Secret, nonce, b))
		_, _ = w.Write(b)
	}
	var in Input
	if json.Unmarshal(data, &in) != nil {
		reply(nil) // fail open
		return
	}
	if in.Event == "Ping" { // agentd hooks status
		reply(map[string]any{"agentd": true})
		return
	}
	if in.SessionID == "" {
		reply(nil)
		return
	}
	use := rc.mark(in)
	switch in.Event {
	case "SessionEnd":
		if rc.Stop != nil {
			if n := rc.Stop.Clear(in.SessionID); n > 0 {
				rc.notify(in.SessionID, "Not delivered", fmt.Sprintf("The session ended; %d queued message(s) were dropped", n))
			}
		}
		reply(nil)
	case "PermissionRequest":
		if in.ToolUseID == "" {
			in.ToolUseID = use // the matching PreToolUse's id: the app can tie the request to the tool
		}
		reply(rc.permission(r.Context(), in))
	case "Stop":
		reply(rc.stop(in))
	default:
		reply(nil)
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
		AgentID: in.AgentID,
	}
	if in.AgentID != "" {
		if rc.AgentLabel != nil {
			req.AgentLabel = rc.AgentLabel(in.SessionID, in.AgentID)
		}
		req.AgentLabel = cmp.Or(req.AgentLabel, in.AgentType)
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

func (rc *Receiver) notify(id, title, msg string) {
	if rc.Sink != nil {
		rc.Sink.Publish(id, event.Notification{Title: title, Message: msg})
	}
}

// stop hands queued phone prompts to Claude when its turn ends.
func (rc *Receiver) stop(in Input) any {
	if rc.Stop == nil {
		return nil
	}
	text, stale := rc.Stop.Pop(in.SessionID)
	if stale > 0 {
		rc.notify(in.SessionID, "Not delivered", fmt.Sprintf("%d queued message(s) were too old to send", stale))
	}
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

func loopback(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
