package provider

import (
	"os"
	"slices"
	"strings"
)

// agentdEnv are agentd's own settings in its environment. BRIDGE_TOKEN is the API token: a hosted
// agent's tool calls (a prompt-injected `env`, for one) must never see it.
var agentdEnv = []string{"BRIDGE_TOKEN", "PORT", "EVEN_ALLOW_CORS"}

// ChildEnv is the environment for an agent process agentd starts: agentd's own, without agentd's
// settings and without the variables named in drop, plus extra.
func ChildEnv(extra []string, drop ...string) []string {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(agentdEnv, name) || slices.Contains(drop, name)
	})
	return append(env, extra...)
}
