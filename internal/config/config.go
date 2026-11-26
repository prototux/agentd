// Package config reads even-terminal's config file (agentd is a drop-in replacement: same token, same
// port, same network mode) and agentd's command-line flags, and works out where to listen.
//
// Precedence, as even-terminal: flag > environment > config file > default.
package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DefaultPort is even-terminal's port.
const DefaultPort = 3456

// ETConfig is ~/.even-terminal/config.json (schema version 1).
type ETConfig struct {
	Version  int    `json:"version"`
	Provider string `json:"provider"`
	Cwd      string `json:"cwd"`
	Network  struct {
		Mode     string `json:"mode"` // lan | tailscale | interface | expose
		Name     string `json:"name"`
		Provider string `json:"provider"`
	} `json:"network"`
	Port  int    `json:"port"`
	Token string `json:"token"`
	Name  string `json:"name"`
}

// LoadET reads an even-terminal config; a missing file gives a zero config.
func LoadET(path string) (ETConfig, error) {
	var c ETConfig
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if c.Version != 0 && c.Version != 1 {
		return c, fmt.Errorf("%s: unsupported config version %d", path, c.Version)
	}
	return c, nil
}

// Network modes.
const (
	ModeLAN       = "lan"
	ModeTailscale = "tailscale"
	ModeInterface = "interface"
	ModeListen    = "listen"
	ModeLoopback  = "loopback"
)

// Settings is the resolved server configuration.
type Settings struct {
	ConfigPath      string
	Token           string `json:"-"`
	Port            int
	Mode            string
	Interface       string // ModeInterface
	Listen          string // ModeListen: host or host:port
	AllowCORS       bool
	Name            string
	DefaultProvider string
	Cwd             string
	ClaudeHome      string // empty: ~/.claude
	PiDir           string // empty: ~/.pi/agent
	CodexHome       string // empty: $CODEX_HOME or ~/.codex
	OpencodeData    string // empty: $XDG_DATA_HOME/opencode or ~/.local/share/opencode
	OpencodeState   string // empty: $XDG_STATE_HOME/opencode or ~/.local/state/opencode
	HermesHome      string // empty: $HERMES_HOME or ~/.hermes
	Verbose         bool

	// Driving.
	ClaudeBin   string // claude executable for hosted sessions
	PiBin       string // pi executable for hosted sessions
	CodexBin    string // codex executable for hosted sessions (experimental adapter)
	OpencodeBin string // opencode executable for agentd's own server (experimental adapter)
	HermesBin   string // hermes executable for "hermes gateway attach" (experimental adapter)
	// HermesStartGateway lets a prompt start the Hermes gateway when none runs (it may also start the
	// owner's messaging bots).
	HermesStartGateway bool
	HostedIdle         time.Duration // a hosted process idle this long is ended (0: never)
	HookWait           time.Duration // how long a terminal permission request waits for the phone
	HookSecretFile     string        // shared secret of the hook relay
	PolicyFile         string        // "always allow Bash" policy's persisted Global and Providers
	// ApprovalTimeout denies a hosted session's permission request or question the phone has not
	// answered in this long (0: never). Terminal sessions wait HookWait instead.
	ApprovalTimeout time.Duration
	// PiExtension is where the pi approval extension is written for hosted pi (empty: none, tests).
	PiExtension string

	// SessionProviders are the providers GET /sessions lists without ?provider= (S6).
	SessionProviders []string
	// SessionProvidersDefault: SessionProviders is the default list, not set by flag or environment, so
	// a provider not installed here is left out instead of being an error.
	SessionProvidersDefault bool
}

// DefaultSessionProviders is the unfiltered /sessions list: Claude Code, pi, Codex, opencode and Hermes
// merged (the last three only where they are installed).
const DefaultSessionProviders = "claude,pi,codex,opencode,hermes"

// DefaultHookSecretFile is where the hook relay's secret lives.
func DefaultHookSecretFile() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "agentd", "hook-secret")
}

// DefaultPolicyFile is where the "always allow Bash" policy's Global and Providers persist (owner
// decision, 2026-11-25), next to the hook secret.
func DefaultPolicyFile() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "agentd", "policy.json")
}

// DefaultPiExtension is where the pi approval extension is written. Without a home directory the
// path is relative, which pi.InstallExtension refuses: hosted pi then does not start.
func DefaultPiExtension() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "agentd", "pi-approval.ts")
}

// Expose is the /info extra.expose value for the network mode: agentd has no tunnels, so it is "off"
// for LAN, "tailscale", or "other" for a chosen address.
func (s Settings) Expose() string {
	switch s.Mode {
	case ModeTailscale:
		return "tailscale"
	case ModeInterface, ModeListen:
		return "other"
	}
	return "off"
}

// Parse reads flags (args without the program and subcommand), the environment and the config file.
func Parse(args []string, getenv func(string) string, stderr io.Writer) (Settings, error) {
	home, _ := os.UserHomeDir()
	fs := flag.NewFlagSet("agentd serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		cfgPath   = fs.String("config", filepath.Join(home, ".even-terminal", "config.json"), "even-terminal config file")
		port      = fs.Int("port", 0, "port (default: config port or 3456)")
		lan       = fs.Bool("lan", false, "listen on all interfaces")
		tailscale = fs.Bool("tailscale", false, "listen on the Tailscale IPv4 address (and loopback)")
		iface     = fs.String("interface", "", "listen on this interface's IPv4 address (and loopback)")
		listen    = fs.String("listen", "", "listen on this address (and loopback)")
		loopback  = fs.Bool("loopback", false, "listen on 127.0.0.1 only")
		cors      = fs.Bool("allow-cors", false, "answer CORS requests from any origin")
		name      = fs.String("name", "", "display name in the pairing URL")
		claude    = fs.String("claude-home", "", "Claude Code directory (default ~/.claude)")
		pi        = fs.String("pi-dir", "", "pi agent directory (default ~/.pi/agent)")
		codexHome = fs.String("codex-home", "", "Codex directory (default $CODEX_HOME or ~/.codex; experimental adapter)")
		ocData    = fs.String("opencode-data", "", "opencode data directory, only checked for existence (default $XDG_DATA_HOME/opencode; experimental adapter)")
		ocState   = fs.String("opencode-state", "", "opencode state directory holding service.json (default $XDG_STATE_HOME/opencode; experimental adapter)")
		hmHome    = fs.String("hermes-home", "", "Hermes profile directory holding the gateway's control socket (default $HERMES_HOME or ~/.hermes; experimental adapter)")
		verbose   = fs.Bool("v", false, "log every request")
		claudeBin = fs.String("claude-bin", "claude", "claude executable for hosted sessions")
		piBin     = fs.String("pi-bin", "pi", "pi executable for hosted sessions")
		codexBin  = fs.String("codex-bin", "codex", "codex executable for hosted sessions (experimental adapter)")
		ocBin     = fs.String("opencode-bin", "opencode", "opencode executable for agentd's own server (experimental adapter)")
		hmBin     = fs.String("hermes-bin", "hermes", "hermes executable, for 'hermes gateway attach' (experimental adapter)")
		hmStart   = fs.Bool("hermes-start-gateway", false, "let a prompt start the Hermes gateway when none runs; it may start your messaging bots too (experimental adapter)")
		idle      = fs.Duration("hosted-idle", 30*time.Minute, "end a hosted process after this long idle (0: never)")
		hookWait  = fs.Duration("hook-wait", 120*time.Second, "how long a terminal permission request waits for the phone")
		secret    = fs.String("hook-secret", DefaultHookSecretFile(), "hook relay secret file (created if missing)")
		policy    = fs.String("policy", DefaultPolicyFile(), "\"always allow Bash\" policy file (created on first change)")
		approve   = fs.Duration("approval-timeout", 30*time.Minute, "deny a hosted session's permission request or question unanswered this long (0: never)")
		listed    = fs.String("session-providers", DefaultSessionProviders, "providers GET /api/sessions lists without ?provider= (comma list; env AGENTD_SESSION_PROVIDERS)")
	)
	fs.IntVar(port, "p", 0, "shorthand for --port")
	fs.StringVar(iface, "i", "", "shorthand for --interface")
	fs.StringVar(iface, "if", "", "alias of --interface")
	if err := fs.Parse(args); err != nil {
		return Settings{}, err
	}
	if fs.NArg() > 0 {
		return Settings{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	et, err := LoadET(*cfgPath)
	if err != nil {
		return Settings{}, err
	}
	s := Settings{
		ConfigPath: *cfgPath, AllowCORS: *cors || getenv("EVEN_ALLOW_CORS") == "1",
		Name: firstNonEmpty(*name, et.Name), DefaultProvider: firstNonEmpty(et.Provider, "claude"),
		Cwd: et.Cwd, ClaudeHome: *claude, PiDir: *pi, CodexHome: *codexHome, OpencodeData: *ocData, OpencodeState: *ocState, HermesHome: *hmHome,
		Verbose:   *verbose,
		ClaudeBin: *claudeBin, PiBin: *piBin, CodexBin: *codexBin, OpencodeBin: *ocBin, HermesBin: *hmBin, HermesStartGateway: *hmStart,
		HostedIdle: *idle, HookWait: *hookWait, HookSecretFile: *secret, PolicyFile: *policy,
		ApprovalTimeout: *approve, PiExtension: DefaultPiExtension(),
	}
	if s.HostedIdle < 0 || s.HookWait <= 0 || s.ApprovalTimeout < 0 {
		return Settings{}, errors.New("--hosted-idle and --approval-timeout must be >= 0 and --hook-wait > 0")
	}
	providers := *listed
	s.SessionProvidersDefault = !set["session-providers"]
	if !set["session-providers"] && getenv("AGENTD_SESSION_PROVIDERS") != "" {
		providers = getenv("AGENTD_SESSION_PROVIDERS")
		s.SessionProvidersDefault = false
	}
	if s.SessionProviders, err = splitList(providers); err != nil {
		return Settings{}, fmt.Errorf("--session-providers: %w", err)
	}

	s.Token = firstNonEmpty(getenv("BRIDGE_TOKEN"), et.Token)
	if s.Token == "" {
		return Settings{}, fmt.Errorf("no token: set BRIDGE_TOKEN or \"token\" in %s", *cfgPath)
	}

	switch {
	case set["port"] || set["p"]:
		s.Port = *port
	case getenv("PORT") != "":
		p, err := strconv.Atoi(getenv("PORT"))
		if err != nil {
			return Settings{}, fmt.Errorf("PORT: %w", err)
		}
		s.Port = p
	case et.Port != 0:
		s.Port = et.Port
	default:
		s.Port = DefaultPort
	}
	if s.Port <= 0 || s.Port > 65535 {
		return Settings{}, fmt.Errorf("invalid port %d", s.Port)
	}

	modes := 0
	for _, on := range []bool{*lan, *tailscale, *iface != "", *listen != "", *loopback} {
		if on {
			modes++
		}
	}
	if modes > 1 {
		return Settings{}, errors.New("--lan, --tailscale, --interface, --listen and --loopback are mutually exclusive")
	}
	switch {
	case *lan:
		s.Mode = ModeLAN
	case *tailscale:
		s.Mode = ModeTailscale
	case *iface != "":
		s.Mode, s.Interface = ModeInterface, *iface
	case *listen != "":
		s.Mode, s.Listen = ModeListen, *listen
	case *loopback:
		s.Mode = ModeLoopback
	default:
		switch et.Network.Mode {
		case "", ModeLAN:
			s.Mode = ModeLAN
		case ModeTailscale:
			s.Mode = ModeTailscale
		case ModeInterface:
			if et.Network.Name == "" {
				return Settings{}, fmt.Errorf("%s: network mode interface without a name", *cfgPath)
			}
			s.Mode, s.Interface = ModeInterface, et.Network.Name
		case "expose":
			// No tunnels in agentd (design: Security; owner decision S10): refuse rather than guess a binding.
			return Settings{}, fmt.Errorf("%s: network mode expose (public tunnel) is not supported by agentd; use lan, tailscale or interface, or --listen", *cfgPath)
		default:
			return Settings{}, fmt.Errorf("%s: unknown network mode %q", *cfgPath, et.Network.Mode)
		}
	}
	return s, nil
}

// Binding is where to listen and which address to put in the pairing URL.
type Binding struct {
	Addrs     []string // host:port; loopback is always included (or covered by 0.0.0.0)
	Advertise string   // host for the pairing URL
}

// Resolver finds addresses; tests replace it.
type Resolver struct {
	InterfaceIPv4 func(name string) (string, error)
	TailscaleIPv4 func() (string, error)
	PrivateIPv4   func() string
}

// System resolves with the real network interfaces and the tailscale CLI.
var System = Resolver{InterfaceIPv4: interfaceIPv4, TailscaleIPv4: tailscaleIPv4, PrivateIPv4: privateIPv4}

// Bind works out the listen addresses for the settings.
func (s Settings) Bind(r Resolver) (Binding, error) {
	port := strconv.Itoa(s.Port)
	loop := net.JoinHostPort("127.0.0.1", port)
	switch s.Mode {
	case ModeLAN:
		adv := r.PrivateIPv4()
		if adv == "" {
			adv = "127.0.0.1"
		}
		return Binding{Addrs: []string{net.JoinHostPort("0.0.0.0", port)}, Advertise: adv}, nil
	case ModeTailscale:
		ip, err := r.TailscaleIPv4()
		if err != nil {
			return Binding{}, fmt.Errorf("tailscale: %w", err)
		}
		return Binding{Addrs: []string{net.JoinHostPort(ip, port), loop}, Advertise: ip}, nil
	case ModeInterface:
		ip, err := r.InterfaceIPv4(s.Interface)
		if err != nil {
			return Binding{}, err
		}
		return Binding{Addrs: []string{net.JoinHostPort(ip, port), loop}, Advertise: ip}, nil
	case ModeListen:
		host, p, err := net.SplitHostPort(s.Listen)
		if err != nil {
			host, p = s.Listen, port
		}
		addr := net.JoinHostPort(host, p)
		ip := net.ParseIP(host)
		if ip != nil && ip.IsUnspecified() {
			return Binding{Addrs: []string{addr}, Advertise: firstNonEmpty(r.PrivateIPv4(), "127.0.0.1")}, nil
		}
		addrs := []string{addr}
		if ip == nil || !ip.IsLoopback() {
			addrs = append(addrs, loop)
		}
		return Binding{Addrs: addrs, Advertise: host}, nil
	}
	return Binding{Addrs: []string{loop}, Advertise: "127.0.0.1"}, nil
}

// PairingURL is the URL the app scans (even-terminal format):
// http://<host>:<port>?token=<token>&defaultProvider=<p>&name=<n>.
func (s Settings) PairingURL(host string) string {
	q := url.Values{}
	q.Set("token", s.Token)
	q.Set("defaultProvider", s.DefaultProvider)
	if s.Name != "" {
		q.Set("name", s.Name)
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(s.Port)) + "?" + q.Encode()
}

var privateRe = regexp.MustCompile(`^(10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.)`)

func privateIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if ip4 := n.IP.To4(); ip4 != nil && privateRe.MatchString(ip4.String()) {
				return ip4.String()
			}
		}
	}
	return ""
}

func interfaceIPv4(name string) (string, error) {
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return "", fmt.Errorf("interface %s: %w", name, err)
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return "", fmt.Errorf("interface %s: %w", name, err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
			return n.IP.To4().String(), nil
		}
	}
	return "", fmt.Errorf("interface %s has no IPv4 address", name)
}

func tailscaleIPv4() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "ip", "-4").Output()
	if err != nil {
		return "", err
	}
	line, _, _ := bytes.Cut(bytes.TrimSpace(out), []byte("\n"))
	ip := net.ParseIP(strings.TrimSpace(string(line)))
	if ip == nil || ip.To4() == nil {
		return "", fmt.Errorf("unexpected output %q", out)
	}
	return ip.String(), nil
}

// splitList reads a comma list of names: blanks around names are dropped, duplicates and an empty
// list are errors (an empty /sessions by mistake would look like a broken server).
func splitList(v string) ([]string, error) {
	var out []string
	for _, n := range strings.Split(v, ",") {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if slices.Contains(out, n) {
			return nil, fmt.Errorf("%q is listed twice", n)
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil, errors.New("no provider listed")
	}
	return out, nil
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}
