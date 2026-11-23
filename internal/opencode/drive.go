package opencode

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/provider"
)

// Driving (docs/protocols/opencode.md §5, §8):
//   - no session id: a new session on the primary server (agentd's own when none runs), then a prompt;
//   - a session on a server agentd reaches ("hosted"): POST …/prompt there. It joins a running turn the
//     way Enter does in the TUI (delivery steer, the server's default); every client of the server sees it;
//   - fork: POST …/fork, then the prompt to the copy;
//   - a session another opencode server runs ("terminal"): typed into its TUI's tmux pane between turns,
//     never prompted, resumed or forked through agentd's server, with or without force (S8);
//   - "unknown" (another server runs on the database): only with force.

func modelBody(m string) (map[string]any, error) {
	if m == "" {
		return nil, nil
	}
	m, variant, _ := strings.Cut(m, "#")
	providerID, id, ok := strings.Cut(m, "/")
	if !ok || providerID == "" || id == "" {
		return nil, provider.RequestError(`opencode models are "provider/model" (optionally "#variant")`)
	}
	out := map[string]any{"id": id, "providerID": providerID}
	if variant != "" {
		out["variant"] = variant
	}
	return out, nil
}

func (a *Adapter) Prompt(ctx context.Context, req provider.PromptRequest) (string, error) {
	if req.Drive != "" && req.Drive != provider.DriveHosted && req.Drive != provider.DriveTmux {
		return "", provider.ConflictError(fmt.Sprintf("Drive %q is not offered for opencode sessions (hosted or tmux)", req.Drive))
	}
	if req.SessionID == "" {
		return a.create(ctx, req)
	}
	s, srv, found, err := a.lookup(ctx, req.SessionID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", provider.ErrNotFound
	}
	switch {
	case s.Liveness == provider.Terminal && (req.Force || req.Fork):
		return "", provider.ErrSessionLive // S8: never a second server on a session another one runs
	case s.Liveness == provider.Terminal:
		return s.ID, a.typeInto(s, req)
	}
	if err := provider.Hostable(s, req.Force); err != nil {
		return "", err
	}
	if req.Drive == provider.DriveTmux {
		return "", provider.ConflictError("tmux is offered only for sessions another opencode server runs; this one is driven through its server")
	}
	if req.Model != "" {
		return "", provider.RequestError("model applies to new opencode sessions only")
	}
	id := s.ID
	if req.Fork {
		var v struct {
			Data sessionInfo `json:"data"`
		}
		if err := srv.do(ctx, http.MethodPost, sessionPath(s.ID, "fork"), nil, map[string]any{}, &v); err != nil {
			return "", a.driveError(err)
		}
		if !ours(v.Data.ID) {
			return "", fmt.Errorf("opencode: fork returned no session id")
		}
		id = v.Data.ID
	}
	a.claim(srv, id)
	return id, a.send(ctx, srv, id, req.Text)
}

// askRules are the permission rules of the sessions agentd creates: shell commands, edits and paths
// outside the project ask (the phone, through the broker) whatever the agent's rules say. opencode's
// default agent allows every action (§6), so without them a session started from the phone would run
// any command unasked. Session rules come after the agent's and the last match wins, so they also turn
// a configured deny of these actions into an ask (still never run unasked); "always" answers are saved
// rules, which come later still and keep working.
var askRules = []map[string]string{
	{"action": "shell", "resource": "*", "effect": "ask"},
	{"action": "edit", "resource": "*", "effect": "ask"},
	{"action": "external_directory", "resource": "*", "effect": "ask"},
}

func (a *Adapter) create(ctx context.Context, req provider.PromptRequest) (string, error) {
	cwd := firstNonEmpty(req.Cwd, a.opts.DefaultCwd)
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() || !filepath.IsAbs(cwd) {
		return "", provider.RequestError(fmt.Sprintf("cwd %q is not an absolute directory", cwd))
	}
	if req.Drive == provider.DriveTmux {
		return "", provider.ConflictError("tmux needs a session running in a terminal")
	}
	model, err := modelBody(req.Model)
	if err != nil {
		return "", err
	}
	srv, err := a.ensureServer(ctx)
	if err != nil {
		return "", err
	}
	// The location is always sent: without it the session would open in the server's own directory (§2).
	body := map[string]any{"location": map[string]any{"directory": cwd}, "permissions": askRules}
	if model != nil {
		body["model"] = model
	}
	var v struct {
		Data sessionInfo `json:"data"`
	}
	if err := srv.do(ctx, http.MethodPost, "/api/session", nil, body, &v); err != nil {
		return "", a.driveError(err)
	}
	if !ours(v.Data.ID) {
		return "", fmt.Errorf("opencode: the new session has no valid id (%q)", v.Data.ID)
	}
	a.claim(srv, v.Data.ID)
	return v.Data.ID, a.send(ctx, srv, v.Data.ID, req.Text)
}

func (a *Adapter) send(ctx context.Context, srv *server, id, text string) error {
	a.touch(srv)
	a.mu.Lock()
	a.driven[id] = true
	a.mu.Unlock()
	return a.driveError(srv.do(ctx, http.MethodPost, sessionPath(id, "prompt"), nil, map[string]any{"text": text}, nil))
}

// driveError maps the server's refusals: 400 is the request's fault, 404 a session gone, 409 a state
// that does not allow it.
func (a *Adapter) driveError(err error) error {
	var e *apiError
	switch {
	case err == nil:
		return nil
	case !errors.As(err, &e):
		return err
	case e.Status == http.StatusBadRequest:
		return provider.RequestError("opencode refused the request: " + firstNonEmpty(e.Message, e.Tag))
	case e.Status == http.StatusNotFound:
		return provider.ErrNotFound
	case e.Status == http.StatusConflict:
		return provider.ConflictError("opencode refused the request: " + firstNonEmpty(e.Message, e.Tag))
	}
	return err
}

// typeInto types a prompt into the TUI of a session another opencode server runs (§8): Enter submits.
// Only between turns: a permission prompt can be open only during one, and its keys (h, l, Enter) would
// answer it. Busy and idle come from the session's times in the shared database [I].
func (a *Adapter) typeInto(s provider.Session, req provider.PromptRequest) error {
	if req.Drive != "" && req.Drive != provider.DriveTmux {
		return provider.ConflictError(fmt.Sprintf("Drive %q is not offered for this session: another opencode server runs it (tmux only)", req.Drive))
	}
	p, ok := a.pane(s.PID)
	if !ok {
		return provider.ConflictError("Session is run by another opencode server (a --standalone client) without a tmux pane agentd can type into")
	}
	if s.Status != event.SessionIdle {
		return provider.ConflictError("opencode is running a turn in its terminal: agentd types into it only between turns, when no permission prompt can be open")
	}
	return a.opts.Tmux.SendTextWait(p, req.Text, a.opts.KeyDelay)
}

func (a *Adapter) Interrupt(ctx context.Context, id string) error {
	s, srv, found, err := a.lookup(ctx, id)
	if err != nil {
		return err
	}
	if !found {
		return provider.ErrNotFound
	}
	switch s.Liveness {
	case provider.Terminal:
		if p, ok := a.pane(s.PID); ok {
			return a.opts.Tmux.Interrupt(p) // Escape: session.interrupt in the default keymap
		}
		return provider.ConflictError("Session is run by another opencode server and has no tmux pane: it cannot be interrupted from here")
	case provider.Unknown:
		if !a.contested(id) { // agentd's own server runs it: that one can stop its turn
			return provider.ConflictError("Another opencode server may run this session; only the server that runs a turn can interrupt it")
		}
	}
	var v struct {
		Interrupted bool `json:"interrupted"`
	}
	if err := srv.do(ctx, http.MethodPost, sessionPath(id, "interrupt"), nil, nil, &v); err != nil {
		return a.driveError(err)
	}
	if !v.Interrupted {
		return provider.RequestError("Session is not running")
	}
	a.cancelSession(id)
	return nil
}

func (a *Adapter) Permission(_ context.Context, id, reqID, decision string) error {
	if a.opts.Broker == nil {
		return provider.RequestError("No permission pending")
	}
	return a.opts.Broker.Permission(id, reqID, decision)
}

func (a *Adapter) Question(_ context.Context, id, reqID string, answers map[string]string) error {
	if a.opts.Broker == nil {
		return provider.RequestError("No question pending")
	}
	return a.opts.Broker.Question(id, reqID, answers)
}
