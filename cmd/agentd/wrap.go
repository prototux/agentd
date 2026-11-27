package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/prototux/agentd/internal/ids"
	"github.com/prototux/agentd/internal/inject"
	"github.com/prototux/agentd/internal/ptyrelay"
)

// wrap is "agentd claude|pi [args]": the agent runs where the phone can type into it as the user.
// Inside tmux it just runs here (agentd finds the pane from the agent's process ancestry). Elsewhere it
// runs on agentd's own pty relay (ptyrelay), in this terminal; with AGENTD_WRAP=tmux it runs in a new
// tmux session (agentd-<program>-<hex>) that this terminal attaches to instead.
func wrap(program string, args []string, stderr io.Writer) int {
	path, err := exec.LookPath(program)
	if err != nil {
		fmt.Fprintf(stderr, "agentd %s: %v\n", program, err)
		return 127
	}
	argv := append([]string{program}, args...)
	if os.Getenv("TMUX") != "" || !isTerminal(os.Stdin) {
		return execve(path, argv, stderr)
	}
	if os.Getenv("AGENTD_WRAP") != "tmux" {
		if path, err = filepath.Abs(path); err != nil {
			fmt.Fprintf(stderr, "agentd %s: %v\n", program, err)
			return 1
		}
		return ptyrelay.Run(append([]string{path}, args...), ptyrelay.Dir(), os.Stdin, os.Stdout, stderr)
	}
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		fmt.Fprintf(stderr, "agentd %s: tmux not found; running without it (the phone can only reach the session through the inbox or hooks)\n", program)
		return execve(path, argv, stderr)
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "agentd %s: %v\n", program, err)
		return 1
	}
	name := inject.SessionPrefix + program + "-" + ids.Hex(3)
	create := exec.Command(tmux, newSessionArgs(name, cwd, path, args)...)
	create.Stderr = stderr
	if err := create.Run(); err != nil {
		fmt.Fprintf(stderr, "agentd %s: tmux new-session: %v\n", program, err)
		return 1
	}
	return execve(tmux, []string{"tmux", "attach-session", "-t", name}, stderr)
}

// isTerminal reports whether f is a character device (a terminal): piped input runs the agent as is.
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// newSessionArgs starts the agent detached in its own tmux session. With arguments after the command
// tmux runs it directly, without a shell, so they pass through unchanged.
func newSessionArgs(name, cwd, path string, args []string) []string {
	return append([]string{"new-session", "-d", "-s", name, "-c", cwd, path}, args...)
}

func execve(path string, argv []string, stderr io.Writer) int {
	err := syscall.Exec(path, argv, os.Environ())
	fmt.Fprintf(stderr, "agentd: exec %s: %v\n", path, err)
	return 126
}
