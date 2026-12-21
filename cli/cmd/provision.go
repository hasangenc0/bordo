package cmd

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/hasangenc0/bordo/cli/internal/boot"
	"github.com/hasangenc0/bordo/cli/internal/hetzner"
	"github.com/spf13/cobra"
)

// ProvisionCmd returns `bordo provision`: create a Bordo server at a cloud provider without ever
// logging in to it.
func ProvisionCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "provision",
		Short: "Create a ready-to-use Bordo server at a cloud provider",
		Long: `Creates a server, a firewall and the boot data that installs Docker and Bordo, so you
never SSH in. Today: Hetzner Cloud.

  bordo provision hetzner     create (or find) the server and wait for it
  bordo provision destroy     delete a server this command created`,
	}
	cmd.AddCommand(provisionHetznerCmd(), provisionDestroyCmd())
	return cmd
}

type provisionFlags struct {
	name, location, serverType, image string
	allowSSH                          bool
	sshKeys                           []string
	llmKeyFromEnv                     bool
	llmProvider                       string
	cliVersion                        string
	publicURL                         string
	cloudflareHostname                string
	timeout                           time.Duration
	dryRun                            bool
	yes                               bool
}

func addCommonFlags(cmd *cobra.Command, f *provisionFlags) {
	cmd.Flags().StringVar(&f.name, "name", "bordo", "server name (re-running with the same name reuses the server)")
}

func provisionHetznerCmd() *cobra.Command {
	f := &provisionFlags{}
	cmd := &cobra.Command{
		Use:   "hetzner",
		Short: "Provision a Bordo server on Hetzner Cloud",
		Long: `Creates a Hetzner Cloud server with a firewall that allows NO inbound traffic (the
server is reached through an outbound tunnel), and boot data (cloud-init) that installs Docker and
the bordo CLI and runs 'bordo boot' to start the stack. The boot data is a small static script plus
a JSON file of settings; see docs/internal/boot-contract.md.

The API token is read from HCLOUD_TOKEN, or asked for with a hidden prompt. It is used only for
the API calls from this machine and is never written to disk, logged, or sent to the server.

Running it again with the same --name finds the existing server instead of making another.
--dry-run prints the boot data, decoded and with secrets redacted, and changes nothing.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if f.dryRun {
				return runProvisionDryRun(cmd.OutOrStdout(), f)
			}
			if err := normalizeCloudflareFlags(f); err != nil {
				return err
			}
			token, err := hetznerToken(os.Getenv)
			if err != nil {
				return err
			}
			env := provisionEnv{
				client: hetzner.New(token), out: cmd.OutOrStdout(), http: http.DefaultClient,
				pollEvery: 5 * time.Second, getenv: os.Getenv,
			}
			if f.cloudflareHostname != "" {
				cfTok, err := cloudflareToken(os.Getenv)
				if err != nil {
					return err
				}
				env.tunnel, env.cfSecret = newTunnelProvider(cfTok), cfTok
			}
			return runProvisionHetzner(cmd.Context(), env, f)
		},
	}
	addCommonFlags(cmd, f)
	cmd.Flags().StringVar(&f.location, "location", "fsn1", "Hetzner location (fsn1, nbg1, hel1, ash, hil, sin)")
	cmd.Flags().StringVar(&f.serverType, "type", "cx23", "Hetzner server type (needs 4 GB RAM and 40 GB disk or more)")
	cmd.Flags().StringVar(&f.image, "image", "ubuntu-24.04", "OS image")
	cmd.Flags().BoolVar(&f.allowSSH, "allow-ssh", false, "also allow inbound TCP 22 (default: nothing inbound)")
	cmd.Flags().StringSliceVar(&f.sshKeys, "ssh-key", nil, "name of an SSH key already in your Hetzner project (use with --allow-ssh)")
	cmd.Flags().BoolVar(&f.llmKeyFromEnv, "llm-key-from-env", false, "finish first-run setup on the server with the LLM key from DEEPSEEK_API_KEY (or ANTHROPIC_API_KEY with --llm-provider anthropic). The key is in the server's boot data until first boot completes, readable from the instance metadata service")
	cmd.Flags().StringVar(&f.llmProvider, "llm-provider", boot.ProviderDeepSeek, "LLM provider for --llm-key-from-env: deepseek or anthropic")
	cmd.Flags().StringVar(&f.cliVersion, "cli-version", "", "pin the bordo CLI release installed on the server (default: latest)")
	cmd.Flags().StringVar(&f.publicURL, "public-url", "", "address the phone will reach the agent at (e.g. https://agent.example.com); enables the health wait and the pairing link")
	cmd.Flags().StringVar(&f.cloudflareHostname, "cloudflare-hostname", "", "publish the agent at this hostname (e.g. agent.example.com) through a new Cloudflare Tunnel; implies --public-url https://<hostname>. Needs CLOUDFLARE_API_TOKEN")
	cmd.Flags().DurationVar(&f.timeout, "timeout", 20*time.Minute, "how long to wait for the server")
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "print the boot data (decoded, secrets redacted) and exit without calling Hetzner")
	return cmd
}

func provisionDestroyCmd() *cobra.Command {
	f := &provisionFlags{}
	cmd := &cobra.Command{
		Use:   "destroy",
		Short: "Delete a Hetzner server (and its firewall) that 'bordo provision' created",
		Long: `Deletes the named server and its firewall. It refuses any server that does not carry the
label 'bordo provision' puts on its own, so it cannot remove something else in the project.
Everything on the server is lost. You are asked to type the name to confirm, or pass --yes.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			token, err := hetznerToken(os.Getenv)
			if err != nil {
				return err
			}
			return runDestroyHetzner(cmd.Context(), provisionEnv{
				client: hetzner.New(token), out: cmd.OutOrStdout(), in: os.Stdin, pollEvery: 3 * time.Second,
				// Asked for only when the server has a tunnel to remove.
				tunnelFor: func() (TunnelProvider, string, error) {
					t, err := cloudflareToken(os.Getenv)
					if err != nil {
						return nil, "", err
					}
					return newTunnelProvider(t), t, nil
				},
			}, f)
		},
	}
	addCommonFlags(cmd, f)
	cmd.Flags().BoolVar(&f.yes, "yes", false, "skip the confirmation prompt")
	return cmd
}

// provisionEnv is what the commands need from the outside world; tests substitute fakes.
type provisionEnv struct {
	client    *hetzner.Client
	out       io.Writer
	in        io.Reader
	http      *http.Client
	pollEvery time.Duration
	getenv    func(string) string
	// tunnel is the Cloudflare provider for provisioning (nil unless --cloudflare-hostname).
	tunnel TunnelProvider
	// cfSecret is the Cloudflare API token, kept only to scrub it from error text.
	cfSecret string
	// tunnelFor lazily builds the provider for destroy, and returns the API token to scrub.
	tunnelFor func() (TunnelProvider, string, error)
}

// hetznerToken reads HCLOUD_TOKEN, else asks without echo.
func hetznerToken(getenv func(string) string) (string, error) {
	if v := strings.TrimSpace(getenv("HCLOUD_TOKEN")); v != "" {
		return v, nil
	}
	if !isInteractive() {
		return "", errors.New("no Hetzner API token: set HCLOUD_TOKEN (create a read/write token under Security > API tokens in your Hetzner project)")
	}
	v, err := promptHidden(os.Stderr, "Hetzner Cloud API token (input hidden): ")
	if err != nil {
		return "", err
	}
	if v = strings.TrimSpace(v); v == "" {
		return "", errors.New("no token entered")
	}
	return v, nil
}

// buildBootConfig is the boot.json for a server this command creates.
func buildBootConfig(f *provisionFlags, getenv func(string) string, pairHash, tunnelToken string) (boot.Config, error) {
	c := boot.Config{
		Version:     boot.Version,
		Hostname:    publicHostname(f),
		TunnelToken: tunnelToken,
		PairHash:    pairHash,
		CLIVersion:  f.cliVersion,
	}
	if f.llmKeyFromEnv {
		provider, envName := f.llmProvider, ""
		switch provider {
		case "", boot.ProviderDeepSeek:
			provider, envName = boot.ProviderDeepSeek, "DEEPSEEK_API_KEY"
		case boot.ProviderAnthropic:
			envName = "ANTHROPIC_API_KEY"
		default:
			return boot.Config{}, fmt.Errorf("--llm-provider must be %s or %s", boot.ProviderDeepSeek, boot.ProviderAnthropic)
		}
		if c.LLMKey = strings.TrimSpace(getenv(envName)); c.LLMKey == "" {
			return boot.Config{}, fmt.Errorf("--llm-key-from-env needs %s to be set", envName)
		}
		c.LLMProvider = provider
	}
	return c, c.Validate()
}

// publicHostname is the hostname the agent is published at, when it is known: the Cloudflare
// hostname, else the host of an https --public-url.
func publicHostname(f *provisionFlags) string {
	if f.cloudflareHostname != "" {
		return f.cloudflareHostname
	}
	if u, err := url.Parse(f.publicURL); err == nil && u.Scheme == "https" && validateTunnelHostname(u.Hostname()) == nil {
		return u.Hostname()
	}
	return ""
}

func buildCloudInit(f *provisionFlags, getenv func(string) string, pairHash, tunnelToken string) (string, error) {
	c, err := buildBootConfig(f, getenv, pairHash, tunnelToken)
	if err != nil {
		return "", err
	}
	return boot.UserData(c)
}

func runProvisionDryRun(w io.Writer, f *provisionFlags) error {
	// A fixed placeholder hash: nothing real is generated, so a dry run leaks nothing. The decoded
	// view already shows secrets as <redacted>; the extra pass is belt and braces.
	if err := normalizeCloudflareFlags(f); err != nil {
		return err
	}
	tok := ""
	if f.cloudflareHostname != "" {
		tok = dryRunTunnelToken
	}
	c, err := buildBootConfig(f, os.Getenv, strings.Repeat("0", 64), tok)
	if err != nil {
		return err
	}
	out, err := boot.DescribeUserData(c)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, redactSecrets(out, c.Secrets()...))
	return err
}

func runProvisionHetzner(ctx context.Context, e provisionEnv, f *provisionFlags) error {
	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()

	if err := normalizeCloudflareFlags(f); err != nil {
		return err
	}
	code, hash, err := newPairingCode()
	if err != nil {
		return err
	}

	// The tunnel comes first: its connector token has to be in the server's boot data. An existing
	// server keeps its boot data, so a re-run does not touch the tunnel.
	var tun TunnelResult
	tunnelMade := false
	if f.cloudflareHostname != "" {
		if e.tunnel == nil {
			return errors.New("internal error: no Cloudflare provider")
		}
		existing, err := e.client.GetServerByName(ctx, f.name)
		if err != nil {
			return err
		}
		if existing == nil {
			fmt.Fprintf(e.out, "Creating Cloudflare Tunnel for %s...\n", f.cloudflareHostname)
			tun, err = e.tunnel.EnsureTunnel(ctx, TunnelSpec{Name: "bordo-" + f.name, Hostname: f.cloudflareHostname, Service: agentTunnelService})
			if err != nil {
				return fmt.Errorf("creating the Cloudflare Tunnel: %w", scrubbed(err, e.cfSecret, tun.ConnectorToken))
			}
			if tun.Hostname == "" {
				tun.Hostname = f.cloudflareHostname
			}
			tunnelMade = true
		}
	}
	rollback := func(cause error) error {
		if !tunnelMade {
			return cause
		}
		if rerr := rollbackTunnel(ctx, e.tunnel, tun, e.cfSecret, tun.ConnectorToken); rerr != nil {
			return fmt.Errorf("%w\n(the Cloudflare Tunnel %s could not be removed either, delete it in the Cloudflare dashboard: %v)", cause, tun.TunnelID, rerr)
		}
		fmt.Fprintln(e.out, "Removed the Cloudflare Tunnel again.")
		return cause
	}

	userData, err := buildCloudInit(f, e.getenv, hash, tun.ConnectorToken)
	if err != nil {
		return rollback(scrubbed(err, e.cfSecret, tun.ConnectorToken))
	}

	fmt.Fprintf(e.out, "Creating server %q (%s in %s)...\n", f.name, f.serverType, f.location)
	srv, created, err := e.client.Ensure(ctx, hetzner.Spec{
		Name: f.name, ServerType: f.serverType, Image: f.image, Location: f.location,
		AllowSSH: f.allowSSH, SSHKeys: f.sshKeys, UserData: userData, ServerLabels: serverLabelsFor(tunnelMade, tun),
	})
	if err != nil {
		return rollback(scrubbed(err, e.cfSecret, tun.ConnectorToken))
	}
	if !created && tunnelMade {
		// Lost a race with another run: the server already has its own boot data.
		_ = rollback(nil)
		tunnelMade = false
	}
	if !created {
		fmt.Fprintf(e.out, "Server %q already exists (%s); not creating another.\n", f.name, srv.IPv4())
		fmt.Fprintln(e.out, "Its first-boot settings were fixed when it was created, so this run has no new pairing code.")
		fmt.Fprintln(e.out, "Get one on the server with 'bordo pair --host <agent address>', or destroy and re-create it.")
	}

	if created {
		// Shown now, before the long wait: it exists nowhere else, and losing it to a timeout
		// would force a re-create.
		printPairing(e.out, code, f.publicURL)
	}

	fmt.Fprint(e.out, "Waiting for the server to start")
	srv, err = e.client.WaitRunning(ctx, srv.ID, e.pollEvery)
	fmt.Fprintln(e.out)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.out, "Server is running at %s. Installing Docker and Bordo takes a few more minutes.\n", srv.IPv4())

	if f.publicURL == "" {
		fmt.Fprintln(e.out, "\nThe firewall allows nothing in, so this command cannot check the stack from here.")
		fmt.Fprintln(e.out, "Once the agent is reachable (for example through a Cloudflare Tunnel), pair with the code above,")
		fmt.Fprintln(e.out, "or re-run with --public-url to have this command wait for it.")
		return nil
	}
	fmt.Fprint(e.out, "Waiting for the agent to answer")
	err = waitHealthy(ctx, e.http, strings.TrimRight(f.publicURL, "/")+"/healthz", e.pollEvery, e.out)
	fmt.Fprintln(e.out)
	if err != nil {
		return fmt.Errorf("the server is up but the agent did not answer at %s: %w\n(first-boot log on the server: /var/log/bordo-bootstrap.log)", f.publicURL, err)
	}
	fmt.Fprintln(e.out, "Healthy.")
	if created && f.cloudflareHostname != "" {
		fmt.Fprintf(e.out, "\nPair your phone now (the code works once):\n  %s\n  code: %s\n", PairLink(f.publicURL, code), groupCode(code))
	}
	return nil
}

func serverLabelsFor(made bool, t TunnelResult) map[string]string {
	if !made {
		return nil
	}
	return tunnelLabels(t)
}

// normalizeCloudflareFlags validates --cloudflare-hostname and derives the public URL from it.
func normalizeCloudflareFlags(f *provisionFlags) error {
	if f.cloudflareHostname == "" {
		return nil
	}
	if err := validateTunnelHostname(f.cloudflareHostname); err != nil {
		return err
	}
	want := "https://" + f.cloudflareHostname
	if f.publicURL != "" && strings.TrimRight(f.publicURL, "/") != want {
		return fmt.Errorf("--public-url %q conflicts with --cloudflare-hostname (which implies %s); drop --public-url", f.publicURL, want)
	}
	f.publicURL = want
	return nil
}

func printPairing(w io.Writer, code, publicURL string) {
	fmt.Fprintln(w, "\nPairing code (shown once, valid 24 hours after the server starts, works once):")
	fmt.Fprintf(w, "  %s\n", groupCode(code))
	if publicURL != "" {
		fmt.Fprintf(w, "  Open on phone: %s\n", PairLink(publicURL, code))
	} else {
		fmt.Fprintln(w, "  In the phone app: enter the agent address and this code.")
	}
	fmt.Fprintln(w)
}

// waitHealthy polls url until it answers 200.
func waitHealthy(ctx context.Context, c *http.Client, url string, every time.Duration, out io.Writer) error {
	if c == nil {
		c = http.DefaultClient
	}
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		if resp, err := c.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		fmt.Fprint(out, ".")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

func runDestroyHetzner(ctx context.Context, e provisionEnv, f *provisionFlags) error {
	confirm := func(s hetzner.Server) bool {
		if f.yes {
			return true
		}
		fmt.Fprintf(e.out, "This permanently deletes server %q (%s) and everything on it.\nType the server name to confirm: ", s.Name, s.IPv4())
		line, _ := bufio.NewReader(e.in).ReadString('\n')
		return strings.TrimSpace(line) == s.Name
	}
	// Read the tunnel labels, and get the Cloudflare credentials, before anything is deleted.
	var (
		tun    TunnelResult
		hasTun bool
		prov   TunnelProvider
		cfTok  string
	)
	if srv, err := e.client.GetServerByName(ctx, f.name); err == nil && srv != nil && srv.Managed() {
		if tun, hasTun = tunnelFromLabels(srv.Labels); hasTun {
			if e.tunnelFor == nil {
				return errors.New("this server has a Cloudflare Tunnel but no Cloudflare credentials are available")
			}
			var err error
			if prov, cfTok, err = e.tunnelFor(); err != nil {
				return fmt.Errorf("this server has a Cloudflare Tunnel (%s) that needs removing too: %w", tun.TunnelID, err)
			}
		}
	}
	if err := e.client.Destroy(ctx, f.name, confirm, e.pollEvery); err != nil {
		return err
	}
	fmt.Fprintf(e.out, "Deleted %q.\n", f.name)
	if hasTun {
		if err := rollbackTunnel(ctx, prov, tun, cfTok); err != nil {
			return fmt.Errorf("the server is deleted, but the Cloudflare Tunnel %s (%s) could not be removed: %w", tun.TunnelID, tun.Hostname, err)
		}
		fmt.Fprintf(e.out, "Removed the Cloudflare Tunnel and DNS record for %s.\n", tun.Hostname)
	}
	return nil
}

const pairingCodeLen = 16

// newPairingCode makes a first pairing code and its hash. The code stays on this machine; only
// the hash goes into the server's boot data. It uses the agent's alphabet and the 16-character
// length (80 bits) a seeded code may have: the hash sits in boot data for up to 24 hours.
func newPairingCode() (code, hash string, err error) {
	const alphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	out := make([]byte, pairingCodeLen)
	for i := range out {
		for {
			var b [1]byte
			if _, err := rand.Read(b[:]); err != nil {
				return "", "", err
			}
			if b[0] < 248 { // 31*8: no modulo bias
				out[i] = alphabet[int(b[0])%len(alphabet)]
				break
			}
		}
	}
	h := sha256.Sum256(out)
	return string(out), hex.EncodeToString(h[:]), nil
}

// groupCode shows a code in groups of four (dashes are ignored when it is entered).
func groupCode(code string) string {
	var parts []string
	for len(code) > 4 {
		parts, code = append(parts, code[:4]), code[4:]
	}
	return strings.Join(append(parts, code), "-")
}
