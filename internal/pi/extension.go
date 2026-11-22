package pi

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// approvalExtension asks the phone before pi runs a command or changes a file (S8). Every hosted pi
// loads it with -e: pi itself never asks.
//
//go:embed approval-extension.ts
var approvalExtension []byte

// gatedTools are the tools whose confirm message is a command or a path (the input key it stands for);
// for any other tool the extension asks about, the message is the input as JSON.
var gatedTools = map[string]string{"bash": "command", "powershell": "command", "write": "path", "edit": "path"}

// InstallExtension writes the approval extension to path (0600, its directory 0700) unless the file
// already holds it, so an edited or outdated copy is replaced. It is called before each hosted pi
// starts: a session never runs with a copy agentd did not write.
//
// path must be absolute: pi runs in the session's directory and would resolve a relative one there,
// inside a project that could supply its own file. The directory must belong to this user; one
// another user could write to is tightened to 0700 (or refused when not ours), since whoever can
// write there can swap the file between this check and pi loading it.
func InstallExtension(path string) error {
	if path == "" || !filepath.IsAbs(path) {
		return fmt.Errorf("pi approval extension: %q is not an absolute path (is HOME set?)", path)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("pi approval extension: %w", err)
	}
	if err := privateDir(dir); err != nil {
		return fmt.Errorf("pi approval extension: %w", err)
	}
	// Lstat: a symlink in place of the file is replaced, never followed.
	if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() && ownedByUs(fi) {
		if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, approvalExtension) {
			return os.Chmod(path, 0o600)
		}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("pi approval extension: %w", err)
	}
	// Written beside and renamed over: pi starting meanwhile reads the old file or the new one.
	tmp, err := os.CreateTemp(dir, ".pi-approval-*")
	if err != nil {
		return fmt.Errorf("pi approval extension: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(approvalExtension); err != nil {
		tmp.Close()
		return fmt.Errorf("pi approval extension: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("pi approval extension: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("pi approval extension: %w", err)
	}
	return nil
}

// privateDir makes sure dir (followed if a symlink) belongs to this user and only this user can
// write to it, setting it to 0700 when it is looser.
func privateDir(dir string) error {
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if !ownedByUs(fi) {
		return fmt.Errorf("%s belongs to another user", dir)
	}
	if fi.Mode().Perm() != 0o700 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

func ownedByUs(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
