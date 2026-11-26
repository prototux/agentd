package approval

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// Policy is the "always allow Bash" policy (owner decision, 2026-11-25): a shell-execution permission
// request can be approved at once, without reaching the phone. It is switched globally, overridden per
// provider, and overridden again per session; a nil *Policy (the zero value for a Broker that never
// got one) means the feature is off, exactly today's behaviour.
//
// Effective value for a session: the session's own override if it has one, else the provider's, else
// the global switch. Global and the provider overrides persist to disk; session overrides are kept in
// memory only, so a stale "yes" from one conversation never outlives agentd restarting (or the session
// itself: nothing clears it when the session ends, but it stops mattering once nothing asks under that
// id again).
type Policy struct {
	path string

	mu        sync.Mutex
	global    bool
	providers map[string]bool // provider name -> override; absent: inherit global
	sessions  map[string]bool // session id -> override; absent: inherit provider/global; never persisted
}

// KnownProviders are the provider names Request.Provider carries (the five hosts agentd knows), fixed
// regardless of which of them this agentd instance actually serves: the policy for a provider agentd
// does not run yet still has somewhere to live.
var KnownProviders = []string{"claude", "codex", "pi", "opencode", "hermes"}

// shellTool is, for each provider, the ToolName its shell-execution permission requests carry
// (Request.ToolName), verified against each host:
//
//	claude:   "Bash"     internal/claude/host.go canUseTool (and internal/hooks/receiver.go for the
//	                     same PermissionRequest hook, terminal sessions)
//	codex:    "shell"    internal/codex/host.go serverRequest, item/commandExecution/requestApproval
//	pi:       "bash"     internal/pi/host.go gatedTools (the approval extension's confirm dialogs)
//	opencode: "shell" or "bash"  internal/opencode/approve.go permInput, keyed on the permission's
//	                     Action, which opencode itself may send as either
//	hermes:   "terminal" internal/hermes/host.go askApproval
//
// Every one of them puts the command text in Request.Input["command"] (commandKey below).
var shellTool = map[string]map[string]bool{
	"claude":   {"Bash": true},
	"codex":    {"shell": true},
	"pi":       {"bash": true},
	"opencode": {"shell": true, "bash": true},
	"hermes":   {"terminal": true},
}

// commandKey is the Request.Input key every provider's shell tool carries the command text in.
const commandKey = "command"

// IsShell reports whether tool is provider's shell-execution tool.
func IsShell(provider, tool string) bool {
	return shellTool[provider][tool]
}

// Command is the command text of req, or "" (not found) when the input carries none: a request the
// policy cannot read a command out of is never auto-allowed, it goes to the phone as always.
func Command(req Request) (string, bool) {
	s, ok := req.Input[commandKey].(string)
	if !ok || s == "" {
		return "", false
	}
	return s, true
}

// NewPolicy reads path (even-terminal's hook-secret directory, see config.DefaultPolicyFile): a
// missing file is all off, a corrupt one is logged by the caller and treated as all off too (the safe
// default: agentd never refuses to start over a bad policy file). path "" (tests) never touches disk.
func NewPolicy(path string) *Policy {
	p := &Policy{path: path, providers: map[string]bool{}, sessions: map[string]bool{}}
	return p
}

// policyFile is ~/.config/agentd/policy.json.
type policyFile struct {
	BashAutoAllow struct {
		Global    bool            `json:"global"`
		Providers map[string]bool `json:"providers,omitempty"`
	} `json:"bashAutoAllow"`
}

// Load reads the persisted Global and Providers. A missing file leaves the policy all off (no error);
// a corrupt one is reported so the caller can log it, and also leaves the policy all off.
func (p *Policy) Load() error {
	if p.path == "" {
		return nil
	}
	b, err := os.ReadFile(p.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var f policyFile
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.global = f.BashAutoAllow.Global
	p.providers = make(map[string]bool, len(f.BashAutoAllow.Providers))
	for k, v := range f.BashAutoAllow.Providers {
		p.providers[k] = v
	}
	return nil
}

// Set replaces the global switch and the provider overrides (a provider missing from providers
// inherits the global switch again) and persists them. Session overrides are untouched.
func (p *Policy) Set(global bool, providers map[string]bool) error {
	p.mu.Lock()
	p.global = global
	p.providers = make(map[string]bool, len(providers))
	for k, v := range providers {
		p.providers[k] = v
	}
	p.mu.Unlock()
	return p.save()
}

// Snapshot is the persisted part of the policy, for GET /api/policy. The returned map is a copy.
func (p *Policy) Snapshot() (global bool, providers map[string]bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	providers = make(map[string]bool, len(p.providers))
	for k, v := range p.providers {
		providers[k] = v
	}
	return p.global, providers
}

// SetSession sets (v non-nil) or clears (nil) a session's in-memory override.
func (p *Policy) SetSession(sessionID string, v *bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v == nil {
		delete(p.sessions, sessionID)
		return
	}
	p.sessions[sessionID] = *v
}

// Session reports a session's override, if it has one.
func (p *Policy) Session(sessionID string) (v bool, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	v, ok = p.sessions[sessionID]
	return v, ok
}

// Effective is the resolved value for a session asking through provider: the session's override, else
// the provider's, else the global switch.
func (p *Policy) Effective(sessionID, provider string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v, ok := p.sessions[sessionID]; ok {
		return v
	}
	if v, ok := p.providers[provider]; ok {
		return v
	}
	return p.global
}

// AutoAllow reports whether req should be allowed at once, without reaching the phone: a permission
// request (never a question) for a shell-execution tool, with the policy on for its session and
// provider, a command text the policy can read, and that text matching none of the built-in still-ask
// list. A subagent's request (req.AgentID set) is covered the same way: it carries the same
// SessionID, Provider and ToolName as the main conversation's.
func (p *Policy) AutoAllow(req Request) bool {
	if p == nil || req.Kind != Permission || !IsShell(req.Provider, req.ToolName) {
		return false
	}
	if !p.Effective(req.SessionID, req.Provider) {
		return false
	}
	cmd, ok := Command(req)
	if !ok {
		return false
	}
	return !stillAskMatch(cmd)
}

// save writes Global and Providers to path, atomically (temp file + rename) and 0600: the policy
// decides what runs without asking, so it is as sensitive as the hook secret next to it.
func (p *Policy) save() error {
	if p.path == "" {
		return nil
	}
	global, providers := p.Snapshot()
	var f policyFile
	f.BashAutoAllow.Global = global
	if len(providers) > 0 {
		f.BashAutoAllow.Providers = providers
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dir := filepath.Dir(p.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".policy-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p.path)
}

// --- the built-in still-ask list ---
//
// A command matching one of these still reaches the phone even when the policy above would otherwise
// auto-allow it: a safety net against an accidental "rm -rf /" or "git push -f" on the wrong branch,
// not a security boundary. Shell text can disguise any of this (a variable holding the command, a
// wrapper script, base64, an alias) and a determined agent or a prompt-injected one can reach the same
// effect another way; this only catches the plain, undisguised form appearing literally in the command
// text. No owner setting and no API can change this list.
//
// Matching is on word boundaries anywhere in the command text (not a shell parse): it is found the
// same whether it is the whole command, after && / ; / |, inside a quoted "bash -c '...'", or after an
// env assignment, because all of those still put the words next to each other in the raw text.
var stillAsk = []struct {
	label string
	match func(string) bool
}{
	{"sudo", matchWord("sudo")},
	{"rm -rf", matchRmRecursiveForce},
	{"git push --force", matchGitPushForce},
	{"git reset --hard", matchGitResetHard},
	{"git clean -f", matchGitCleanForce},
	{"dd", matchWord("dd")},
	{"mkfs", matchWord("mkfs")},
}

// StillAskLabels are the still-ask list's human labels, for GET /api/policy.
func StillAskLabels() []string {
	out := make([]string, len(stillAsk))
	for i, e := range stillAsk {
		out[i] = e.label
	}
	return out
}

func stillAskMatch(cmd string) bool {
	for _, e := range stillAsk {
		if e.match(cmd) {
			return true
		}
	}
	return false
}

// cmdSeparator splits a command into the pieces a shell would run separately (&&, ||, ;, |, a
// newline): rm/git flags are looked for within one piece, so "rm file && git push -f" does not let
// rm's lack of flags clear git's.
var cmdSeparator = regexp.MustCompile(`[;&|\n]+`)

func segments(cmd string) []string { return cmdSeparator.Split(cmd, -1) }

// flagToken is one short cluster (-rf, -R) or long flag (--force) in a command's text.
var flagToken = regexp.MustCompile(`-{1,2}[A-Za-z][A-Za-z-]*`)

// hasRecursiveForce reports whether s's flags cover both recursive (-r, -R, --recursive, or either
// letter inside a combined cluster like -rf, -frv) and force (-f, --force, or inside a cluster).
func hasRecursiveForce(s string) bool {
	var recursive, force bool
	for _, tok := range flagToken.FindAllString(s, -1) {
		switch tok {
		case "--recursive":
			recursive = true
			continue
		case "--force":
			force = true
			continue
		}
		if strings.HasPrefix(tok, "--") {
			continue // some other long flag
		}
		cluster := tok[1:]
		if strings.ContainsAny(cluster, "rR") {
			recursive = true
		}
		if strings.Contains(cluster, "f") {
			force = true
		}
	}
	return recursive && force
}

// hasForce reports whether s's flags include force (-f, --force, or inside a combined cluster).
func hasForce(s string) bool {
	for _, tok := range flagToken.FindAllString(s, -1) {
		if tok == "--force" {
			return true
		}
		if !strings.HasPrefix(tok, "--") && strings.Contains(tok[1:], "f") {
			return true
		}
	}
	return false
}

func matchWord(word string) func(string) bool {
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(word) + `\b`)
	return re.MatchString
}

var rmWord = regexp.MustCompile(`\brm\b`)

// matchRmRecursiveForce catches rm run with both recursive and force, in any flag form; "rm -r dir" or
// "rm -f file" alone are not caught (either removing a tree or overriding a prompt is routine; both
// together removes a tree without asking).
func matchRmRecursiveForce(cmd string) bool {
	for _, seg := range segments(cmd) {
		if loc := rmWord.FindStringIndex(seg); loc != nil && hasRecursiveForce(seg[loc[1]:]) {
			return true
		}
	}
	return false
}

var (
	gitWord   = regexp.MustCompile(`\bgit\b`)
	pushWord  = regexp.MustCompile(`\bpush\b`)
	cleanWord = regexp.MustCompile(`\bclean\b`)
	resetHard = regexp.MustCompile(`\bgit\b.*\breset\b.*--hard\b`)

	gitForceFlag = regexp.MustCompile(`--force(-with-lease)?\b`)
	gitDashF     = regexp.MustCompile(`(^|\s)-f(\s|$)`)
	gitRefspec   = regexp.MustCompile(`(^|\s)\+\S+`) // a forced refspec, e.g. "git push origin +main"
)

// matchGitPushForce catches "git push" with -f, --force, --force-with-lease, or a "+refspec"; a push
// without any of those is routine.
func matchGitPushForce(cmd string) bool {
	for _, seg := range segments(cmd) {
		if gitWord.MatchString(seg) && pushWord.MatchString(seg) &&
			(gitForceFlag.MatchString(seg) || gitDashF.MatchString(seg) || gitRefspec.MatchString(seg)) {
			return true
		}
	}
	return false
}

// matchGitResetHard catches "git reset --hard" (loses uncommitted work); --soft and --mixed are not.
func matchGitResetHard(cmd string) bool {
	for _, seg := range segments(cmd) {
		if resetHard.MatchString(seg) {
			return true
		}
	}
	return false
}

// matchGitCleanForce catches "git clean" with force in any combined form (-f, -fd, -xdf, --force);
// without force git clean only prints what it would remove.
func matchGitCleanForce(cmd string) bool {
	for _, seg := range segments(cmd) {
		if gitWord.MatchString(seg) && cleanWord.MatchString(seg) && hasForce(seg) {
			return true
		}
	}
	return false
}
