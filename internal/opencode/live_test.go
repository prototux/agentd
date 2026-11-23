package opencode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/inject"
	"github.com/prototux/agentd/internal/procscan"
	"github.com/prototux/agentd/internal/provider"
)

// addProc puts a process into the fake /proc: its argv, its parent, and its terminal (tty 34817, in the
// foreground) for the tmux pane check.
func addProc(t *testing.T, root string, pid, parent int, args ...string) {
	t.Helper()
	p := strconv.Itoa(pid)
	dir := filepath.Join(root, p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.Join(args, "\x00")+"\x00"), 0o644)
	os.WriteFile(filepath.Join(dir, "stat"), []byte(p+" (opencode) S "+strconv.Itoa(parent)+" "+p+" "+p+" 34817 "+p+" 0\n"), 0o644)
}

func TestSubcommand(t *testing.T) {
	for args, want := range map[string]string{
		"opencode":                         "",
		"opencode serve --stdio":           "serve",
		"node /usr/lib/x/opencode serve":   "serve",
		"opencode --session ses_1":         "",
		"opencode run --session ses_1 hi":  "run",
		"bun /home/u/.bun/bin/opencode -c": "",
	} {
		if got := subcommand(strings.Fields(args)); got != want {
			t.Errorf("%q: %q, want %q", args, got, want)
		}
	}
}

// TestLiveness: which sessions agentd may run in its server, from the opencode processes outside it.
func TestLiveness(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.addFixtures(t)
	// This process plays the --standalone TUI.
	standalone := os.Getpid()
	addProc(t, e.proc, sharedPID, 1, "opencode", "serve", "--service")                        // the shared service: ignored
	addProc(t, e.proc, sharedPID+1, sharedPID, "opencode", "serve", "--stdio", "--port", "0") // its child: ignored
	addProc(t, e.proc, 300, 1, "opencode", "--session", untitledID)                           // a client of the shared service
	addProc(t, e.proc, standalone, 1, "opencode", "--standalone", "--session", fixtureID)

	s, _, _ := e.a.Lookup(ctx, untitledID)
	if s.Liveness != provider.Hosted {
		t.Fatalf("client of the shared service: %+v", s)
	}
	s, _, _ = e.a.Lookup(ctx, fixtureID)
	if s.Liveness != provider.Terminal || s.Drive.Prompt != provider.DriveNone || s.Drive.CanApprove || s.PID != standalone {
		t.Fatalf("standalone TUI: %+v", s)
	}
	// Never prompted, resumed or forked through agentd's server (S8); no pane: 409.
	var conflict provider.ConflictError
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: fixtureID}); !errors.As(err, &conflict) {
		t.Fatalf("prompt: %v", err)
	}
	for _, req := range []provider.PromptRequest{{Text: "x", SessionID: fixtureID, Force: true}, {Text: "x", SessionID: fixtureID, Fork: true}} {
		if _, err := e.a.Prompt(ctx, req); !errors.Is(err, provider.ErrSessionLive) {
			t.Fatalf("%+v: %v", req, err)
		}
	}
	if err := e.a.Interrupt(ctx, fixtureID); !errors.As(err, &conflict) {
		t.Fatalf("interrupt: %v", err)
	}

	// The standalone TUI's own server makes every other session unknown: force needed.
	addProc(t, e.proc, 400, standalone, "opencode", "serve", "--stdio", "--port", "0")
	s, _, _ = e.a.Lookup(ctx, untitledID)
	if s.Liveness != provider.Unknown || s.Drive.Prompt != provider.DriveNone {
		t.Fatalf("with another server: %+v", s)
	}
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "hello", SessionID: untitledID}); !errors.As(err, &conflict) {
		t.Fatalf("unknown without force: %v", err)
	}
	if err := e.a.Interrupt(ctx, untitledID); !errors.As(err, &conflict) {
		t.Fatalf("interrupt unknown: %v", err)
	}
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "hello", SessionID: untitledID, Force: true}); err != nil {
		t.Fatalf("unknown with force: %v", err)
	}
	if r := last[event.Result](t, until(t, e.h, untitledID, is[event.Result], 1)); r.Text != "echo: hello" {
		t.Fatalf("%+v", r)
	}
}

// TestTmuxDriving: a --standalone TUI in a tmux pane is typed into between turns only.
func TestTmuxDriving(t *testing.T) {
	ctx := context.Background()
	pid := os.Getpid()
	var calls []string
	var e *env
	e = newEnv(t, func(o *Options) {
		o.Tmux = &inject.Tmux{Proc: procscan.Scanner{Root: o.Proc.Root}, TTYDev: func(string) (uint64, bool) { return 34817, true },
			Run: func(_ []byte, args ...string) ([]byte, error) {
				if args[0] == "list-panes" {
					return []byte("%7\t" + strconv.Itoa(pid) + "\tdev\t0\t/dev/pts/1\n"), nil
				}
				calls = append(calls, strings.Join(args, " "))
				return nil, nil
			}}
	})
	e.addFixtures(t)
	addProc(t, e.proc, pid, 1, "opencode", "--standalone", "--session", fixtureID)

	s, _, _ := e.a.Lookup(ctx, fixtureID)
	if s.Liveness != provider.Terminal || s.Drive.Prompt != provider.DriveTmux || !s.Drive.CanAbort || s.Status != event.SessionIdle {
		t.Fatalf("%+v", s)
	}
	before := len(e.fake.Requests())
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "hello", SessionID: fixtureID}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0] != "send-keys -t %7 -l -- hello" || calls[1] != "send-keys -t %7 Enter" {
		t.Fatalf("tmux calls %v", calls)
	}
	for _, r := range e.fake.Requests()[before:] {
		if r.Method == "POST" {
			t.Fatalf("prompt went to agentd's server too: %+v", r)
		}
	}
	if err := e.a.Interrupt(ctx, fixtureID); err != nil || calls[2] != "send-keys -t %7 Escape" {
		t.Fatalf("interrupt %v %v", err, calls)
	}
	var conflict provider.ConflictError
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: fixtureID, Drive: provider.DriveHosted}); !errors.As(err, &conflict) {
		t.Fatalf("hosted drive: %v", err)
	}
	// A turn runs there (busy after idle in the database): a permission prompt may be open, no keys.
	e.fake.SetTimes(fixtureID, 1763900099000, 1763900090000)
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "y", SessionID: fixtureID}); !errors.As(err, &conflict) {
		t.Fatalf("typed during a turn: %v", err)
	}
	if len(calls) != 3 {
		t.Fatalf("keys sent while unsafe: %v", calls)
	}
}
