package claude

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
	"github.com/prototux/agentd/internal/inject"
	"github.com/prototux/agentd/internal/procscan"
	"github.com/prototux/agentd/internal/provider"
)

// forkTimeout bounds the wait for a forked process to report its new id.
const forkTimeout = 60 * time.Second

// errNoHosting refuses to start processes in an adapter without a sink (nobody would see the output).
var errNoHosting = errors.New("agentd cannot host sessions in this mode")

// Prompt sends a prompt (POST /prompt):
//   - no session id: a new hosted session;
//   - a hosted session: its process (queued behind a running turn);
//   - fork: a hosted copy under a new id (--fork-session), whatever runs the original;
//   - a terminal session: typed into its tmux pane, posted to its inbox, or queued for its Stop hook;
//     never hosted, even with force (409 session_live);
//   - an ended session: resumed as a hosted process under the same id; one of unknown liveness only
//     with force.
func (a *Adapter) Prompt(ctx context.Context, req provider.PromptRequest) (string, error) {
	if req.SessionID == "" {
		return a.startNew(ctx, req)
	}
	if !req.Fork {
		if h, ok := a.hostedSession(req.SessionID); ok && !a.takenOver(req.SessionID, h) {
			if err := h.prompt(req.Text); err == nil {
				return req.SessionID, nil
			} else if !errors.Is(err, errClosing) {
				return "", err
			}
			a.waitExit(ctx, h) // ended by the idle timeout just now: resume it below
		}
	}
	s, ok, err := a.Lookup(ctx, req.SessionID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", provider.ErrNotFound
	}
	switch {
	case req.Fork:
		return a.startFork(ctx, s, req)
	case s.Liveness == provider.Terminal && !req.Force:
		return s.ID, a.deliver(ctx, s, req)
	}
	if err := provider.Hostable(s, req.Force); err != nil {
		return "", err
	}
	return a.startResume(ctx, s, req)
}

func (a *Adapter) waitExit(ctx context.Context, h *hosted) {
	t := time.NewTimer(10 * time.Second)
	defer t.Stop()
	select {
	case <-h.exited:
	case <-t.C:
	case <-ctx.Done():
	}
}

func (a *Adapter) startNew(ctx context.Context, req provider.PromptRequest) (string, error) {
	if a.opts.Sink == nil {
		return "", errNoHosting
	}
	cwd := firstNonEmpty(req.Cwd, a.opts.DefaultCwd)
	if !filepath.IsAbs(cwd) {
		return "", provider.RequestError(fmt.Sprintf("cwd %q is not an absolute path", cwd))
	}
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() {
		return "", provider.RequestError(fmt.Sprintf("cwd %q is not a directory", cwd))
	}
	id := ids.UUID()
	a.startMu.Lock()
	h, err := a.start(startSpec{id: id, cwd: cwd, model: req.Model})
	a.startMu.Unlock()
	if err != nil {
		return "", err
	}
	return id, h.prompt(req.Text)
}

func (a *Adapter) startResume(ctx context.Context, s provider.Session, req provider.PromptRequest) (string, error) {
	if a.opts.Sink == nil {
		return "", errNoHosting
	}
	a.startMu.Lock()
	for retried := false; ; retried = true {
		h, ok := a.hostedSession(s.ID) // another prompt started it meanwhile
		if !ok {
			break
		}
		a.startMu.Unlock()
		err := h.prompt(req.Text)
		if !errors.Is(err, errClosing) || retried {
			return s.ID, err
		}
		a.waitExit(ctx, h) // it is ending (idle timeout, crash): start a new one
		a.startMu.Lock()
	}
	cwd, err := a.sessionCwd(s)
	if err != nil {
		a.startMu.Unlock()
		return "", err
	}
	// The history goes into the buffer before the process adds to it; from now on the process output
	// is the source and the follower only keeps its place.
	a.opts.Sink.Touch(ctx, s.ID)
	h, err := a.start(startSpec{id: s.ID, resume: true, cwd: cwd, model: req.Model})
	a.startMu.Unlock()
	if err != nil {
		return "", err
	}
	if s.Liveness == provider.Unknown {
		a.log().Warn("hosting a session of unknown liveness (force)", "session", s.ID)
	}
	return s.ID, h.prompt(req.Text)
}

func (a *Adapter) startFork(ctx context.Context, s provider.Session, req provider.PromptRequest) (string, error) {
	if a.opts.Sink == nil {
		return "", errNoHosting
	}
	cwd, err := a.sessionCwd(s)
	if err != nil {
		return "", err
	}
	h, err := a.start(startSpec{id: s.ID, fork: true, cwd: cwd, model: req.Model})
	if err != nil {
		return "", err
	}
	if err := h.prompt(req.Text); err != nil {
		h.close()
		return "", err
	}
	id, err := h.waitID(ctx, forkTimeout)
	if err != nil {
		h.close()
		h.kill()
		return "", err
	}
	return id, nil
}

// sessionCwd is where to run a session: --resume looks for the transcript in the project directory
// of the process's cwd.
func (a *Adapter) sessionCwd(s provider.Session) (string, error) {
	cwd := s.Cwd
	if cwd == "" {
		return "", provider.RequestError("The session's directory is unknown")
	}
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() {
		return "", provider.RequestError(fmt.Sprintf("The session's directory %q no longer exists", cwd))
	}
	return cwd, nil
}

// terminalDrive works out how the phone can reach a session that runs in a terminal.
func (a *Adapter) terminalDrive(s provider.Session, reg *RegEntry) provider.Drive {
	d := provider.Drive{Prompt: provider.DriveNone}
	methods := a.methods(s, reg, false)
	if len(methods) > 0 {
		d.Prompt = methods[0]
	}
	if a.opts.Hooks != nil && a.opts.Hooks.Hooked(s.ID) {
		d.CanApprove, d.CanAnswer = true, true
	}
	if _, ok := a.pane(s); ok {
		d.CanAbort = true
	} else if _, ok := a.relay(s); ok {
		d.CanAbort = true
	}
	return d
}

// methods lists the delivery methods a terminal session offers, best first: tmux and agentd's pty
// relay type the words as the user's, the inbox delivers them as another session's message, the Stop
// hook only when a turn ends (so only for a running turn, unless asked for by name).
func (a *Adapter) methods(s provider.Session, reg *RegEntry, explicit bool) []string {
	var out []string
	if _, ok := a.pane(s); ok {
		out = append(out, provider.DriveTmux)
	}
	if _, ok := a.relay(s); ok {
		out = append(out, provider.DrivePTY)
	}
	if reg != nil && reg.MessagingSocketPath != "" {
		if _, err := inject.PeerToken(filepath.Join(a.opts.Home, "sessions"), reg.PID, reg.ProcStart); err == nil {
			out = append(out, provider.DriveInbox)
		}
	}
	if a.opts.Stop != nil && a.opts.Hooks != nil && a.opts.Hooks.Hooked(s.ID) && (explicit || s.Status != event.SessionIdle) {
		out = append(out, provider.DriveStopHook)
	}
	return out
}

func (a *Adapter) pane(s provider.Session) (inject.Pane, bool) {
	if a.opts.Tmux == nil || s.PID <= 0 {
		return inject.Pane{}, false
	}
	return a.opts.Tmux.PaneFor(s.PID)
}

func (a *Adapter) relay(s provider.Session) (inject.Relay, bool) {
	if a.opts.Term == nil || s.PID <= 0 {
		return inject.Relay{}, false
	}
	return a.opts.Term.RelayFor(s.PID)
}

// deliver sends a prompt to a terminal session by the best method, or the one the client named.
func (a *Adapter) deliver(ctx context.Context, s provider.Session, req provider.PromptRequest) error {
	var reg *RegEntry
	if e, ok := a.reg.get(s.ID); ok {
		reg = &e
	}
	methods := a.methods(s, reg, req.Drive != "")
	method := provider.DriveNone
	switch {
	case req.Drive != "" && slices.Contains(methods, req.Drive):
		method = req.Drive
	case req.Drive != "":
		return provider.ConflictError(fmt.Sprintf("Session cannot be driven by %q (available: %v)", req.Drive, methods))
	case len(methods) > 0:
		method = methods[0]
	}
	switch method {
	case provider.DriveTmux:
		if err := a.tmuxSafe(s); err != nil {
			return err
		}
		p, _ := a.pane(s)
		return a.opts.Tmux.SendText(p, req.Text)
	case provider.DrivePTY:
		if err := a.tmuxSafe(s); err != nil {
			return err
		}
		r, _ := a.relay(s)
		return a.opts.Term.SendText(r, req.Text, 50*time.Millisecond)
	case provider.DriveInbox:
		tok, err := inject.PeerToken(filepath.Join(a.opts.Home, "sessions"), reg.PID, reg.ProcStart)
		if err != nil {
			return err
		}
		return inject.Inbox(reg.MessagingSocketPath, tok, req.Text)
	case provider.DriveStopHook:
		// The Stop hook fires only when a turn ends: refuse (unless asked for by name) when the session
		// is idle now, not 500 ms ago, so the text does not wait silently for some later turn.
		if e, ok := a.reg.fresh(s.ID); ok && e.State() == event.SessionIdle && req.Drive == "" {
			return provider.ConflictError("Session is idle: a queued message would wait for its next turn (send with drive \"stophook\" to queue it anyway)")
		}
		a.opts.Stop.Push(s.ID, req.Text)
		if a.opts.Sink != nil {
			a.opts.Sink.Publish(s.ID, event.Notification{Title: "Queued", Message: "Delivered when the current turn ends"})
		}
		return nil
	}
	return provider.ErrSessionLive
}

// tmuxSafe refuses to type into a pane (or a relay's pty) that may show a permission or question
// dialog: the text would answer it (a leading digit picks an option, Enter confirms the highlighted "Yes"). Every source that
// can know says no dialog is open: the broker (a PermissionRequest hook waits), the hook receiver (a
// dialog opened and its tool call has not finished), and the registry read now, not from the cache.
// A session that neither the registry nor the hooks report on cannot show its state, so it is refused
// too. A dialog opening between these checks and the keys is a race that remains.
func (a *Adapter) tmuxSafe(s provider.Session) error {
	waiting := provider.ConflictError("Session is waiting for an answer in the terminal")
	if a.opts.Broker != nil && a.opts.Broker.Pending(s.ID) {
		return waiting
	}
	hooked := a.opts.Hooks != nil && a.opts.Hooks.Hooked(s.ID)
	if hooked && a.opts.Hooks.DialogOpen(s.ID) {
		return waiting
	}
	e, registered := a.reg.fresh(s.ID)
	switch {
	case registered && e.State() == event.SessionAwaiting:
		return waiting
	case !registered && !hooked:
		return provider.ConflictError("Session state is unknown (no registry entry, no hooks): typing could answer a dialog")
	}
	return nil
}

func (a *Adapter) Interrupt(ctx context.Context, id string) error {
	if h, ok := a.hostedSession(id); ok && !a.takenOver(id, h) {
		return h.interrupt()
	}
	s, ok, err := a.Lookup(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return provider.ErrNotFound
	}
	if s.Liveness != provider.Terminal {
		return provider.RequestError("Session is not running")
	}
	if p, ok := a.pane(s); ok {
		return a.opts.Tmux.Interrupt(p)
	}
	if r, ok := a.relay(s); ok {
		return a.opts.Term.Interrupt(r)
	}
	return provider.ConflictError("Session is running in a terminal and cannot be interrupted from here")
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

// takenOver reports whether a process other than the hosted one has the session open: the user
// resumed it in a terminal ("agentd resume", claude --resume) to go on there. The hosted process is
// then asked to end (stdin closed; a running turn finishes first) and the terminal's process is the
// session's from now on, so one conversation never runs in two processes.
func (a *Adapter) takenOver(id string, h *hosted) bool {
	if h.hasYielded() {
		return true
	}
	pid := h.pid()
	other := 0
	if e, ok := a.reg.other(id, pid); ok {
		other = e.PID
	} else {
		for _, p := range a.running() {
			if p.PID != pid && procscan.Flag(p.Args, "--resume", "-r", "--session-id") == id && !slices.Contains(p.Args, "--fork-session") {
				other = p.PID
				break
			}
		}
	}
	if other == 0 {
		return false
	}
	if h.yield() {
		a.log().Info("session resumed in a terminal: ending its hosted process", "session", id, "terminal_pid", other)
	}
	return true
}

// hostedPIDs lists the processes agentd hosts, which are not terminal sessions.
func (a *Adapter) hostedPIDs() map[int]bool {
	a.hmu.Lock()
	defer a.hmu.Unlock()
	out := make(map[int]bool, len(a.hosts))
	for _, h := range a.hosts {
		out[h.pid()] = true
	}
	return out
}

// hostedIDs lists the hosted sessions.
func (a *Adapter) hostedIDs() []string {
	a.hmu.Lock()
	defer a.hmu.Unlock()
	out := make([]string, 0, len(a.hosts))
	for id := range a.hosts {
		out = append(out, id)
	}
	return out
}

// hostedOnly describes a hosted session that has no transcript yet.
func (a *Adapter) hostedOnly(id string) (provider.Session, bool) {
	h, ok := a.hostedSession(id)
	if !ok {
		return provider.Session{}, false
	}
	s := provider.Session{ID: id, Provider: Name, Cwd: h.cwd, Updated: h.started}
	a.live(&s, nil, nil)
	return s, true
}

// hostedEnded runs when a hosted process exits: the follower catches up silently with what the
// process wrote to the transcript.
func (a *Adapter) hostedEnded(id string) {
	a.mu.Lock()
	f := a.followers[id]
	delete(a.paths, id) // a fork's transcript path is new
	a.mu.Unlock()
	if f != nil {
		f.drain()
		return
	}
	// No follower yet: remember where the process's part ends, so terminal turns after it are shown.
	if p, ok := a.path(id); ok {
		if fi, err := os.Stat(p); err == nil {
			a.hmu.Lock()
			a.hostedUntil[id] = fi.Size()
			a.hmu.Unlock()
		}
	}
}

// Close ends every hosted process: stdin closed, then SIGTERM to those still running after the grace.
func (a *Adapter) Close(grace time.Duration) {
	a.hmu.Lock()
	hosts := make([]*hosted, 0, len(a.hosts))
	for _, h := range a.hosts {
		hosts = append(hosts, h)
	}
	a.hmu.Unlock()
	for _, h := range hosts {
		h.close()
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	for _, h := range hosts {
		select {
		case <-h.exited:
		case <-timer.C:
			for _, x := range hosts {
				x.kill()
			}
			return
		}
	}
}
