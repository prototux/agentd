package hooks

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/prototux/agentd/internal/ids"
)

// LoadSecret reads the hook secret file; with create, a missing file is made (0600, 32 random bytes).
// A file other users can read is refused: the secret lets a process approve tool calls.
func LoadSecret(path string, create bool) (string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && create {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return "", err
		}
		secret := ids.Hex(32)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if _, err := f.WriteString(secret + "\n"); err != nil {
			return "", err
		}
		return secret, nil
	}
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(path); err == nil && fi.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s: readable by other users (chmod 600 it)", path)
	}
	secret := strings.TrimSpace(string(b))
	if secret == "" {
		return "", fmt.Errorf("%s: empty", path)
	}
	return secret, nil
}

// Relay forwards one hook call (stdin) to agentd and prints its answer. It never fails the hook: any
// error prints nothing and the caller exits 0, so Claude Code goes on as without agentd. The secret
// never goes on the wire, and an answer is printed only when it proves it came from agentd (auth.go):
// another program on the port cannot approve tools or inject prompts.
func Relay(stdin io.Reader, stdout io.Writer, url, secretFile string, timeout time.Duration) error {
	body, err := io.ReadAll(io.LimitReader(stdin, 4<<20))
	if err != nil {
		return err
	}
	secret, err := LoadSecret(secretFile, false)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	sig, nonce := Sign(secret, body)
	req.Header.Set(Header, sig)
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("agentd answered %s", resp.Status)
	}
	if !VerifyReply(secret, nonce, out, resp.Header.Get(ReplyHeader)) {
		return errors.New("the listener is not agentd (its answer does not prove the hook secret); ignored")
	}
	_, err = stdout.Write(out)
	return err
}
