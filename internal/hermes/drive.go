package hermes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/ids"
	"github.com/prototux/agentd/internal/provider"
)

// Driving (docs/protocols/hermes.md §3.6, §5, §6):
//   - no session id: session.create (source cli, so the owner's pickers list it) in the request's cwd,
//     attach, prompt.submit. Without a running gateway: 409, unless --hermes-start-gateway;
//   - a session agentd holds (hosted): prompt.submit. While a turn runs Hermes steers, redirects or
//     queues it per its busy-input setting;
//   - an ended (stored) session: session.resume (which adopts it), then prompt.submit;
//   - a session another client holds (terminal): typed into its classic CLI's tmux pane between turns,
//     never resumed, prompted or forked through the gateway, force or not (S8, provisional);
//   - fork: 501, the branch mutation's shape is not documented (§3.6).

func (a *Adapter) Prompt(ctx context.Context, req provider.PromptRequest) (string, error) {
	if req.Drive != "" && req.Drive != provider.DriveHosted && req.Drive != provider.DriveTmux {
		return "", provider.ConflictError(fmt.Sprintf("Drive %q is not offered for Hermes sessions (hosted or tmux)", req.Drive))
	}
	if req.SessionID == "" {
		return a.create(ctx, req)
	}
	s, g, found, err := a.lookup(ctx, req.SessionID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", provider.ErrNotFound
	}
	if s.Liveness == provider.Terminal {
		if req.Force || req.Fork {
			return "", provider.ErrSessionLive
		}
		return s.ID, a.typeInto(s, req)
	}
	if req.Fork {
		return "", notImplemented("Forking a Hermes session is not implemented: the gateway's branch mutation (session.mutate) is not documented (docs/protocols/hermes.md §3.6)")
	}
	if err := provider.Hostable(s, req.Force); err != nil {
		return "", err
	}
	if req.Drive == provider.DriveTmux {
		return "", provider.ConflictError("tmux is offered only for Hermes sessions another client holds; this one is driven through the gateway")
	}
	if req.Model != "" {
		return "", provider.RequestError("model applies to new Hermes sessions only")
	}
	if !a.hosts(g, s.ID) {
		if err := a.attach(ctx, g, s.ID); err != nil {
			return "", err
		}
	}
	return s.ID, a.submit(ctx, g, s.ID, req.Text)
}

func (a *Adapter) create(ctx context.Context, req provider.PromptRequest) (string, error) {
	cwd := firstNonEmpty(req.Cwd, a.opts.DefaultCwd)
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() || !filepath.IsAbs(cwd) {
		return "", provider.RequestError(fmt.Sprintf("cwd %q is not an absolute directory", cwd))
	}
	if req.Drive == provider.DriveTmux {
		return "", provider.ConflictError("tmux needs a session running in a terminal")
	}
	g, err := a.connect(ctx, a.opts.StartGateway)
	if err != nil {
		return "", err
	}
	// A retry with the same request_id is idempotent (§3.6); the launch fields are frozen here.
	params := map[string]any{"request_id": "agentd-" + ids.Hex(12), "source": "cli", "cwd": cwd}
	if req.Model != "" {
		if len(g.create) > 0 && !slices.Contains(g.create, "model") {
			return "", provider.RequestError("This Hermes gateway takes no model for new sessions")
		}
		params["model"] = req.Model
	}
	if slices.Contains(g.create, "client") { // attribution only, sent when described (§3.6)
		params["client"] = map[string]any{"name": "agentd"}
	}
	var snap snapshot
	if err := g.call(ctx, "session.create", params, &snap); err != nil {
		return "", driveError(err)
	}
	if !provider.ValidID(snap.SessionID) {
		return "", fmt.Errorf("hermes: the new session has no valid id (%q)", snap.SessionID)
	}
	if snap.SubscriptionID != "" {
		a.adopt(g, snap.SessionID, snap)
	} else if err := a.attach(ctx, g, snap.SessionID); err != nil {
		return "", err
	}
	return snap.SessionID, a.submit(ctx, g, snap.SessionID, req.Text)
}

// submit admits a prompt. The receipt is durable admission, not the turn's end (§3.6).
func (a *Adapter) submit(ctx context.Context, g *gateway, id, text string) error {
	var rec struct {
		Status              string `json:"status"`
		ExecutionGeneration int64  `json:"execution_generation"`
	}
	err := g.call(ctx, "prompt.submit", map[string]any{"session_id": id, "text": text, "submission_id": "agentd-" + ids.Hex(8)}, &rec)
	if err != nil {
		return driveError(err)
	}
	a.touch(id, rec.ExecutionGeneration)
	a.forgetListing()
	return nil
}

// typeInto types a prompt into the classic CLI of a session another client holds (§5): text, then
// Enter. Only between turns: during one, an approval panel may be open, and its digit keys would
// answer it; typing into a running turn would also redirect it.
func (a *Adapter) typeInto(s provider.Session, req provider.PromptRequest) error {
	if req.Drive != "" && req.Drive != provider.DriveTmux {
		return provider.ConflictError(fmt.Sprintf("Drive %q is not offered for this session: another Hermes client holds it (tmux only)", req.Drive))
	}
	if s.Drive.Prompt != provider.DriveTmux {
		return provider.ConflictError("Session is held by another Hermes client without a classic CLI in a tmux pane agentd can type into")
	}
	p, ok := a.pane(s.PID)
	if !ok {
		return provider.ConflictError("Session is held by another Hermes client without a tmux pane agentd can type into")
	}
	if s.Status != event.SessionIdle {
		return provider.ConflictError("Hermes is running a turn in its terminal: agentd types into it only between turns, when no approval panel can be open")
	}
	return a.opts.Tmux.SendTextWait(p, req.Text, a.opts.KeyDelay)
}

func (a *Adapter) Interrupt(ctx context.Context, id string) error {
	s, g, found, err := a.lookup(ctx, id)
	if err != nil {
		return err
	}
	if !found {
		return provider.ErrNotFound
	}
	if s.Status == event.SessionIdle {
		return provider.RequestError("Session is not running")
	}
	switch s.Liveness {
	case provider.Terminal:
		// Ctrl+C once: a second press within 2 s would exit the CLI (§5), so a repeat (a double tap on
		// the phone, a retried request) is refused for a while after the last one sent to that pane.
		if p, ok := a.pane(s.PID); ok && s.Drive.Prompt == provider.DriveTmux {
			if !a.claimCtrlC(p.ID) {
				return provider.ConflictError("Interrupt already sent: a second Ctrl+C within 2 s would exit the Hermes CLI")
			}
			err := a.opts.Tmux.SendKey(p, "C-c")
			a.forgetListing() // the turn's state changes; the next listing reads it again
			return err
		}
		return provider.ConflictError("Session is held by another Hermes client without a tmux pane: only that client can interrupt it")
	case provider.Hosted:
	default:
		return provider.RequestError("Session is not running")
	}
	err = g.call(ctx, "session.interrupt", map[string]any{"session_id": id, "execution_generation": a.generation(id)}, nil)
	var re *rpcError
	if errors.As(err, &re) && re.has("stale_generation") {
		return provider.ConflictError("The Hermes turn moved on before the interrupt arrived: try again")
	}
	if err != nil {
		return driveError(err)
	}
	a.cancelSession(id)
	a.forgetListing()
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

// ctrlCGap is how long after a Ctrl+C another one to the same pane is refused: more than the CLI's 2 s
// double-press window (§5), with a margin for keys that tmux delivers late.
const ctrlCGap = 3 * time.Second

// claimCtrlC records a Ctrl+C for a tmux pane; false when one was sent there within ctrlCGap.
func (a *Adapter) claimCtrlC(pane string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if at, ok := a.ctrlC[pane]; ok && time.Since(at) < ctrlCGap {
		return false
	}
	for p, at := range a.ctrlC { // keep the map small
		if time.Since(at) >= ctrlCGap {
			delete(a.ctrlC, p)
		}
	}
	a.ctrlC[pane] = time.Now()
	return true
}
