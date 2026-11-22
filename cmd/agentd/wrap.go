package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"

	"github.com/prototux/agentd/internal/ids"
	"github.com/prototux/agentd/internal/inject"
)

// wrap is "agentd claude|pi [args]": the agent runs in a new tmux session (agentd-<program>-<hex>) and
// this terminal attaches to it, so the phone can type into the pane. agentd finds the pane from the
// agent's process ancestry. Inside tmux already, the agent just runs here.
func wrap(program string, args []string, stderr io.Writer) int {
	path, err := exec.LookPath(program)
	if err != nil {
		fmt.Fprintf(stderr, "agentd %s: %v\n", program, err)
		return 127
	}
	if os.Getenv("TMUX") != "" {
		return execve(path, append([]string{program}, args...), stderr)
	}
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		fmt.Fprintf(stderr, "agentd %s: tmux not found; running without it (the phone can only reach the session through the inbox or hooks)\n", program)
		return execve(path, append([]string{program}, args...), stderr)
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
