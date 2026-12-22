package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/hasangenc0/bordo/cli/internal/boot"
	"github.com/spf13/cobra"
)

const (
	defaultBootConfig = "/etc/bordo/boot.json"
	defaultStateDir   = "/var/lib/bordo"
	provisionedMarker = "provisioned"

	// A bordod older than the llm_provider field insists on a DeepSeek key at setup. With Anthropic as
	// the provider the agent never uses it (ANTHROPIC_API_KEY wins), so setup also sends this inert
	// value; a current bordod recognises it, sees llm_provider, and stores no DeepSeek key at all.
	anthropicSetupPlaceholder = "unused-anthropic-is-the-provider"
)

// BootCmd is `bordo boot`, run once by the server's first-boot script: it turns the settings in
// boot.json into a running, configured stack. Hidden: it is part of the server boot contract
// (docs/internal/boot-contract.md), not something a person runs.
func BootCmd() *cobra.Command {
	var cfgPath string
	cmd := &cobra.Command{
		Use:    "boot",
		Short:  "Finish first boot of a server from /etc/bordo/boot.json (used by the first-boot script)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			env := defaultBootEnv(cmd.OutOrStdout())
			if err := runBoot(ctxOf(cmd), env, cfgPath); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "bordo boot: FAILED: %v\n", err)
				fmt.Fprintln(cmd.ErrOrStderr(), "bordo boot: safe to re-run: bordo boot --config "+cfgPath)
				return err
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&cfgPath, "config", defaultBootConfig, "boot configuration file (must not be readable by group or others)")
	return cmd
}

// bootEnv is everything runBoot does to the outside world, so tests can substitute fakes.
type bootEnv struct {
	log       io.Writer
	deployDir string // platform directory (bordo.conf, secrets/)
	stateDir  string // holds the "provisioned" marker

	initSecrets     func(dir string) error
	setSecret       func(dir, name, value string) error
	mergeConf       func(path string, kv map[string]string) error
	platformInstall func() error
	platformUp      func() error
	setup           func(ctx context.Context, o setupOpts) error

	// guardMetadata keeps containers away from the provider's metadata service; scrubTraces removes
	// cloud-init's copies of the boot data. Both are best effort (a failure is logged, never fatal),
	// and nil in tests that do not care.
	guardMetadata func() error
	scrubTraces   func(needles [][]byte) error
}

func defaultBootEnv(log io.Writer) bootEnv {
	return bootEnv{
		log:       log,
		deployDir: platformDir(),
		stateDir:  defaultStateDir,
		initSecrets: func(dir string) error {
			// The init output includes the console password, which must not reach the log.
			return runLocalInit(initOpts{Dir: dir}, io.Discard)
		},
		setSecret:       setLocalSecret,
		mergeConf:       mergeConf,
		platformInstall: func() error { return runPlatformInstall(false, true) },
		platformUp:      func() error { return runPlatformUp(false, true) },
		setup:           runSetup,
		guardMetadata:   func() error { return installMetadataGuard(defaultSystemdDir, systemctl) },
		scrubTraces: func(needles [][]byte) error {
			return scrubBootTraces(defaultTraceLocations(), needles)
		},
	}
}

// setLocalSecret stores one secret in the local store of dir.
func setLocalSecret(dir, name, value string) error {
	folder, err := secretPathFor(name, "")
	if err != nil {
		return err
	}
	s, _, err := openLocal(dir, false)
	if err != nil {
		return err
	}
	s.Set(folder, name, value)
	return s.Save()
}

// runBoot does the work of first boot. Every step can be repeated, so a failed run is fixed by
// running it again; the boot file is destroyed and the marker written only after the last step.
// Errors are scrubbed of every secret in the file.
func runBoot(ctx context.Context, e bootEnv, cfgPath string) (err error) {
	logf := func(format string, a ...any) { fmt.Fprintf(e.log, "bordo boot: "+format+"\n", a...) }
	marker := filepath.Join(e.stateDir, provisionedMarker)

	if fileExists(marker) {
		logf("already provisioned")
		if fileExists(cfgPath) {
			_ = shred(cfgPath) // a leftover copy of the secrets has no reason to stay
		}
		if e.scrubTraces != nil {
			_ = e.scrubTraces(nil) // cloud-init's copies; no secrets are known on this path
		}
		return nil
	}

	c, err := readBootConfig(cfgPath)
	if err != nil {
		return err
	}
	secrets := c.Secrets()
	step := ""
	defer func() {
		if err != nil {
			err = scrubbed(fmt.Errorf("%s: %w", step, err), secrets...)
		}
	}()

	step = "secrets"
	logf("initialising the local secrets store")
	if err = e.initSecrets(e.deployDir); err != nil {
		return err
	}
	// The supervisor is what lets the phone update the stack, so a phone-made server always has it.
	conf := map[string]string{"COMPOSE_PROFILES": "supervisor"}
	if c.TunnelToken != "" {
		logf("storing the Cloudflare Tunnel token")
		if err = e.setSecret(e.deployDir, "CLOUDFLARE_TUNNEL_TOKEN", c.TunnelToken); err != nil {
			return err
		}
		conf["COMPOSE_PROFILES"] = "cloudflare,supervisor"
	}
	if c.CloudflareAPIToken != "" {
		logf("storing the Cloudflare API token for the agent")
		if err = e.setSecret(e.deployDir, "CLOUDFLARE_API_TOKEN", c.CloudflareAPIToken); err != nil {
			return err
		}
	}
	if c.HCloudToken != "" {
		logf("storing the Hetzner token for the agent")
		if err = e.setSecret(e.deployDir, "HCLOUD_TOKEN", c.HCloudToken); err != nil {
			return err
		}
	}
	if c.LLMKey != "" && c.LLMProvider == boot.ProviderAnthropic {
		logf("storing the Anthropic key")
		if err = e.setSecret(e.deployDir, "ANTHROPIC_API_KEY", c.LLMKey); err != nil {
			return err
		}
	}
	if c.PairHash != "" {
		conf["BORDO_PAIR_BOOTSTRAP_HASH"] = c.PairHash
	}
	if c.Hostname != "" {
		// The agent needs its own public name to give new machines a control plane address.
		conf["BORDO_PUBLIC_HOSTNAME"] = c.Hostname
	}
	if len(conf) > 0 {
		step = "settings"
		if err = e.mergeConf(confPath(e.deployDir), conf); err != nil {
			return err
		}
	}

	if e.guardMetadata != nil {
		// Before any container exists, so nothing the agent runs can read the boot data from the
		// provider's metadata service.
		if gerr := e.guardMetadata(); gerr != nil {
			logf("warning: could not block containers from the metadata service: %v", gerr)
		}
	}

	step = "platform"
	logf("installing and starting the platform")
	if err = e.platformInstall(); err != nil {
		return err
	}
	if err = e.platformUp(); err != nil {
		return err
	}

	if c.LLMKey != "" {
		step = "setup"
		logf("finishing first-run setup (%s)", c.LLMProvider)
		so := setupOpts{server: "http://localhost:7401", skipGithub: true, deepSeekKey: c.LLMKey}
		if c.LLMProvider == boot.ProviderAnthropic {
			so.deepSeekKey = anthropicSetupPlaceholder
			so.llmProvider = boot.ProviderAnthropic
		}
		if c.Hostname != "" {
			so.baseURL = "https://" + c.Hostname
		}
		if err = e.setup(ctx, so); err != nil {
			return err
		}
	}

	step = "cleanup"
	raw, _ := os.ReadFile(cfgPath)
	if err = shred(cfgPath); err != nil {
		return fmt.Errorf("removing the boot configuration: %w", err)
	}
	if e.scrubTraces != nil {
		canon, _ := c.Marshal()
		if serr := e.scrubTraces(bootNeedles(secrets, raw, canon)); serr != nil {
			logf("warning: could not remove every copy of the boot data: %v", serr)
		}
	}
	if err = os.MkdirAll(e.stateDir, 0o755); err != nil {
		return err
	}
	if err = os.WriteFile(marker, nil, 0o644); err != nil {
		return err
	}
	logf("finished")
	return nil
}

// readBootConfig refuses a file that anyone but its owner can read: it holds secrets.
func readBootConfig(path string) (boot.Config, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return boot.Config{}, fmt.Errorf("reading the boot configuration: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return boot.Config{}, fmt.Errorf("%s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return boot.Config{}, fmt.Errorf("%s is readable by group or others (mode %04o); it holds secrets, chmod 600 it", path, fi.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return boot.Config{}, fmt.Errorf("reading the boot configuration: %w", err)
	}
	c, err := boot.Parse(b)
	if err != nil {
		return boot.Config{}, err
	}
	return c, nil
}

// shred overwrites a file with zeros, flushes, and removes it. (On a journaling or copy-on-write
// filesystem the overwrite is best effort; the point is that a plain read of the old path finds
// nothing and the content is not left in an ordinary file.)
func shred(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	fi, err := f.Stat()
	if err == nil {
		_, err = f.Write(make([]byte, fi.Size()))
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Remove(path)
}
