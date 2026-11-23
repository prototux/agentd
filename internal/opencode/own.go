package opencode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prototux/agentd/internal/ids"
	"github.com/prototux/agentd/internal/provider"
)

// agentd's own opencode server, for when the user's shared service is not running (provisional answer
// to §9 decision 1). It is started the way opencode's --standalone clients start theirs (§1,
// S standalone.ts): "opencode serve --stdio --port 0" with OPENCODE_PASSWORD set to a fresh secret,
// one JSON line {"url": …} on stdout, and stdin as its ownership lease: closing stdin ends it. It reads
// the same database as every other opencode, so the user's sessions are listed while it runs. It is
// started only for a prompt (never just to list sessions) and ended after the hosted idle timeout once
// it runs nothing and nothing waits for the phone. When the shared service comes up, new sessions go
// there; the own server's sessions are "unknown" while both run (a TUI of the shared service may open
// them too), and the own server ends as soon as it runs nothing and nothing waits for the phone, so
// that everything is served from the shared service.

// notInstalled is a 501: the API knows opencode, this machine cannot run it.
type notInstalled string

func (e notInstalled) Error() string        { return string(e) }
func (e notInstalled) Is(target error) bool { return target == provider.ErrNotImplemented }

type ownServer struct {
	a      *Adapter
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	exited chan struct{}
	stderr *tailBuffer

	mu       sync.Mutex
	srv      *server
	sessions map[string]bool
	lastUse  time.Time
	closing  bool
}

func (o *ownServer) server() *server {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closing {
		return nil
	}
	return o.srv
}

func (o *ownServer) has(id string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.sessions[id]
}

func (a *Adapter) ownServer() *server {
	a.mu.Lock()
	o := a.own
	a.mu.Unlock()
	if o == nil {
		return nil
	}
	return o.server()
}

func (a *Adapter) ownPID() int {
	a.mu.Lock()
	o := a.own
	a.mu.Unlock()
	if o == nil || o.cmd.Process == nil {
		return 0
	}
	return o.cmd.Process.Pid
}

// claim records that a session is run by agentd's own server, so later calls go there.
func (a *Adapter) claim(srv *server, id string) {
	if !srv.own {
		return
	}
	a.mu.Lock()
	o := a.own
	a.mu.Unlock()
	if o != nil {
		o.mu.Lock()
		o.sessions[id] = true
		o.mu.Unlock()
	}
}

// touch keeps agentd's own server from its idle end while it is used.
func (a *Adapter) touch(srv *server) {
	if srv == nil || !srv.own {
		return
	}
	a.mu.Lock()
	o := a.own
	a.mu.Unlock()
	if o != nil {
		o.mu.Lock()
		o.lastUse = time.Now()
		o.mu.Unlock()
	}
}

// ensureServer returns the primary server, starting agentd's own when there is none.
func (a *Adapter) ensureServer(ctx context.Context) (*server, error) {
	if s := a.primary(ctx); s != nil {
		return s, nil
	}
	a.startMu.Lock()
	defer a.startMu.Unlock()
	if s := a.primary(ctx); s != nil {
		return s, nil
	}
	a.mu.Lock()
	closed, old := a.closed, a.own
	a.mu.Unlock()
	if closed {
		return nil, errClosed
	}
	if old != nil { // ending: wait for it, then start a new one
		select {
		case <-old.exited:
		case <-time.After(10 * time.Second):
			return nil, errors.New("agentd's opencode server is still ending")
		}
	}
	return a.startOwn(ctx)
}

func (a *Adapter) startOwn(ctx context.Context) (*server, error) {
	if _, err := exec.LookPath(a.opts.Bin); err != nil {
		return nil, notInstalled("opencode is not installed here (" + a.opts.Bin + " not found) and its shared service is not running")
	}
	password := ids.Hex(32)
	cmd := exec.Command(a.opts.Bin, "serve", "--stdio", "--port", "0")
	cmd.Dir = a.opts.DefaultCwd
	extra := append(slices.Clone(a.opts.HostEnv), "OPENCODE_PASSWORD="+password)
	cmd.Env = provider.ChildEnv(extra, "OPENCODE_PASSWORD", "OPENCODE_SERVER_PASSWORD")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 5 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	o := &ownServer{a: a, cmd: cmd, stdin: stdin, exited: make(chan struct{}), stderr: &tailBuffer{max: 4 << 10},
		sessions: map[string]bool{}, lastUse: time.Now()}
	cmd.Stderr = o.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting %s serve: %w", a.opts.Bin, err)
	}
	go func() {
		_ = cmd.Wait()
		close(o.exited)
		o.ended()
	}()

	type hello struct {
		URL string `json:"url"`
	}
	got := make(chan hello, 1)
	go func() {
		br := bufio.NewReader(stdout)
		line, _ := br.ReadBytes('\n')
		var h hello
		_ = json.Unmarshal(line, &h)
		got <- h
		_, _ = io.Copy(io.Discard, br) // the server may print more; never block it
	}()
	fail := func(msg string) (*server, error) {
		o.kill()
		if tail := strings.TrimSpace(o.stderr.String()); tail != "" {
			msg += ": " + tail
		}
		return nil, errors.New(msg)
	}
	var h hello
	select {
	case h = <-got:
	case <-o.exited:
		return fail("opencode serve ended before it gave its address")
	case <-time.After(a.opts.StartTimeout):
		return fail("opencode serve gave no address within " + a.opts.StartTimeout.String())
	case <-ctx.Done():
		return fail("cancelled")
	}
	if !strings.HasPrefix(h.URL, "http://") && !strings.HasPrefix(h.URL, "https://") {
		return fail("opencode serve printed no {\"url\"} line")
	}
	srv := &server{url: strings.TrimRight(h.URL, "/"), password: password, pid: cmd.Process.Pid, own: true, hc: a.opts.HTTP}
	inf, err := srv.info(ctx)
	if err != nil {
		return fail("opencode serve: GET /api/info: " + err.Error())
	}
	if !isV2(inf.Version) {
		return fail("opencode " + inf.Version + " is not V2 (only the V2 API is implemented)")
	}
	srv.version = inf.Version
	o.mu.Lock()
	o.srv = srv
	o.mu.Unlock()
	a.mu.Lock()
	a.own = o
	a.mu.Unlock()
	a.log().Info("opencode: started agentd's own server (experimental)", "pid", srv.pid, "version", srv.version)
	a.watch(srv)
	go o.idleLoop()
	return srv, nil
}

// ended runs when the process exits.
func (o *ownServer) ended() {
	o.mu.Lock()
	srv := o.srv
	o.closing = true
	o.mu.Unlock()
	a := o.a
	a.mu.Lock()
	if a.own == o {
		a.own = nil
	}
	a.mu.Unlock()
	if srv != nil {
		a.serverGone(srv)
		a.log().Info("opencode: agentd's own server ended", "pid", srv.pid)
	}
}

// idleLoop ends the server once it runs nothing and nothing waits for the phone: after IdleTimeout
// without use (0: never), or at once when the shared service is up (a hand-over).
func (o *ownServer) idleLoop() {
	d := o.a.opts.IdleTimeout
	every := time.Second
	if d > 0 {
		every = min(max(d/4, 50*time.Millisecond), every)
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-o.exited:
			return
		case <-tick.C:
		}
		o.mu.Lock()
		idle := d > 0 && time.Since(o.lastUse) >= d
		o.mu.Unlock()
		if !idle {
			ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
			idle = o.a.shared(ctx) != nil // handed over: the shared service serves these sessions now
			cancel()
		}
		o.mu.Lock()
		srv, sessions := o.srv, make([]string, 0, len(o.sessions))
		for id := range o.sessions {
			sessions = append(sessions, id)
		}
		o.mu.Unlock()
		if !idle || srv == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		active, err := srv.active(ctx)
		cancel()
		busy := err != nil || len(active) > 0
		for _, id := range sessions {
			busy = busy || (o.a.opts.Broker != nil && o.a.opts.Broker.Pending(id))
		}
		if !busy {
			o.close(10 * time.Second)
			return
		}
	}
}

// close ends the lease (stdin), then SIGTERMs the process group after grace, SIGKILL 5 s later.
func (o *ownServer) close(grace time.Duration) {
	o.mu.Lock()
	o.closing = true
	o.mu.Unlock()
	_ = o.stdin.Close()
	select {
	case <-o.exited:
		return
	case <-time.After(grace):
	}
	o.signal(syscall.SIGTERM)
	select {
	case <-o.exited:
	case <-time.After(5 * time.Second):
		o.signal(syscall.SIGKILL)
	}
}

func (o *ownServer) kill() {
	_ = o.stdin.Close()
	o.signal(syscall.SIGKILL)
}

func (o *ownServer) signal(sig syscall.Signal) {
	if p := o.cmd.Process; p != nil {
		_ = syscall.Kill(-p.Pid, sig)
	}
}

// tailBuffer keeps the last max bytes written (a process's stderr, for error messages).
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}
