package hooks

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prototux/agentd/internal/ids"
)

// The relay and the receiver prove to each other that they hold the hook secret without sending it:
// whatever listens on the port when agentd is down (hooks fail open, so the port is free then) learns
// nothing it can reuse and cannot answer a hook call in agentd's name.
//
//	request  X-Agentd-Hook:  v1 <unix seconds> <nonce> <hex HMAC-SHA256(secret, "req\n" ts "\n" nonce "\n" body)>
//	response X-Agentd-Reply: <hex HMAC-SHA256(secret, "resp\n" nonce "\n" body)>
//
// The relay prints a reply only when its MAC checks out. The receiver accepts a request only within
// maxSkew of its timestamp and only once per nonce.

// ReplyHeader carries the receiver's MAC of its answer.
const ReplyHeader = "X-Agentd-Reply"

const maxSkew = 5 * time.Minute

func mac(secret string, parts ...string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(m.Sum(nil))
}

// Sign returns the X-Agentd-Hook value for a hook call body and the nonce its reply must answer.
func Sign(secret string, body []byte) (header, nonce string) {
	return signAt(secret, body, time.Now())
}

func signAt(secret string, body []byte, now time.Time) (header, nonce string) {
	nonce = ids.Hex(16)
	ts := strconv.FormatInt(now.Unix(), 10)
	return "v1 " + ts + " " + nonce + " " + mac(secret, "req", ts, nonce, string(body)), nonce
}

// ReplyMAC is the X-Agentd-Reply value for an answer to the request with that nonce.
func ReplyMAC(secret, nonce string, body []byte) string {
	return mac(secret, "resp", nonce, string(body))
}

// VerifyReply reports whether a reply came from a holder of the secret.
func VerifyReply(secret, nonce string, body []byte, header string) bool {
	return hmac.Equal([]byte(header), []byte(ReplyMAC(secret, nonce, body)))
}

// nonces remembers the nonces accepted within maxSkew, so a captured call cannot be replayed.
type nonces struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

// verify checks a request header against the body and returns its nonce.
func (n *nonces) verify(secret, header string, body []byte, now time.Time) (string, error) {
	f := strings.Fields(header)
	if secret == "" || len(f) != 4 || f[0] != "v1" {
		return "", fmt.Errorf("malformed")
	}
	ts, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return "", fmt.Errorf("malformed")
	}
	if !hmac.Equal([]byte(f[3]), []byte(mac(secret, "req", f[1], f[2], string(body)))) {
		return "", fmt.Errorf("bad secret")
	}
	if d := now.Sub(time.Unix(ts, 0)); d > maxSkew || d < -maxSkew {
		return "", fmt.Errorf("stale")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.seen == nil {
		n.seen = map[string]time.Time{}
	}
	for k, at := range n.seen {
		if now.Sub(at) > 2*maxSkew {
			delete(n.seen, k)
		}
	}
	if _, dup := n.seen[f[2]]; dup {
		return "", fmt.Errorf("replayed")
	}
	n.seen[f[2]] = now
	return f[2], nil
}
