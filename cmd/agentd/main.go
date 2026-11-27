// Command agentd is a drop-in replacement for even-terminal that also follows and drives coding-agent
// sessions running in a terminal (docs/server-design.md).
//
//	agentd serve [flags]                 serve the API (flags: agentd serve -h)
//	agentd pair [flags]                  print the pairing URL (it contains the token)
//	agentd claude|pi [args]              run the agent where agentd can type into it (tmux or a pty relay)
//	agentd resume [id]                   go on here with a session started elsewhere (the phone)
//	agentd hooks install|uninstall|status|relay
//	agentd version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/prototux/agentd/internal/api"
	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/claude"
	"github.com/prototux/agentd/internal/codex"
	"github.com/prototux/agentd/internal/config"
	"github.com/prototux/agentd/internal/hermes"
	"github.com/prototux/agentd/internal/hooks"
	"github.com/prototux/agentd/internal/hub"
	"github.com/prototux/agentd/internal/inject"
	"github.com/prototux/agentd/internal/opencode"
	"github.com/prototux/agentd/internal/pi"
	"github.com/prototux/agentd/internal/provider"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "0.1.0-dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "serve":
		return serve(args[1:], stderr)
	case "pair":
		return pair(args[1:], stdout, stderr)
	case "hooks":
		return hooksCmd(args[1:], os.Stdin, stdout, stderr)
	case "claude", "pi":
		return wrap(args[0], args[1:], stderr)
	case "resume":
		return resume(args[1:], stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, "agentd", version)
		return 0
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	}
	fmt.Fprintf(stderr, "agentd: unknown command %q\n", args[0])
	usage(stderr)
	return 2
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage:
  agentd serve [flags]   serve the even-terminal API (agentd serve -h for flags)
  agentd pair [flags]    print the pairing URL for the app (contains the token)
  agentd claude [args]   run Claude Code so the phone can type into it as you
                         (inside tmux: as is; else on a pty relay; AGENTD_WRAP=tmux: in a new tmux session)
  agentd pi [args]       the same for pi
  agentd resume [id]     go on in this terminal with a session started on the phone
                         (default: the latest Claude or pi session of this directory)
  agentd hooks install [--settings F] [--port N] [--wait D]
                         add agentd's hooks to Claude Code's settings (backup first)
  agentd hooks uninstall [--settings F]
  agentd hooks status [--settings F] [--port N]
  agentd version
`)
}

// stack is the running server: the HTTP handler (API and hook receiver) and what shuts it down.
type stack struct {
	handler http.Handler
	close   func()
}

// build wires the hub, the approval broker, the adapters and the hook receiver.
func build(s config.Settings, log *slog.Logger) (*stack, error) {
	var reg *provider.Registry
	// agentsOf finds the session's adapter, when it has subagents. A session not found is
	// provider.ErrNotFound: the hub asks again, as it may be listed a moment later.
	agentsOf := func(ctx context.Context, id string) (provider.AgentAdapter, bool, error) {
		a, _, err := reg.Find(ctx, "", id)
		if err != nil {
			return nil, false, err
		}
		aa, ok := a.(provider.AgentAdapter)
		return aa, ok, nil
	}
	h := hub.New(func(ctx context.Context, id string) (provider.Follower, bool, error) {
		if sid, agentID, ok := hub.SplitAgentKey(id); ok { // one subagent's transcript (S11)
			aa, ok, err := agentsOf(ctx, sid)
			if errors.Is(err, provider.ErrNotFound) {
				return nil, false, nil
			}
			if !ok || err != nil {
				return nil, false, err
			}
			f, err := aa.FollowAgent(ctx, sid, agentID)
			if errors.Is(err, provider.ErrAgentNotFound) {
				return nil, false, nil
			}
			return f, err == nil, err
		}
		a, _, err := reg.Find(ctx, "", id)
		if errors.Is(err, provider.ErrNotFound) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		f, err := a.Follow(ctx, id)
		return f, err == nil, err
	}, hub.Options{Log: log, Agents: func(ctx context.Context, id string) (provider.AgentTracker, bool, error) {
		aa, ok, err := agentsOf(ctx, id)
		if !ok || err != nil {
			return nil, false, err
		}
		t, err := aa.TrackAgents(ctx, id)
		return t, err == nil, err
	}})

	secret, err := hooks.LoadSecret(s.HookSecretFile, true)
	if err != nil {
		// Without the secret every hook call is refused, which Claude Code treats as no hook.
		log.Warn("hook secret unavailable: terminal sessions will not reach the phone", "err", err)
	}
	policy := approval.NewPolicy(s.PolicyFile)
	if err := policy.Load(); err != nil {
		// Safe default: all off, as if the file were missing (never refuse to start over this).
		log.Warn("bash-auto-allow policy file unreadable or corrupt, treating as all off", "path", s.PolicyFile, "err", err)
	}
	broker := approval.NewBroker(h)
	broker.Policy, broker.Log = policy, log
	stopQueue := &inject.StopQueue{}
	tmux := &inject.Tmux{}
	term := &inject.Term{}
	receiver := &hooks.Receiver{Secret: secret, Broker: broker, Stop: stopQueue, Sink: h, Wait: s.HookWait, Log: log}
	ca := claude.New(claude.Options{
		Home: s.ClaudeHome, Bin: s.ClaudeBin, IdleTimeout: s.HostedIdle, ApprovalTimeout: s.ApprovalTimeout, DefaultCwd: s.Cwd,
		Sink: h, Broker: broker, Hooks: receiver, Stop: stopQueue, Tmux: tmux, Term: term, Log: log,
	})
	pa := pi.New(pi.Options{
		Dir: s.PiDir, Bin: s.PiBin, IdleTimeout: s.HostedIdle, ApprovalTimeout: s.ApprovalTimeout, DefaultCwd: s.Cwd,
		Extension: s.PiExtension,
		Sink:      h, Broker: broker, Tmux: tmux, Term: term, Log: log,
	})
	if s.PiExtension != "" {
		// Written again before each hosted pi starts, which refuses to start without it; this only
		// reports a problem early.
		if err := pi.InstallExtension(s.PiExtension); err != nil {
			log.Error("hosted pi sessions cannot start", "err", err)
		}
	}
	receiver.Hosted = ca.IsHosted
	receiver.AgentLabel = ca.AgentLabel
	reg = provider.NewRegistry()
	reg.Register(ca, "claude-sync")
	reg.Register(pa)
	// Codex is EXPERIMENTAL (written from its docs, never run against it) and served only where it is
	// installed or has a data directory; elsewhere the name stays accepted and answers 501, as before.
	var cx *codex.Adapter
	if codex.Available(s.CodexBin, s.CodexHome) {
		cx = codex.New(codex.Options{
			Home: s.CodexHome, Bin: s.CodexBin, IdleTimeout: s.HostedIdle, ApprovalTimeout: s.ApprovalTimeout, DefaultCwd: s.Cwd,
			Version: version, Sink: h, Broker: broker, Tmux: tmux, Log: log,
		})
		reg.Register(cx)
		log.Info("codex adapter on (experimental, untested against the real tool)")
	} else {
		reg.Plan("codex")
	}
	// opencode is EXPERIMENTAL too, on the same terms: served only where its executable or its data
	// directory exists.
	var oc *opencode.Adapter
	if opencode.Available(s.OpencodeBin, s.OpencodeData) {
		oc = opencode.New(opencode.Options{
			DataDir: s.OpencodeData, StateDir: s.OpencodeState, Bin: s.OpencodeBin, IdleTimeout: s.HostedIdle,
			ApprovalTimeout: s.ApprovalTimeout, DefaultCwd: s.Cwd, Broker: broker, Tmux: tmux, Log: log,
		})
		reg.Register(oc)
		log.Info("opencode adapter on (experimental, untested against the real tool)")
	} else {
		reg.Plan("opencode")
	}
	// Hermes is EXPERIMENTAL too, on the same terms: served only where its executable or its profile
	// directory exists. It never starts a gateway unless --hermes-start-gateway.
	var hm *hermes.Adapter
	if hermes.Available(s.HermesBin, s.HermesHome) {
		hm = hermes.New(hermes.Options{
			Home: s.HermesHome, Bin: s.HermesBin, StartGateway: s.HermesStartGateway, IdleTimeout: s.HostedIdle,
			ApprovalTimeout: s.ApprovalTimeout, DefaultCwd: s.Cwd, Broker: broker, Tmux: tmux, Log: log,
		})
		reg.Register(hm)
		log.Info("hermes adapter on (experimental, untested against the real tool)")
	} else {
		reg.Plan("hermes")
	}
	closeAdapters := func(grace time.Duration) {
		ca.Close(grace)
		pa.Close(grace)
		if cx != nil {
			cx.Close(grace)
		}
		if oc != nil {
			oc.Close(grace)
		}
		if hm != nil {
			hm.Close(grace)
		}
	}
	listed, err := servedProviders(reg, s.SessionProviders, s.SessionProvidersDefault)
	if err != nil {
		closeAdapters(time.Second)
		h.Close()
		return nil, fmt.Errorf("--session-providers: %w", err)
	}

	srv := &api.Server{
		Token: s.Token, Registry: reg, Hub: h, Version: version, Expose: s.Expose(),
		DefaultProvider: s.DefaultProvider, SessionProviders: listed, AllowCORS: s.AllowCORS, Log: log, LogRequests: s.Verbose,
		Policy: policy,
	}
	mux := http.NewServeMux()
	mux.Handle(hooks.Path, receiver) // loopback + secret, outside the token-checked API
	mux.Handle("/", srv.Handler())
	return &stack{handler: mux, close: func() {
		closeAdapters(5 * time.Second)
		h.Close()
	}}, nil
}

// servedProviders checks the providers the unfiltered /sessions lists: each must be served now and is
// named canonically (claude-sync becomes claude). A name the API accepts but this machine does not
// serve (codex, opencode or hermes where it is not installed) is left out of the default list and refused when set
// explicitly; an unknown name is always refused.
func servedProviders(reg *provider.Registry, names []string, isDefault bool) ([]string, error) {
	var out []string
	for _, n := range names {
		a, err := reg.Get(n)
		var unsupported provider.UnsupportedError
		if isDefault && errors.As(err, &unsupported) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, a.Name()) {
			out = append(out, a.Name())
		}
	}
	return out, nil
}

func serve(args []string, stderr io.Writer) int {
	log := slog.New(slog.NewTextHandler(stderr, nil))
	s, err := config.Parse(args, os.Getenv, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		log.Error("configuration", "err", err)
		return 2
	}
	bind, err := s.Bind(config.System)
	if err != nil {
		log.Error("bind", "err", err)
		return 1
	}

	st, err := build(s, log)
	if err != nil {
		log.Error("configuration", "err", err)
		return 2
	}
	defer st.close()
	handler := st.handler

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var servers []*http.Server
	errc := make(chan error, len(bind.Addrs))
	for _, addr := range bind.Addrs {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			log.Error("listen", "addr", addr, "err", err)
			for _, hs := range servers {
				hs.Close()
			}
			return 1
		}
		hs := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
		servers = append(servers, hs)
		log.Info("listening", "addr", ln.Addr().String())
		go func() { errc <- hs.Serve(ln) }()
	}
	log.Info("agentd started", "version", version, "mode", s.Mode, "advertise", bind.Advertise, "port", s.Port)

	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Error("serve", "err", err)
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, hs := range servers {
		// SSE streams never finish on their own: close what Shutdown cannot drain in time.
		if hs.Shutdown(shutdown) != nil {
			hs.Close()
		}
	}
	log.Info("agentd stopped")
	return 0
}

func pair(args []string, stdout, stderr io.Writer) int {
	s, err := config.Parse(args, os.Getenv, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "agentd pair:", err)
		return 2
	}
	bind, err := s.Bind(config.System)
	if err != nil {
		fmt.Fprintln(stderr, "agentd pair:", err)
		return 1
	}
	fmt.Fprintln(stdout, s.PairingURL(bind.Advertise))
	fmt.Fprintln(stderr, "This URL contains the server token. For a QR code: agentd pair | qrencode -t ansiutf8")
	return 0
}
