package config

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const tok = "0123456789abcdef0123456789abcdef"

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestParseFromConfig(t *testing.T) {
	p := writeConfig(t, `{"version":1,"provider":"claude","cwd":"/w","network":{"mode":"interface","name":"enp0s3"},"port":3456,"token":"`+tok+`","name":"box"}`)
	s, err := Parse([]string{"--config", p}, env(nil), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if s.Token != tok || s.Port != 3456 || s.Mode != ModeInterface || s.Interface != "enp0s3" || s.Name != "box" || s.Expose() != "other" {
		t.Fatalf("settings %+v", s)
	}
}

func TestPrecedence(t *testing.T) {
	p := writeConfig(t, `{"version":1,"port":3456,"token":"`+tok+`"}`)
	s, err := Parse([]string{"--config", p}, env(map[string]string{"PORT": "4000", "BRIDGE_TOKEN": "envtoken"}), io.Discard)
	if err != nil || s.Port != 4000 || s.Token != "envtoken" || s.Mode != ModeLAN {
		t.Fatalf("env: %+v %v", s, err)
	}
	s, err = Parse([]string{"--config", p, "-p", "3457", "--loopback"}, env(map[string]string{"PORT": "4000"}), io.Discard)
	if err != nil || s.Port != 3457 || s.Mode != ModeLoopback {
		t.Fatalf("flag: %+v %v", s, err)
	}
}

func TestErrors(t *testing.T) {
	p := writeConfig(t, `{"version":1,"token":"`+tok+`"}`)
	if _, err := Parse([]string{"--config", p, "--lan", "--tailscale"}, env(nil), io.Discard); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("exclusive: %v", err)
	}
	empty := writeConfig(t, `{"version":1}`)
	if _, err := Parse([]string{"--config", empty}, env(nil), io.Discard); err == nil || !strings.Contains(err.Error(), "no token") {
		t.Fatalf("token: %v", err)
	}
	// S10: a public tunnel in the even-terminal config refuses to start; an explicit binding flag still works.
	expose := writeConfig(t, `{"version":1,"token":"`+tok+`","network":{"mode":"expose","provider":"pinggy"}}`)
	if _, err := Parse([]string{"--config", expose}, env(nil), io.Discard); err == nil || !strings.Contains(err.Error(), "expose") {
		t.Fatalf("expose: %v", err)
	}
	if s, err := Parse([]string{"--config", expose, "--loopback"}, env(nil), io.Discard); err != nil || s.Mode != ModeLoopback {
		t.Fatalf("expose with --loopback: %+v %v", s, err)
	}
	bad := writeConfig(t, `{"version":2,"token":"x"}`)
	if _, err := Parse([]string{"--config", bad}, env(nil), io.Discard); err == nil {
		t.Fatal("version 2 accepted")
	}
}

func TestBind(t *testing.T) {
	r := Resolver{
		InterfaceIPv4: func(string) (string, error) { return "192.0.2.10", nil },
		TailscaleIPv4: func() (string, error) { return "100.64.0.1", nil },
		PrivateIPv4:   func() string { return "192.168.1.5" },
	}
	cases := []struct {
		s    Settings
		want Binding
	}{
		{Settings{Port: 3457, Mode: ModeLAN}, Binding{[]string{"0.0.0.0:3457"}, "192.168.1.5"}},
		{Settings{Port: 3457, Mode: ModeInterface, Interface: "enp0s3"}, Binding{[]string{"192.0.2.10:3457", "127.0.0.1:3457"}, "192.0.2.10"}},
		{Settings{Port: 3457, Mode: ModeTailscale}, Binding{[]string{"100.64.0.1:3457", "127.0.0.1:3457"}, "100.64.0.1"}},
		{Settings{Port: 3457, Mode: ModeListen, Listen: "10.0.0.2"}, Binding{[]string{"10.0.0.2:3457", "127.0.0.1:3457"}, "10.0.0.2"}},
		{Settings{Port: 3457, Mode: ModeListen, Listen: "127.0.0.1:9000"}, Binding{[]string{"127.0.0.1:9000"}, "127.0.0.1"}},
		{Settings{Port: 3457, Mode: ModeLoopback}, Binding{[]string{"127.0.0.1:3457"}, "127.0.0.1"}},
	}
	for _, c := range cases {
		got, err := c.s.Bind(r)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v %v, want %+v", c.s.Mode, got, err, c.want)
		}
	}
}

func TestPairingURL(t *testing.T) {
	s := Settings{Token: tok, Port: 3456, DefaultProvider: "claude", Name: "my box"}
	got := s.PairingURL("192.168.1.5")
	want := "http://192.168.1.5:3456?defaultProvider=claude&name=my+box&token=" + tok
	if got != want {
		t.Fatalf("got %s", got)
	}
}

func TestPolicyFileFlag(t *testing.T) {
	p := writeConfig(t, `{"version":1,"token":"`+tok+`"}`)
	s, err := Parse([]string{"--config", p}, env(nil), io.Discard)
	if err != nil || s.PolicyFile != DefaultPolicyFile() {
		t.Fatalf("default: %q %v", s.PolicyFile, err)
	}
	s, err = Parse([]string{"--config", p, "--policy", "/tmp/custom-policy.json"}, env(nil), io.Discard)
	if err != nil || s.PolicyFile != "/tmp/custom-policy.json" {
		t.Fatalf("flag: %q %v", s.PolicyFile, err)
	}
}

func TestSessionProvidersAndApprovalTimeout(t *testing.T) {
	p := writeConfig(t, `{"version":1,"token":"`+tok+`"}`)
	s, err := Parse([]string{"--config", p}, env(nil), io.Discard)
	if err != nil || !reflect.DeepEqual(s.SessionProviders, []string{"claude", "pi", "codex", "opencode", "hermes"}) || !s.SessionProvidersDefault ||
		s.ApprovalTimeout.Minutes() != 30 || s.CodexBin != "codex" || s.OpencodeBin != "opencode" ||
		s.HermesBin != "hermes" || s.HermesStartGateway {
		t.Fatalf("defaults: %v %v %v %v", s.SessionProviders, s.SessionProvidersDefault, s.ApprovalTimeout, err)
	}
	s, err = Parse([]string{"--config", p, "--hermes-start-gateway", "--hermes-home", "/tmp/hh"}, env(nil), io.Discard)
	if err != nil || !s.HermesStartGateway || s.HermesHome != "/tmp/hh" {
		t.Fatalf("hermes flags: %v %q %v", s.HermesStartGateway, s.HermesHome, err)
	}
	s, err = Parse([]string{"--config", p}, env(map[string]string{"AGENTD_SESSION_PROVIDERS": " pi , claude"}), io.Discard)
	if err != nil || !reflect.DeepEqual(s.SessionProviders, []string{"pi", "claude"}) || s.SessionProvidersDefault {
		t.Fatalf("env: %v %v", s.SessionProviders, err)
	}
	s, err = Parse([]string{"--config", p, "--session-providers", "claude", "--approval-timeout", "0"},
		env(map[string]string{"AGENTD_SESSION_PROVIDERS": "pi"}), io.Discard)
	if err != nil || !reflect.DeepEqual(s.SessionProviders, []string{"claude"}) || s.SessionProvidersDefault || s.ApprovalTimeout != 0 {
		t.Fatalf("flag over env: %v %v %v", s.SessionProviders, s.ApprovalTimeout, err)
	}
	for _, bad := range [][]string{{"--session-providers", " , "}, {"--session-providers", "pi,pi"}, {"--approval-timeout", "-1s"}} {
		if _, err := Parse(append([]string{"--config", p}, bad...), env(nil), io.Discard); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
