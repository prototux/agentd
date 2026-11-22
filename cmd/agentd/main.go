// Command agentd is a drop-in replacement for even-terminal that also follows coding-agent sessions
// running in a terminal (docs/server-design.md).
//
//	agentd serve [flags]   serve the API (flags: agentd serve -h)
//	agentd pair [flags]    print the pairing URL (it contains the token)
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
	"syscall"
	"time"

	"net.prototux/agentd/internal/api"
	"net.prototux/agentd/internal/claude"
	"net.prototux/agentd/internal/config"
	"net.prototux/agentd/internal/hub"
	"net.prototux/agentd/internal/pi"
	"net.prototux/agentd/internal/provider"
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
  agentd version
`)
}

func registry(s config.Settings) *provider.Registry {
	r := provider.NewRegistry()
	r.Register(claude.New(claude.Options{Home: s.ClaudeHome}), "claude-sync")
	r.Register(pi.New(pi.Options{Dir: s.PiDir}))
	r.Plan("codex") // accepted by the API, not served yet; opencode and hermes register here later
	return r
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

	reg := registry(s)
	h := hub.New(func(ctx context.Context, id string) (provider.Follower, bool, error) {
		a, _, err := reg.Find(ctx, "", id)
		if errors.Is(err, provider.ErrNotFound) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		f, err := a.Follow(ctx, id)
		return f, err == nil, err
	}, hub.Options{Log: log})
	defer h.Close()

	srv := &api.Server{
		Token: s.Token, Registry: reg, Hub: h, Version: version, Expose: s.Expose(),
		DefaultProvider: s.DefaultProvider, AllowCORS: s.AllowCORS, Log: log, LogRequests: s.Verbose,
	}
	handler := srv.Handler()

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
