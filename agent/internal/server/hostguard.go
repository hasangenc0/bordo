package server

import (
	"regexp"
)

// bash and code_exec run in a sandbox container, never on the machine Bordo or a deploy region runs
// on. Commands that install or join a host (the node installer, k3s, a cloudflared service) would
// change the wrong thing there, or fail half way, so they are refused with the tool that does the job.
var hostCommandRE = regexp.MustCompile(`(?i)install-node\.sh|get\.k3s\.io|k3s-agent|k3s\s+(server|agent)|cloudflared\s+service\s+install|BORDO_JOIN_TOKEN`)

// hostCommandGuard returns the refusal for a sandbox command that targets the host, or "".
func hostCommandGuard(name string, input map[string]any) string {
	if name != "bash" && name != "code_exec" {
		return ""
	}
	cmd, _ := input["command"].(string)
	if !hostCommandRE.MatchString(cmd) {
		return ""
	}
	return "Refused: this command installs or joins a machine, but your shell is an isolated sandbox container, not the server or a deploy machine, so it would act on the wrong thing. " +
		"To add a deploy machine call region_add_machine (it creates the server on the user's Hetzner account and joins it by itself). " +
		"If the user brings their own machine, call region_add and give them its complete join_command to run in that machine's own shell. " +
		"Do not run it yourself and do not retry it in another form."
}
