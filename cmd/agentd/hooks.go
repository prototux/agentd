package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/prototux/agentd/internal/config"
	"github.com/prototux/agentd/internal/hooks"
)

// hooksCmd is "agentd hooks install|uninstall|status|relay".
func hooksCmd(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: agentd hooks install|uninstall|status [--settings F] [--port N] [--wait D]")
		return 2
	}
	home, _ := os.UserHomeDir()
	fs := flag.NewFlagSet("agentd hooks "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	settings := fs.String("settings", filepath.Join(home, ".claude", "settings.json"), "Claude Code settings file to edit")
	cfgPath := fs.String("config", filepath.Join(home, ".even-terminal", "config.json"), "even-terminal config file (for the port)")
	port := fs.Int("port", 0, "agentd's port (default: PORT, the config port or 3456)")
	wait := fs.Duration("wait", hooks.DefaultWait, "how long a permission request waits for the phone (install)")
	secretFile := fs.String("secret-file", config.DefaultHookSecretFile(), "hook secret file")
	timeout := fs.Int("timeout", 10, "relay: seconds before giving up (fail open)")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if *port == 0 {
		*port = defaultPort(*cfgPath)
	}
	url := "http://127.0.0.1:" + strconv.Itoa(*port) + hooks.Path

	switch args[0] {
	case "relay":
		// Run by Claude Code for every hook: never fail the hook.
		if err := hooks.Relay(stdin, stdout, url, *secretFile, time.Duration(*timeout)*time.Second); err != nil {
			fmt.Fprintln(stderr, "agentd hooks relay:", err)
		}
		return 0
	case "install":
		if _, err := hooks.LoadSecret(*secretFile, true); err != nil {
			fmt.Fprintln(stderr, "agentd hooks install:", err)
			return 1
		}
		exe, err := os.Executable()
		if err == nil {
			exe, err = filepath.EvalSymlinks(exe)
		}
		if err != nil {
			fmt.Fprintln(stderr, "agentd hooks install: cannot find my own path:", err)
			return 1
		}
		command := shellQuote(exe) + " hooks relay --port " + strconv.Itoa(*port)
		if *secretFile != config.DefaultHookSecretFile() {
			command += " --secret-file " + shellQuote(*secretFile)
		}
		res, err := hooks.Install(hooks.InstallOptions{Settings: *settings, Command: command, Wait: *wait})
		if err != nil {
			fmt.Fprintln(stderr, "agentd hooks install:", err)
			return 1
		}
		report(stdout, "installed", *settings, res)
		// Hooks go to whatever listens on the port (even-terminal on 3456 during a side-by-side test);
		// the relay ignores answers that are not agentd's, but the owner should know.
		var ping strings.Builder
		if err := hooks.Relay(strings.NewReader(`{"hook_event_name":"Ping"}`), &ping, url, *secretFile, 2*time.Second); err != nil {
			fmt.Fprintf(stderr, "warning: agentd does not answer at %s (%v); hooks do nothing until \"agentd serve\" listens on port %d\n", url, err, *port)
		}
		return 0
	case "uninstall":
		res, err := hooks.Uninstall(*settings, nil)
		if err != nil {
			fmt.Fprintln(stderr, "agentd hooks uninstall:", err)
			return 1
		}
		report(stdout, "removed", *settings, res)
		return 0
	case "status":
		events, err := hooks.Installed(*settings)
		if err != nil {
			fmt.Fprintln(stderr, "agentd hooks status:", err)
			return 1
		}
		fmt.Fprintf(stdout, "settings: %s\n", *settings)
		if len(events) == 0 {
			fmt.Fprintln(stdout, "hooks:    not installed")
		} else {
			fmt.Fprintf(stdout, "hooks:    %s\n", strings.Join(events, ", "))
		}
		if _, err := hooks.LoadSecret(*secretFile, false); err != nil {
			fmt.Fprintf(stdout, "secret:   %v\n", err)
		} else {
			fmt.Fprintf(stdout, "secret:   %s (ok)\n", *secretFile)
		}
		var out strings.Builder
		if err := hooks.Relay(strings.NewReader(`{"hook_event_name":"Ping"}`), &out, url, *secretFile, 2*time.Second); err != nil {
			fmt.Fprintf(stdout, "agentd:   not reachable at %s (%v); hooks fail open\n", url, err)
		} else {
			fmt.Fprintf(stdout, "agentd:   answering at %s\n", url)
		}
		return 0
	}
	fmt.Fprintf(stderr, "agentd hooks: unknown command %q\n", args[0])
	return 2
}

func report(w io.Writer, verb, path string, res hooks.Result) {
	switch {
	case !res.Changed:
		fmt.Fprintf(w, "%s: unchanged\n", path)
	case res.Backup != "":
		fmt.Fprintf(w, "%s: hooks %s (backup: %s)\n", path, verb, res.Backup)
	default:
		fmt.Fprintf(w, "%s: hooks %s\n", path, verb)
	}
}

// defaultPort is agentd's port as serve works it out without flags: PORT, the config, 3456.
func defaultPort(cfgPath string) int {
	if p, err := strconv.Atoi(os.Getenv("PORT")); err == nil && p > 0 {
		return p
	}
	if et, err := config.LoadET(cfgPath); err == nil && et.Port > 0 {
		return et.Port
	}
	return config.DefaultPort
}

// shellQuote quotes s for sh -c, which is how Claude Code runs command hooks.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./=:") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
