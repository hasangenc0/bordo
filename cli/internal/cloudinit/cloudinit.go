// Package cloudinit renders the first-boot script that turns a blank Linux VM into a Bordo
// server. It is a pure function of its inputs (no network, no clock, no randomness) so any
// front end, whether the CLI today or a mobile or hosted flow later, produces the same bytes
// and the output can be pinned by a golden file.
package cloudinit

import (
	_ "embed"
	"fmt"
	"regexp"
	"strings"
	"text/template"
)

//go:embed bootstrap.sh.tmpl
var scriptTmpl string

//go:embed cloud-config.yaml.tmpl
var configTmpl string

// Params is everything that varies between servers.
type Params struct {
	// Hostname is the machine name. Letters, digits and hyphens.
	Hostname string
	// CLIVersion pins the bordo CLI release (e.g. v0.4.2). Empty installs the latest.
	CLIVersion string
	// PairBootstrapHash is the hex SHA-256 of a one-time pairing code the provisioning tool kept.
	// Only the hash goes into the server's boot data, so reading it does not reveal the code.
	PairBootstrapHash string
	// DeepSeekKey, when set, runs 'bordo setup' non-interactively at the end. Boot data is
	// readable from the instance metadata service, so leaving this empty and finishing setup
	// from the phone or CLI is the safer path.
	DeepSeekKey string
	// SecretsStep replaces the default secrets section of the script (a shell snippet). Leave
	// empty for the default, which uses the local secrets backend when the installed CLI has one.
	SecretsStep string
	// TunnelToken is a Cloudflare Tunnel connector token. When set it is written to a root-only
	// (0600) file on the server, stored in the stack's secrets as CLOUDFLARE_TUNNEL_TOKEN, and the
	// stack is started with the compose "cloudflare" profile. It never goes on a command line.
	TunnelToken string
}

var (
	hostRE    = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	versionRE = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+([-+.][0-9A-Za-z.-]+)?$`)
	hashRE    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	tunnelRE  = regexp.MustCompile(`^[A-Za-z0-9+/=_.-]{32,1000}$`)
	keyRE     = regexp.MustCompile(`^[A-Za-z0-9._-]{8,200}$`)
)

// DefaultSecretsStep is the secrets section used when Params.SecretsStep is empty.
//
// REPLACEABLE: this is the one place that depends on how the secrets backend is chosen. It
// expects 'bordo secrets init --local', the zero-account local backend, and stops with a clear
// message when the installed CLI does not have it, instead of falling back to the Infisical flow
// that needs a browser login and cannot run unattended.
const DefaultSecretsStep = `if bordo secrets init --help 2>&1 | grep -q -- '--local'; then
  bordo secrets init --local
else
  echo "bordo bootstrap: this bordo CLI has no local secrets backend (secrets init --local)." >&2
  echo "bordo bootstrap: install a newer CLI (BORDO_VERSION) or supply a secrets step." >&2
  exit 3
fi`

// Render returns the cloud-config document. Every input is validated: they are interpolated into
// a shell script that runs as root.
func Render(p Params) (string, error) {
	if !hostRE.MatchString(p.Hostname) {
		return "", fmt.Errorf("cloudinit: invalid hostname %q", p.Hostname)
	}
	if p.CLIVersion != "" && !versionRE.MatchString(p.CLIVersion) {
		return "", fmt.Errorf("cloudinit: invalid CLI version %q", p.CLIVersion)
	}
	if p.PairBootstrapHash != "" && !hashRE.MatchString(p.PairBootstrapHash) {
		return "", fmt.Errorf("cloudinit: pairing hash must be 64 lowercase hex characters")
	}
	if p.DeepSeekKey != "" && !keyRE.MatchString(p.DeepSeekKey) {
		return "", fmt.Errorf("cloudinit: the LLM key has characters that are not allowed in boot data") // never echo it
	}
	if p.TunnelToken != "" && !tunnelRE.MatchString(p.TunnelToken) {
		return "", fmt.Errorf("cloudinit: the tunnel token has characters that are not allowed in boot data") // never echo it
	}
	if strings.Contains(p.SecretsStep, "\r") || strings.Contains(p.SecretsStep, "\x00") {
		return "", fmt.Errorf("cloudinit: secrets step has control characters")
	}
	steps := p.SecretsStep
	if strings.TrimSpace(steps) == "" {
		steps = DefaultSecretsStep
	}

	var script strings.Builder
	st, err := template.New("script").Parse(scriptTmpl)
	if err != nil {
		return "", err
	}
	if err := st.Execute(&script, map[string]any{"P": p, "SecretsStep": strings.TrimRight(steps, "\n")}); err != nil {
		return "", err
	}

	var out strings.Builder
	ct, err := template.New("config").Funcs(template.FuncMap{"indent": indent}).Parse(configTmpl)
	if err != nil {
		return "", err
	}
	if err := ct.Execute(&out, map[string]any{"P": p, "Script": script.String()}); err != nil {
		return "", err
	}
	return out.String(), nil
}

func indent(n int, s string) string {
	pad := strings.Repeat(" ", n)
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = pad + l
		}
	}
	return strings.Join(lines, "\n")
}
