// Package ptyrelay runs an agent on a pseudo-terminal of its own, between the user's terminal and the
// agent, and listens on a socket for text to type into it. It is what "agentd claude|pi" does outside
// tmux: the phone's prompts arrive as the user's own keys (not as another session's message), and the
// session looks and scrolls like any other program in the user's terminal.
//
// Socket protocol: one JSON Request per connection, one JSON Response back. The socket is
// <Dir()>/<relay pid>.sock in a 0700 directory, and the relay also checks that the peer is the same
// user (SO_PEERCRED).
package ptyrelay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Request is a client's call. Type "info" returns the pty; "text" types Text and presses Enter after
// PauseMs (several lines go as a bracketed paste); "key" presses Key ("escape").
type Request struct {
	Type    string `json:"type"`
	Text    string `json:"text,omitempty"`
	Key     string `json:"key,omitempty"`
	PauseMs int    `json:"pauseMs,omitempty"`
}

// Response answers a Request: Error is empty on success.
type Response struct {
	TTY  string   `json:"tty,omitempty"`  // the agent's terminal, /dev/pts/N
	PID  int      `json:"pid,omitempty"`  // the agent's pid
	Args []string `json:"args,omitempty"` // the agent's arguments as started (pi rewrites its own)
	// Error is empty on success.
	Error string `json:"error,omitempty"`
}

// Dir is where the relays' sockets live: $XDG_RUNTIME_DIR/agentd/term, else a per-user directory
// under the temp dir. agentd serve and the relay must agree, so both call this.
func Dir() string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "agentd", "term")
	}
	return filepath.Join(os.TempDir(), "agentd-"+strconv.Itoa(os.Getuid()), "term")
}

// SocketPath is the socket of the relay with process id pid.
func SocketPath(dir string, pid int) string {
	return filepath.Join(dir, strconv.Itoa(pid)+".sock")
}

const (
	pasteOn  = "\x1b[?2004h"
	pasteOff = "\x1b[?2004l"
)

// relay is one running agent and its pty.
type relay struct {
	master *os.File
	tty    string
	pid    int
	args   []string

	wmu sync.Mutex // one writer at a time: the user's keys and the phone's text never interleave

	pmu   sync.Mutex
	paste bool   // the agent turned bracketed paste on
	tail  []byte // end of the last output chunk, for a mode sequence split across reads
}

// Run starts argv[0] (an absolute path) with argv on a new pty in the current directory, relays the
// user's terminal (stdin, stdout) to it, and serves the socket in dir until the agent exits. It returns
// the agent's exit code.
func Run(argv []string, dir string, stdin *os.File, stdout io.Writer, stderr io.Writer) int {
	master, tty, err := openPTY()
	if err != nil {
		fmt.Fprintln(stderr, "agentd: pty:", err)
		return 1
	}
	defer master.Close()
	slave, err := os.OpenFile(tty, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		fmt.Fprintln(stderr, "agentd: pty:", err)
		return 1
	}
	copySize(stdin, master)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Args = argv
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		slave.Close()
		fmt.Fprintln(stderr, "agentd:", err)
		return 127
	}
	slave.Close()
	r := &relay{master: master, tty: tty, pid: cmd.Process.Pid, args: argv}

	ln, err := listen(dir)
	if err != nil {
		// The agent still runs; only the phone cannot type into it.
		fmt.Fprintln(stderr, "agentd: socket:", err, "(the phone cannot type into this session)")
	} else {
		defer os.Remove(ln.Addr().String())
		defer ln.Close()
		go r.serve(ln)
	}

	restore, _ := makeRaw(stdin)
	defer restore()

	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGWINCH, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	go func() {
		for s := range sigs {
			if s == syscall.SIGWINCH {
				copySize(stdin, master)
			} else {
				_ = cmd.Process.Signal(s)
			}
		}
	}()

	go func() { _, _ = io.Copy(r, stdin) }()
	out := make(chan struct{})
	go func() {
		_, _ = io.Copy(stdout, outputWatcher{r})
		close(out)
	}()

	err = cmd.Wait()
	// The agent is gone; its last output may still be in the pty. A background child that inherited
	// the terminal can keep it open, so wait only briefly.
	select {
	case <-out:
	case <-time.After(200 * time.Millisecond):
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		if st, ok := exit.Sys().(syscall.WaitStatus); ok && st.Signaled() {
			return 128 + int(st.Signal())
		}
		return exit.ExitCode()
	}
	return 1
}

// listen creates the socket directory (0700; one of this user's is made 0700, another user's is
// refused) and the socket.
func listen(dir string) (net.Listener, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || !fi.IsDir() || int(st.Uid) != os.Getuid() {
		return nil, fmt.Errorf("%s must be a directory of this user", dir)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, err
		}
	}
	path := SocketPath(dir, os.Getpid())
	_ = os.Remove(path) // a pid reused after a crash
	return net.Listen("unix", path)
}

// Write sends the user's keys to the agent.
func (r *relay) Write(p []byte) (int, error) {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	return r.master.Write(p)
}

// outputWatcher reads the agent's output and notes whether it turned bracketed paste on or off.
type outputWatcher struct{ r *relay }

func (w outputWatcher) Read(p []byte) (int, error) {
	n, err := w.r.master.Read(p)
	if n > 0 {
		w.r.watch(p[:n])
	}
	return n, err
}

func (r *relay) watch(b []byte) {
	r.pmu.Lock()
	defer r.pmu.Unlock()
	buf := append(r.tail, b...)
	on, off := bytes.LastIndex(buf, []byte(pasteOn)), bytes.LastIndex(buf, []byte(pasteOff))
	if on >= 0 || off >= 0 {
		r.paste = on > off
	}
	keep := len(pasteOn) - 1
	if len(buf) < keep {
		keep = len(buf)
	}
	r.tail = append(r.tail[:0], buf[len(buf)-keep:]...)
}

func (r *relay) pasteMode() bool {
	r.pmu.Lock()
	defer r.pmu.Unlock()
	return r.paste
}

func (r *relay) serve(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go r.handle(c)
	}
}

func (r *relay) handle(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if !sameUser(c) {
		return
	}
	var req Request
	resp := Response{TTY: r.tty, PID: r.pid, Args: r.args}
	if err := json.NewDecoder(io.LimitReader(c, 1<<20)).Decode(&req); err != nil {
		resp.Error = "bad request: " + err.Error()
	} else if err := r.do(req); err != nil {
		resp.Error = err.Error()
	}
	_ = json.NewEncoder(c).Encode(resp)
}

func (r *relay) do(req Request) error {
	switch req.Type {
	case "info":
		return nil
	case "key":
		if req.Key != "escape" {
			return fmt.Errorf("unknown key %q", req.Key)
		}
		_, err := r.Write([]byte{0x1b})
		return err
	case "text":
		return r.typeText(req.Text, time.Duration(req.PauseMs)*time.Millisecond)
	}
	return fmt.Errorf("unknown request %q", req.Type)
}

// typeText types text, then Enter as its own key press after pause: sent with the text, a TUI can
// take it as part of a paste. Several lines go as a bracketed paste so their newlines do not submit
// early, which needs the agent to have turned bracketed paste on.
func (r *relay) typeText(text string, pause time.Duration) error {
	text = strings.TrimRight(text, "\r\n")
	if strings.TrimSpace(text) == "" {
		return errors.New("empty prompt")
	}
	keys := text
	if strings.ContainsAny(text, "\r\n") {
		if !r.pasteMode() {
			return errors.New("the agent has not turned bracketed paste on: several lines would be sent one by one")
		}
		keys = "\x1b[200~" + strings.ReplaceAll(text, "\r\n", "\n") + "\x1b[201~"
	}
	if _, err := r.Write([]byte(keys)); err != nil {
		return err
	}
	if pause <= 0 {
		pause = 50 * time.Millisecond
	}
	time.Sleep(pause)
	_, err := r.Write([]byte{'\r'})
	return err
}

// sameUser checks the peer's uid: the directory's mode already keeps others out, this keeps them out
// even if it were wrong.
func sameUser(c net.Conn) bool {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return false
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return false
	}
	var cred *syscall.Ucred
	_ = raw.Control(func(fd uintptr) {
		cred, err = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	return err == nil && cred != nil && int(cred.Uid) == os.Getuid()
}
