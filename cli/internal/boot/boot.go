// Package boot is the contract between whatever creates a Bordo server (this CLI, the phone app) and
// the server's first boot. The creator hands the server two files in cloud-init user data: a small,
// static shell script (first-boot.sh) and a JSON file (boot.json) with everything that varies. The
// script installs Docker and the bordo CLI and runs `bordo boot`, which does the real work in Go.
//
// Both files and the user data are pure functions of their inputs: no clock, no randomness. A Swift
// implementation emits the same bytes, and deploy/boot/testdata pins them for both languages. See
// docs/internal/boot-contract.md.
package boot

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// FirstBootScript is deploy/boot/first-boot.sh. A go:embed cannot reach outside the module, so the
// file is copied here; TestScriptMatchesDeploy fails when the two differ.
//
//go:embed first-boot.sh
var FirstBootScript []byte

const (
	// Version is the only boot.json version this CLI understands.
	Version = 1
	// MaxUserData is Hetzner's limit on user data, in bytes.
	MaxUserData = 32 * 1024

	// Path of the files on the server.
	BootJSONPath  = "/etc/bordo/boot.json"
	FirstBootPath = "/usr/local/sbin/bordo-first-boot"

	ProviderDeepSeek  = "deepseek"
	ProviderAnthropic = "anthropic"

	// Redacted replaces secrets in the dry-run view.
	Redacted = "<redacted>"
)

// Config is boot.json. Field order is the order of the keys in the file.
type Config struct {
	Version            int    `json:"version"`
	Hostname           string `json:"hostname,omitempty"`             // public hostname of the agent
	TunnelToken        string `json:"tunnel_token,omitempty"`         // Cloudflare Tunnel connector token (secret)
	PairHash           string `json:"pair_hash,omitempty"`            // hex SHA-256 of the normalised first pairing code
	LLMProvider        string `json:"llm_provider,omitempty"`         // deepseek | anthropic
	LLMKey             string `json:"llm_key,omitempty"`              // secret
	CloudflareAPIToken string `json:"cloudflare_api_token,omitempty"` // secret: lets the agent publish domains
	HCloudToken        string `json:"hcloud_token,omitempty"`         // secret: lets the agent create region machines on Hetzner
	CLIVersion         string `json:"cli_version,omitempty"`          // bordo CLI release to install, e.g. v0.4.1
}

var (
	hostLabelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	hashRE      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	versionRE   = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+([-+.][0-9A-Za-z.-]+)?$`)
	// Secrets are printable ASCII without spaces: wide enough for every token format in use, narrow
	// enough that JSON escaping only ever concerns " and \.
	secretRE = regexp.MustCompile(`^[\x21-\x7e]{8,1000}$`)
)

// Validate checks every field. Errors never contain a secret value.
func (c Config) Validate() error {
	if c.Version != Version {
		return fmt.Errorf("boot config: unsupported version %d (this bordo understands version %d)", c.Version, Version)
	}
	if c.Hostname != "" {
		if err := validHostname(c.Hostname); err != nil {
			return err
		}
	}
	if c.TunnelToken != "" && !secretRE.MatchString(c.TunnelToken) {
		return errors.New("boot config: tunnel_token has characters or a length that is not allowed")
	}
	if c.PairHash != "" && !hashRE.MatchString(c.PairHash) {
		return errors.New("boot config: pair_hash must be 64 lowercase hex characters")
	}
	switch c.LLMProvider {
	case "", ProviderDeepSeek, ProviderAnthropic:
	default:
		return fmt.Errorf("boot config: unknown llm_provider %q (want %s or %s)", c.LLMProvider, ProviderDeepSeek, ProviderAnthropic)
	}
	if c.LLMKey != "" {
		if c.LLMProvider == "" {
			return errors.New("boot config: llm_key needs llm_provider")
		}
		if !secretRE.MatchString(c.LLMKey) {
			return errors.New("boot config: llm_key has characters or a length that is not allowed")
		}
	}
	if c.CloudflareAPIToken != "" && !secretRE.MatchString(c.CloudflareAPIToken) {
		return errors.New("boot config: cloudflare_api_token has characters or a length that is not allowed")
	}
	if c.HCloudToken != "" && !secretRE.MatchString(c.HCloudToken) {
		return errors.New("boot config: hcloud_token has characters or a length that is not allowed")
	}
	if c.CLIVersion != "" && !versionRE.MatchString(c.CLIVersion) {
		return fmt.Errorf("boot config: invalid cli_version %q", c.CLIVersion)
	}
	return nil
}

func validHostname(h string) error {
	if len(h) > 253 {
		return errors.New("boot config: hostname is too long")
	}
	for _, l := range strings.Split(h, ".") {
		if !hostLabelRE.MatchString(l) {
			return fmt.Errorf("boot config: hostname %q is not a valid lowercase hostname", h)
		}
	}
	return nil
}

// Secrets lists the non-empty secret values, for scrubbing text that might contain them.
func (c Config) Secrets() []string {
	var out []string
	for _, s := range []string{c.TunnelToken, c.LLMKey, c.CloudflareAPIToken, c.HCloudToken} {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Marshal returns the canonical boot.json: compact, UTF-8, keys in declaration order, empty fields
// omitted (version never), no HTML escaping. The result has no trailing newline.
func (c Config) Marshal() ([]byte, error) {
	c.Version = Version
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return encode(c)
}

func encode(c Config) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(c); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// Parse reads and validates a boot.json. Unknown keys are ignored (a newer creator may add fields
// that an older server does not need); an unknown version is refused.
func Parse(b []byte) (Config, error) {
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return Config{}, errors.New("boot config: not valid JSON") // never echo the content
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// UserData renders the cloud-config user data for c. It fails when the result would exceed MaxUserData.
func UserData(c Config) (string, error) {
	bj, err := c.Marshal()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("#cloud-config\n")
	b.WriteString("write_files:\n")
	writeFile(&b, BootJSONPath, "0600", bj)
	writeFile(&b, FirstBootPath, "0755", FirstBootScript)
	b.WriteString("runcmd:\n")
	b.WriteString("  - [ " + FirstBootPath + " ]\n")
	if b.Len() > MaxUserData {
		return "", fmt.Errorf("boot: user data is %d bytes, over the %d byte limit", b.Len(), MaxUserData)
	}
	return b.String(), nil
}

func writeFile(b *strings.Builder, path, perm string, content []byte) {
	fmt.Fprintf(b, "  - path: %s\n", path)
	b.WriteString("    owner: root:root\n")
	fmt.Fprintf(b, "    permissions: %q\n", perm)
	b.WriteString("    encoding: b64\n")
	b.WriteString("    content: " + base64.StdEncoding.EncodeToString(content) + "\n")
}

// DescribeUserData is the --dry-run view: the files user data would create, decoded, with every
// secret replaced by <redacted>. It is for people; it is not the user data itself.
func DescribeUserData(c Config) (string, error) {
	ud, err := UserData(c)
	if err != nil {
		return "", err
	}
	red := c
	red.Version = Version
	for _, p := range []*string{&red.TunnelToken, &red.LLMKey, &red.CloudflareAPIToken, &red.HCloudToken} {
		if *p != "" {
			*p = Redacted
		}
	}
	bj, err := encode(red)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# user data: %d bytes (Hetzner allows %d). Shown decoded, secrets redacted.\n\n", len(ud), MaxUserData)
	fmt.Fprintf(&b, "--- %s (owner root:root, mode 0600) ---\n%s\n\n", BootJSONPath, bj)
	fmt.Fprintf(&b, "--- %s (owner root:root, mode 0755) ---\n%s\n", FirstBootPath, FirstBootScript)
	fmt.Fprintf(&b, "--- runcmd ---\n%s\n", FirstBootPath)
	return b.String(), nil
}
