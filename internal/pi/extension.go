package pi

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// approvalExtension asks the phone before pi runs a command or changes a file (S8). Every hosted pi
// loads it with -e: pi itself never asks.
//
//go:embed approval-extension.ts
var approvalExtension []byte

// gatedTools are the tools the extension asks about; its confirm title is the tool name.
var gatedTools = map[string]string{"bash": "command", "powershell": "command", "write": "path", "edit": "path"}

// InstallExtension writes the approval extension to path (0600, its directory 0700) unless the file
// already holds it, so an edited or outdated copy is replaced. It is called before each hosted pi
// starts: a session never runs with a copy agentd did not write.
func InstallExtension(path string) error {
	if path == "" {
		return errors.New("no path for the pi approval extension")
	}
	old, err := os.ReadFile(path)
	if err == nil && bytes.Equal(old, approvalExtension) {
		return os.Chmod(path, 0o600)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("pi approval extension: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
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
