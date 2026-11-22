package inject

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/prototux/agentd/internal/ids"
)

// Inbox posts a prompt to a Claude Code session's cross-session inbox socket (2.1.280, on by
// default; docs/server-protocols.md §5): an auth line with the recipient's peer token, then one user
// message, LF-framed JSON, no reply. Claude treats the text as a message from another session, not as
// the user's words.
func Inbox(socket, token, text string) error {
	if socket == "" {
		return errors.New("no inbox socket")
	}
	conn, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	var lines []any
	if token != "" {
		lines = append(lines, map[string]string{"type": "auth", "token": token})
	}
	lines = append(lines, map[string]any{
		"msgV": 1, "msg_id": ids.UUID(), "type": "user", "priority": "next",
		"message": map[string]string{"role": "user", "content": text},
	})
	enc := json.NewEncoder(conn) // Encode ends each value with '\n'
	for _, l := range lines {
		if err := enc.Encode(l); err != nil {
			return fmt.Errorf("inbox: %w", err)
		}
	}
	return nil
}

// PeerToken reads the inbox token of a session from ~/.claude/sessions/<pid>.<hash>.key, checking that
// it belongs to the same process (procStart) when the caller knows it.
func PeerToken(sessionsDir string, pid int, procStart string) (string, error) {
	files, _ := filepath.Glob(filepath.Join(sessionsDir, strconv.Itoa(pid)+".*.key"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var k struct {
			PeerToken string `json:"peerToken"`
			ProcStart string `json:"procStart"`
		}
		if json.Unmarshal(b, &k) != nil || k.PeerToken == "" {
			continue
		}
		if procStart != "" && k.ProcStart != "" && k.ProcStart != procStart {
			continue
		}
		return k.PeerToken, nil
	}
	return "", errors.New("no inbox token for this session")
}
