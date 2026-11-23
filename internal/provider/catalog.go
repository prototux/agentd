package provider

import "slices"

// Descriptor is what agentd says about a provider it knows in /info `server.providers`, so a client can
// offer only what this server runs instead of a list of its own. The capabilities are what the adapter
// supports at all; whether one session can be driven right now is its Drive.
type Descriptor struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	// Installed: the adapter is registered (its agent was found on this machine). A name the API accepts
	// but does not serve here (Plan) is listed with Installed false.
	Installed bool `json:"installed"`
	// Experimental: see Session.Experimental.
	Experimental     bool `json:"experimental"`
	CanFollow        bool `json:"canFollow"`        // lists sessions and follows their transcripts
	CanHost          bool `json:"canHost"`          // starts, resumes and prompts sessions as its own process
	CanDriveTerminal bool `json:"canDriveTerminal"` // prompts a session live in a terminal (tmux, inbox, stop hook)
	CanApprove       bool `json:"canApprove"`       // answers permission requests from the phone
}

// Known describes the providers agentd has adapters for, in the order clients should show them. All
// five follow, host, type into a tmux pane between turns and answer approvals (hosted sessions; Claude's
// terminal sessions too, through its hooks).
var Known = []Descriptor{
	{Name: "claude", Label: "Claude Code", CanFollow: true, CanHost: true, CanDriveTerminal: true, CanApprove: true},
	{Name: "pi", Label: "pi", CanFollow: true, CanHost: true, CanDriveTerminal: true, CanApprove: true},
	{Name: "codex", Label: "Codex", Experimental: true, CanFollow: true, CanHost: true, CanDriveTerminal: true, CanApprove: true},
	{Name: "opencode", Label: "opencode", Experimental: true, CanFollow: true, CanHost: true, CanDriveTerminal: true, CanApprove: true},
	{Name: "hermes", Label: "Hermes Agent", Experimental: true, CanFollow: true, CanHost: true, CanDriveTerminal: true, CanApprove: true},
}

// Providers describes every canonical name the registry accepts (served or planned, aliases left
// out): the Known ones in Known order, then any other in registration order with its name as label and
// no capability claimed.
func (r *Registry) Providers() []Descriptor {
	var names []string
	for _, k := range Known {
		if r.adapters[k.Name] != nil || slices.Contains(r.planned, k.Name) {
			names = append(names, k.Name)
		}
	}
	for _, n := range append(slices.Clone(r.order), r.planned...) {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	out := make([]Descriptor, 0, len(names))
	for _, n := range names {
		d := Descriptor{Name: n, Label: n}
		if i := slices.IndexFunc(Known, func(k Descriptor) bool { return k.Name == n }); i >= 0 {
			d = Known[i]
		}
		d.Installed = r.adapters[n] != nil
		out = append(out, d)
	}
	return out
}
