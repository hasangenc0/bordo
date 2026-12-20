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
	"os"
	"strings"
	"time"

	"github.com/hasangenc0/bordo/cli/internal/cloudinit"
	"github.com/hasangenc0/bordo/cli/internal/hetzner"
	"github.com/spf13/cobra"
)

// ProvisionCmd returns `bordo provision`: create a Bordo server at a cloud provider without ever
// logging in to it.
func ProvisionCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "provision",
		Short: "Create a ready-to-use Bordo server at a cloud provider",
		Long: `Creates a server, a firewall and a first-boot script that installs Docker and Bordo, so
you never SSH in. Today: Hetzner Cloud.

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
	secretsScript                     string
	cliVersion                        string
	publicURL                         string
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
server is reached through an outbound tunnel), and a cloud-init script that installs Docker and
the bordo CLI and starts the stack.

The API token is read from HCLOUD_TOKEN, or asked for with a hidden prompt. It is used only for
the API calls from this machine and is never written to disk, logged, or sent to the server.

Running it again with the same --name finds the existing server instead of making another.
--dry-run prints the first-boot script and changes nothing.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if f.dryRun {
				return runProvisionDryRun(cmd.OutOrStdout(), f)
			}
			token, err := hetznerToken(os.Getenv)
			if err != nil {
				return err
			}
			return runProvisionHetzner(cmd.Context(), provisionEnv{
				client: hetzner.New(token), out: cmd.OutOrStdout(), http: http.DefaultClient,
				pollEvery: 5 * time.Second, getenv: os.Getenv,
			}, f)
		},
	}
	addCommonFlags(cmd, f)
	cmd.Flags().StringVar(&f.location, "location", "fsn1", "Hetzner location (fsn1, nbg1, hel1, ash, hil, sin)")
	cmd.Flags().StringVar(&f.serverType, "type", "cx23", "Hetzner server type (needs 4 GB RAM and 40 GB disk or more)")
	cmd.Flags().StringVar(&f.image, "image", "ubuntu-24.04", "OS image")
	cmd.Flags().BoolVar(&f.allowSSH, "allow-ssh", false, "also allow inbound TCP 22 (default: nothing inbound)")
	cmd.Flags().StringSliceVar(&f.sshKeys, "ssh-key", nil, "name of an SSH key already in your Hetzner project (use with --allow-ssh)")
	cmd.Flags().BoolVar(&f.llmKeyFromEnv, "llm-key-from-env", false, "finish 'bordo setup' on the server with DEEPSEEK_API_KEY (it is stored in the server's boot data, readable from the instance metadata service)")
	cmd.Flags().StringVar(&f.secretsScript, "secrets-script", "", "file with a shell snippet to use instead of the default secrets step")
	cmd.Flags().StringVar(&f.cliVersion, "cli-version", "", "pin the bordo CLI release installed on the server (default: latest)")
	cmd.Flags().StringVar(&f.publicURL, "public-url", "", "address the phone will reach the agent at (e.g. https://agent.example.com); enables the health wait and the pairing link")
	cmd.Flags().DurationVar(&f.timeout, "timeout", 20*time.Minute, "how long to wait for the server")
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "print the first-boot script and exit without calling Hetzner")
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

func buildCloudInit(f *provisionFlags, getenv func(string) string, pairHash string) (string, error) {
	p := cloudinit.Params{Hostname: f.name, CLIVersion: f.cliVersion, PairBootstrapHash: pairHash}
	if f.llmKeyFromEnv {
		if p.DeepSeekKey = strings.TrimSpace(getenv("DEEPSEEK_API_KEY")); p.DeepSeekKey == "" {
			return "", errors.New("--llm-key-from-env needs DEEPSEEK_API_KEY to be set")
		}
	}
	if f.secretsScript != "" {
		b, err := os.ReadFile(f.secretsScript)
		if err != nil {
			return "", fmt.Errorf("reading --secrets-script: %w", err)
		}
		p.SecretsStep = string(b)
	}
	return cloudinit.Render(p)
}

func runProvisionDryRun(w io.Writer, f *provisionFlags) error {
	// A fixed placeholder hash: nothing real is generated, so a dry run leaks nothing.
	out, err := buildCloudInit(f, os.Getenv, strings.Repeat("0", 64))
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, out)
	return err
}

func runProvisionHetzner(ctx context.Context, e provisionEnv, f *provisionFlags) error {
	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()

	code, hash, err := newPairingCode()
	if err != nil {
		return err
	}
	userData, err := buildCloudInit(f, e.getenv, hash)
	if err != nil {
		return err
	}

	fmt.Fprintf(e.out, "Creating server %q (%s in %s)...\n", f.name, f.serverType, f.location)
	srv, created, err := e.client.Ensure(ctx, hetzner.Spec{
		Name: f.name, ServerType: f.serverType, Image: f.image, Location: f.location,
		AllowSSH: f.allowSSH, SSHKeys: f.sshKeys, UserData: userData,
	})
	if err != nil {
		return err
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
	return nil
}

func printPairing(w io.Writer, code, publicURL string) {
	fmt.Fprintln(w, "\nPairing code (shown once, valid 24 hours after the server starts, works once):")
	fmt.Fprintf(w, "  %s\n", code)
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
	if err := e.client.Destroy(ctx, f.name, confirm, e.pollEvery); err != nil {
		return err
	}
	fmt.Fprintf(e.out, "Deleted %q.\n", f.name)
	return nil
}

// newPairingCode makes a first pairing code and its hash. The code stays on this machine; only
// the hash goes into the server's boot data. It matches the agent's alphabet and length.
func newPairingCode() (code, hash string, err error) {
	const alphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	out := make([]byte, 8)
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
