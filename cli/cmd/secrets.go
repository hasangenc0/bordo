package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/hasangenc0/bordo/cli/internal/config"
	"github.com/hasangenc0/bordo/cli/internal/infisical"
	"github.com/hasangenc0/bordo/cli/internal/localvault"
	"github.com/spf13/cobra"
)

// Where each secret lives in the Infisical project. This table is the contract between the CLI
// (which seeds the values) and the service schemas in deploy/bordo/schemas (which read them).
var secretPaths = map[string]string{
	"BORDO_INTERNAL_TOKEN":          "/shared",
	"BORDO_AGENT_TOKEN":             "/shared",
	"BORDO_CONSOLE_PASSWORD":        "/console",
	"BORDO_SUPERVISOR_TOKEN":        "/shared",
	"ANTHROPIC_API_KEY":             "/agent",
	"DEEPSEEK_API_KEY":              "/agent",
	"CLOUDFLARE_TUNNEL_TOKEN":       "/cloudflared",
	"CLOUDFLARE_API_TOKEN":          "/cloudflare",
	"HCLOUD_TOKEN":                  "/cloud",
	"BORDO_CF_ACCESS_CLIENT_ID":     "/access",
	"BORDO_CF_ACCESS_CLIENT_SECRET": "/access",
}

// secretFolders are created by 'secrets init', in order.
var secretFolders = []string{"/shared", "/console", "/agent", "/cloudflared", "/access", "/cloudflare", "/cloud"}

// requiredSecrets must exist for the platform to start.
var requiredSecrets = []string{"BORDO_INTERNAL_TOKEN", "BORDO_AGENT_TOKEN", "BORDO_CONSOLE_PASSWORD"}

// generatedOptional are secrets 'secrets init' creates when missing although the platform runs
// without them: the token the agent and the opt-in supervisor service share. They are never
// rotated by --rotate (restarting the supervisor with a new token is a deliberate act).
var generatedOptional = []string{"BORDO_SUPERVISOR_TOKEN"}

// Names of the non-secret settings 'secrets init' keeps in bordo.conf.
const (
	confSiteURL     = "INFISICAL_SITE_URL"
	confProjectID   = "INFISICAL_PROJECT_ID"
	confEnvironment = "INFISICAL_ENVIRONMENT"
	confClientID    = "INFISICAL_CLIENT_ID"
)

const (
	confFile       = "bordo.conf"
	clientSecFile  = "infisical_client_secret"
	runtimeFileEnv = "BORDO_RUNTIME_CLIENT_SECRET_FILE"
)

// SecretsCmd is the `bordo secrets` group: the Infisical-backed replacement for the old .env file.
func SecretsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secrets",
		Short: "Manage the platform's secrets (replaces the .env file)",
		Long: `Bordo keeps its secrets (service tokens, console password, model and Cloudflare keys) out of
plain files. SECRETS_BACKEND in <dir>/bordo.conf chooses where:

  local      (default for new installs) an AES-256-GCM encrypted file <dir>/secrets/vault.enc, opened
             with the master key <dir>/secrets/vault.key (mode 0400). No account, nothing to type.
  infisical  an Infisical project (for teams). Each container fetches only its own secrets at start.
             The one secret on this machine is the machine-identity client secret in
             <dir>/secrets/infisical_client_secret (mode 0400).

Everything else on disk (<dir>/bordo.conf) is non-secret.

  bordo secrets init       # one time: generate tokens, write bordo.conf (local needs no input)
  bordo secrets status     # check the required secrets exist (never prints values)
  bordo secrets set NAME   # store or replace a secret (value from stdin)
  bordo secrets import-env # move an old .env file into Infisical
  bordo secrets migrate    # copy Infisical secrets into the local store

With Infisical use two machine identities: one that can write (used by init, set and import-env)
and a read-only one for the running platform (--runtime-client-id).`,
	}
	cmd.AddCommand(secretsInitCmd(), secretsSetCmd(), secretsGetCmd(), secretsStatusCmd(), secretsImportEnvCmd(), secretsMigrateCmd())
	return cmd
}

// ---- bordo.conf and the client-secret file ----

var secretKeyRe = regexp.MustCompile(`(?i)(SECRET|TOKEN|PASSWORD|PASSWD|API_?KEY|PRIVATE)`)

// isSecretKey reports names that must never be written to bordo.conf.
func isSecretKey(name string) bool {
	if name == confBackend {
		return false // a choice of backend, not a secret, although the name contains SECRET
	}
	if _, ok := secretPaths[name]; ok {
		return true
	}
	return secretKeyRe.MatchString(name)
}

func confPath(dir string) string { return filepath.Join(dir, confFile) }

func clientSecretPath(dir string) string { return filepath.Join(dir, "secrets", clientSecFile) }

// readConf parses a KEY=VALUE file (comments and blank lines ignored).
func readConf(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out, nil
}

// readConfValue returns one value from bordo.conf, or "".
func readConfValue(path, key string) string {
	m, err := readConf(path)
	if err != nil {
		return ""
	}
	return m[key]
}

// mergeConf sets keys in bordo.conf, keeping every other line (comments, unknown keys, order). It
// refuses a key that names a secret: this file is not protected like the client-secret file.
func mergeConf(path string, updates map[string]string) error {
	for k, v := range updates {
		if isSecretKey(k) {
			return fmt.Errorf("refusing to write %s to %s: secrets belong in Infisical, not in a config file", k, confFile)
		}
		if strings.ContainsAny(k, "= \t\r\n") || strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("invalid setting %q", k)
		}
	}
	var lines []string
	if data, err := os.ReadFile(path); err == nil {
		lines = strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	} else if !os.IsNotExist(err) {
		return err
	} else {
		lines = []string{"# Bordo platform settings. Non-secret only: secrets live in the local encrypted store or Infisical (bordo secrets)."}
	}
	done := map[string]bool{}
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		k, _, ok := strings.Cut(t, "=")
		k = strings.TrimSpace(k)
		if v, has := updates[k]; ok && has {
			lines[i] = k + "=" + v
			done[k] = true
		}
	}
	keys := make([]string, 0, len(updates))
	for k := range updates {
		if !done[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		lines = append(lines, k+"="+updates[k])
	}
	return writeFileAtomic(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

// writeFileAtomic writes data to a temp file in the same directory, sets mode, and renames it over
// path, so a reader never sees a partial file and a read-only (0400) target can be replaced.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-")
	if err != nil {
		return err
	}
	name := tmp.Name()
	cleanup := func() { _ = os.Remove(name) }
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Chmod(name, mode); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(name, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

// writeClientSecret stores the identity's client secret: directory 0700, file 0400.
func writeClientSecret(dir, secret string) error {
	sdir := filepath.Join(dir, "secrets")
	if err := os.MkdirAll(sdir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(sdir, 0o700); err != nil {
		return err
	}
	return writeFileAtomic(clientSecretPath(dir), []byte(secret), 0o400)
}

// readSecretFrom reads a client secret from a file path, or from stdin when path is "-". Trailing
// whitespace is trimmed. *stdinUsed prevents reading stdin twice.
func readSecretFrom(path string, stdin io.Reader, stdinUsed *bool) (string, error) {
	var data []byte
	var err error
	if path == "-" {
		if *stdinUsed {
			return "", errors.New("standard input can only be used for one secret")
		}
		*stdinUsed = true
		data, err = io.ReadAll(io.LimitReader(stdin, 1<<16))
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return "", fmt.Errorf("reading client secret: %w", err)
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return "", errors.New("the client secret is empty")
	}
	return s, nil
}

// ---- sessions ----

// session is a logged-in Infisical connection for one project environment.
type session struct {
	c     *infisical.Client
	token string
	site  string
	proj  string
	env   string
}

func (s *session) scope(path string) infisical.Scope {
	return infisical.Scope{ProjectID: s.proj, Environment: s.env, Path: path}
}

// storedSettings reads the Infisical coordinates from <dir>/bordo.conf.
func storedSettings(dir string) (site, project, env, clientID string) {
	m, err := readConf(confPath(dir))
	if err != nil {
		return "", "", "", ""
	}
	return m[confSiteURL], m[confProjectID], m[confEnvironment], m[confClientID]
}

// openSession logs in with the identity stored in dir (bordo.conf + the client-secret file), or
// with an explicit one when clientID / secretFile are given (a writer identity for 'set').
func openSession(ctx context.Context, dir, clientID, secretFile string, stdin io.Reader) (*session, error) {
	site, project, env, storedID := storedSettings(dir)
	if project == "" {
		return nil, fmt.Errorf("%s has no %s: run 'bordo secrets init' first", confPath(dir), confProjectID)
	}
	if env == "" {
		env = "prod"
	}
	if clientID == "" {
		clientID = storedID
	}
	if clientID == "" {
		return nil, fmt.Errorf("no Infisical client id: run 'bordo secrets init' first, or pass --client-id")
	}
	var secret string
	var err error
	if secretFile != "" {
		used := false
		secret, err = readSecretFrom(secretFile, stdin, &used)
	} else {
		secret, err = readSecretFrom(clientSecretPath(dir), stdin, new(bool))
	}
	if err != nil {
		return nil, err
	}
	c := infisical.New(site)
	tok, err := c.Login(ctx, clientID, secret)
	if err != nil {
		return nil, err
	}
	return &session{c: c, token: tok, site: c.SiteURL, proj: project, env: env}, nil
}

// secretPathFor resolves the folder of a secret: the --path flag, else the contract table.
func secretPathFor(name, flag string) (string, error) {
	if flag != "" {
		if !strings.HasPrefix(flag, "/") {
			return "", fmt.Errorf("--path %q must start with /", flag)
		}
		return flag, nil
	}
	if p, ok := secretPaths[name]; ok {
		return p, nil
	}
	return "", fmt.Errorf("don't know where %s belongs: pass --path (for example --path /agent)", name)
}

func ctxOf(cmd *cobra.Command) context.Context {
	if c := cmd.Context(); c != nil {
		return c
	}
	return context.Background()
}

// addIdentityFlags adds the optional writer-identity override used by set and import-env.
func addIdentityFlags(cmd *cobra.Command, clientID, secretFile *string) {
	cmd.Flags().StringVar(clientID, "client-id", "", "client id of a machine identity that can write (default: the one in bordo.conf)")
	cmd.Flags().StringVar(secretFile, "client-secret-file", "", "file with that identity's client secret, or - for stdin (default: the stored runtime secret)")
}

// ---- init ----

type initOpts struct {
	Dir         string
	SiteURL     string
	ProjectID   string
	Environment string
	ClientID    string // seeding identity
	SecretFile  string
	RuntimeID   string
	RuntimeFile string
	// SeedSecret and RuntimeSecret hold secrets typed at a prompt. They stay in memory: used when no
	// file is given, never written anywhere except the runtime one to the 0400 client-secret file.
	SeedSecret    string
	RuntimeSecret string
	// FromEnv is a legacy .env whose values are moved into Infisical during this run.
	FromEnv       string
	Rotate        bool
	RotateConsole bool
}

func secretsInitCmd() *cobra.Command {
	var o initOpts
	var backendFlag string
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Set up secrets: generated tokens, bordo.conf and the local store (or the Infisical project)",
		Long: `Without any Infisical flag this uses the local backend: it creates the master key and the encrypted
store, generates BORDO_INTERNAL_TOKEN, BORDO_AGENT_TOKEN, BORDO_SUPERVISOR_TOKEN and
BORDO_CONSOLE_PASSWORD when they do not exist yet, and writes <dir>/bordo.conf. It asks nothing and
needs no account. Running it again keeps every existing value. --backend infisical (or any
Infisical flag, or an existing Infisical bordo.conf) selects the Infisical flow described below.

Infisical backend. Creates the folders (/shared /console /agent /cloudflared /access), generates BORDO_INTERNAL_TOKEN,
BORDO_AGENT_TOKEN and BORDO_CONSOLE_PASSWORD when they do not exist yet, writes <dir>/bordo.conf
(non-secret) and stores the runtime identity's client secret in <dir>/secrets/infisical_client_secret.

On a terminal it asks for what is missing: the Infisical project ID, the environment, the SEEDING
identity and the RUNTIME identity (secrets are typed hidden and kept in memory). Everything can also
be given as flags, which is what scripts do; nothing is ever asked when input is not a terminal.

Two identities are best. The SEEDING identity (--client-id, --client-secret-file) needs write access
to the project. It is used only for this run and is never written to disk. The RUNTIME identity
(--runtime-client-id, --runtime-client-secret-file or $` + runtimeFileEnv + `) should be read-only on
the project; its secret is what the containers use. Without a runtime identity the seeding one is
stored and used at runtime, which gives every container write access: not recommended.

Coming from an old setup with a plaintext .env? Run this once: it finds <dir>/.env (or take another
file with --from-env), keeps your existing tokens and console password instead of generating new
ones, moves the API keys and settings, checks the result like 'bordo secrets status' and then offers
to delete the .env. Afterwards run 'bordo upgrade' (or 'bordo platform up').

Client secrets are never taken from the command line: use a file, or - to read standard input.

--rotate generates new BORDO_INTERNAL_TOKEN and BORDO_AGENT_TOKEN (restart the platform after).
--rotate-console also replaces the console password.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if o.Dir == "" {
				o.Dir = platformDir()
			}
			if o.RuntimeFile == "" {
				o.RuntimeFile = os.Getenv(runtimeFileEnv)
			}
			interactive := isInteractive() && cmd.InOrStdin() == os.Stdin
			backend, err := initBackend(backendFlag, o)
			if err != nil {
				return err
			}
			if backend == backendLocal {
				return runLocalInitCmd(ctxOf(cmd), o, cmd.InOrStdin(), cmd.OutOrStdout(), interactive)
			}
			return runSecretsInitCmd(ctxOf(cmd), o, cmd.InOrStdin(), cmd.OutOrStdout(), interactive)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.Dir, "dir", "", "platform directory (default ~/.bordo/deploy)")
	f.StringVar(&backendFlag, "backend", "", "local (default for new installs) or infisical")
	f.StringVar(&o.SiteURL, "site-url", "", "Infisical URL (default "+infisical.DefaultSiteURL+"; EU or self-hosted: your own)")
	f.StringVar(&o.ProjectID, "project-id", "", "Infisical project id")
	f.StringVar(&o.Environment, "environment", "", "environment slug (default prod)")
	f.StringVar(&o.ClientID, "client-id", "", "client id of the SEEDING machine identity (write access)")
	f.StringVar(&o.SecretFile, "client-secret-file", "", "file with the seeding identity's client secret, or - for stdin")
	f.StringVar(&o.RuntimeID, "runtime-client-id", "", "client id of the read-only RUNTIME identity the containers use")
	f.StringVar(&o.RuntimeFile, "runtime-client-secret-file", "", "file with the runtime identity's client secret (not -); or $"+runtimeFileEnv)
	f.StringVar(&o.FromEnv, "from-env", "", "move this legacy .env into Infisical (default: <dir>/.env when it exists)")
	f.BoolVar(&o.Rotate, "rotate", false, "generate new internal and agent tokens")
	f.BoolVar(&o.RotateConsole, "rotate-console", false, "also generate a new console password (implies --rotate for it only)")
	return cmd
}

// runSecretsInitCmd is what the command does around runSecretsInit: find a legacy .env, ask for
// whatever is missing (only on a terminal), run the init, and finish a legacy migration.
func runSecretsInitCmd(ctx context.Context, o initOpts, stdin io.Reader, out io.Writer, interactive bool) error {
	if o.FromEnv == "" {
		if legacy := filepath.Join(o.Dir, ".env"); fileExists(legacy) {
			if !interactive {
				fmt.Fprintf(out, "Found %s from the old setup. To move its secrets into Infisical, run again with:  --from-env %s\n\n", legacy, legacy)
			} else {
				yes, err := askYesNo(out, fmt.Sprintf("Found %s from the old setup. Move its secrets into Infisical?", legacy), true)
				if err != nil {
					return err
				}
				if yes {
					o.FromEnv = legacy
				}
			}
		}
	}
	if interactive {
		if err := promptInit(&o, out); err != nil {
			return err
		}
	}
	if err := runSecretsInit(ctx, o, stdin, out); err != nil {
		return err
	}
	if o.FromEnv != "" {
		return finishLegacy(ctx, o, stdin, out, interactive)
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// legacyValues is what a legacy .env contributes to an init: secret values by name and the
// non-secret settings that move into bordo.conf.
type legacyValues struct {
	secrets map[string]string
	conf    map[string]string
}

// loadLegacy reads a legacy .env. The old agent fell back to the internal token when it had no
// token of its own, so that fallback is applied here, as in 'import-env'.
func loadLegacy(path string) (*legacyValues, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("reading the legacy file: %w", err)
	}
	defer f.Close()
	env, err := parseDotenv(f)
	if err != nil {
		return nil, err
	}
	if env["BORDO_AGENT_TOKEN"] == "" && env["BORDO_INTERNAL_TOKEN"] != "" {
		env["BORDO_AGENT_TOKEN"] = env["BORDO_INTERNAL_TOKEN"]
	}
	lv := &legacyValues{secrets: map[string]string{}, conf: map[string]string{}}
	for _, k := range importConfKeys {
		if v := env[k]; v != "" {
			lv.conf[k] = v
		}
	}
	for k, v := range env {
		if v != "" && secretPaths[k] != "" {
			lv.secrets[k] = v
		}
	}
	return lv, nil
}

// runSecretsInit does the work of 'bordo secrets init'.
func runSecretsInit(ctx context.Context, o initOpts, stdin io.Reader, out io.Writer) error {
	storedSite, storedProj, storedEnv, storedID := storedSettings(o.Dir)
	site := firstNonEmpty(o.SiteURL, storedSite, infisical.DefaultSiteURL)
	project := firstNonEmpty(o.ProjectID, storedProj)
	env := firstNonEmpty(o.Environment, storedEnv, "prod")
	if project == "" {
		return errors.New("--project-id is required (Infisical: Project Settings > Project ID)")
	}
	if err := validateInitCoordinates(project, env, firstNonEmpty(o.ClientID, storedID)); err != nil {
		return err
	}
	if err := validateInitCoordinates("", "", o.RuntimeID); err != nil {
		return err
	}
	if o.RuntimeFile == "-" {
		return errors.New("--runtime-client-secret-file cannot be - (standard input is for the seeding secret)")
	}
	runtimeSecretGiven := o.RuntimeFile != "" || o.RuntimeSecret != ""
	if (o.RuntimeID == "") != !runtimeSecretGiven {
		return errors.New("--runtime-client-id and --runtime-client-secret-file go together")
	}

	var legacy *legacyValues
	if o.FromEnv != "" {
		var err error
		if legacy, err = loadLegacy(o.FromEnv); err != nil {
			return err
		}
		fmt.Fprintf(out, "Moving the secrets of %s into Infisical (values are never printed).\n", o.FromEnv)
	}

	// The seeding identity: flags or a prompt, else whatever is already stored for this platform.
	seedID := firstNonEmpty(o.ClientID, storedID)
	if seedID == "" {
		return errors.New("--client-id is required (the machine identity that seeds the secrets)")
	}
	stdinUsed := false
	var seedSecret string
	var err error
	switch {
	case o.SecretFile != "":
		seedSecret, err = readSecretFrom(o.SecretFile, stdin, &stdinUsed)
	case o.SeedSecret != "":
		seedSecret = o.SeedSecret
	default:
		seedSecret, err = readSecretFrom(clientSecretPath(o.Dir), stdin, &stdinUsed)
		if err != nil {
			return errors.New("--client-secret-file is required (a file, or - for standard input)")
		}
	}
	if err != nil {
		return err
	}

	client := infisical.New(site)
	token, err := client.Login(ctx, seedID, seedSecret)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Logged in to Infisical (%s), project %s, environment %s.\n", client.SiteURL, project, env)

	for _, f := range secretFolders {
		if err := client.EnsureFolder(ctx, token, project, env, f); err != nil {
			return err
		}
	}
	legacyValue := func(name string) string {
		if legacy == nil {
			return ""
		}
		return legacy.secrets[name]
	}

	// Generate what is missing, or take it from the legacy file. Existing values are never
	// overwritten except by --rotate.
	values := map[string]string{}
	var createdConsole string
	for _, name := range requiredSecrets {
		scope := infisical.Scope{ProjectID: project, Environment: env, Path: secretPaths[name]}
		cur, found, err := client.Get(ctx, token, scope, name)
		if err != nil {
			return err
		}
		rotate := (o.Rotate && name != "BORDO_CONSOLE_PASSWORD") || (o.RotateConsole && name == "BORDO_CONSOLE_PASSWORD")
		if found && cur != "" && !rotate {
			values[name] = cur
			fmt.Fprintf(out, "  %-24s kept (already in %s)\n", name, scope.Path)
			continue
		}
		v, imported := legacyValue(name), false
		if v != "" && !rotate {
			imported = true
		} else if v, err = randomToken(); err != nil {
			return err
		}
		if _, err := client.Set(ctx, token, scope, name, v); err != nil {
			return err
		}
		values[name] = v
		switch {
		case imported:
			fmt.Fprintf(out, "  %-24s imported into %s (your existing value, unchanged)\n", name, scope.Path)
		case found && rotate:
			fmt.Fprintf(out, "  %-24s rotated\n", name)
		default:
			fmt.Fprintf(out, "  %-24s created in %s\n", name, scope.Path)
		}
		if name == "BORDO_CONSOLE_PASSWORD" && !imported {
			createdConsole = v
		}
	}

	// The remaining known secrets: the generated optional ones (created once, never rotated here) and
	// the ones only a legacy file can supply (model and Cloudflare keys).
	others := make([]string, 0, len(secretPaths))
	req := map[string]bool{}
	for _, n := range requiredSecrets {
		req[n] = true
	}
	for n := range secretPaths {
		if !req[n] {
			others = append(others, n)
		}
	}
	sort.Strings(others)
	generated := map[string]bool{}
	for _, n := range generatedOptional {
		generated[n] = true
	}
	for _, name := range others {
		lv := legacyValue(name)
		if lv == "" && !generated[name] {
			continue
		}
		scope := infisical.Scope{ProjectID: project, Environment: env, Path: secretPaths[name]}
		cur, found, err := client.Get(ctx, token, scope, name)
		if err != nil {
			return err
		}
		if found && cur != "" {
			fmt.Fprintf(out, "  %-24s kept (already in %s)\n", name, scope.Path)
			continue
		}
		if lv != "" {
			if _, err := client.Set(ctx, token, scope, name, lv); err != nil {
				return err
			}
			fmt.Fprintf(out, "  %-24s imported into %s\n", name, scope.Path)
			continue
		}
		v, err := randomToken()
		if err != nil {
			return err
		}
		if _, err := client.Set(ctx, token, scope, name, v); err != nil {
			return err
		}
		fmt.Fprintf(out, "  %-24s created in %s (optional: used by the 'supervisor' Compose profile)\n", name, scope.Path)
	}

	// The runtime identity: verify it before anything is written, so a typo leaves no half state.
	runtimeID, runtimeSecret := seedID, seedSecret
	if o.RuntimeID != "" {
		runtimeSecret = o.RuntimeSecret
		if runtimeSecret == "" {
			used := false
			runtimeSecret, err = readSecretFrom(o.RuntimeFile, stdin, &used)
			if err != nil {
				return err
			}
		}
		runtimeID = o.RuntimeID
		rtoken, err := client.Login(ctx, runtimeID, runtimeSecret)
		if err != nil {
			return fmt.Errorf("the runtime identity cannot log in: %w", err)
		}
		_, found, err := client.Get(ctx, rtoken, infisical.Scope{ProjectID: project, Environment: env, Path: "/shared"}, "BORDO_INTERNAL_TOKEN")
		if err != nil {
			return fmt.Errorf("the runtime identity cannot read /shared (give it read access to the project): %w", err)
		}
		if !found {
			return errors.New("the runtime identity logged in but cannot see /shared/BORDO_INTERNAL_TOKEN: check its project role and folder access")
		}
		fmt.Fprintln(out, "Runtime identity verified: it can log in and read /shared.")
	} else {
		fmt.Fprintln(out, "\nWarning: no runtime identity given, so the seeding identity (which can WRITE) is stored on this\n"+
			"machine and used by every container. Create a read-only machine identity and re-run with\n"+
			"--runtime-client-id and --runtime-client-secret-file to limit what a compromised container can do.")
	}

	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", o.Dir, err)
	}
	conf := map[string]string{confBackend: backendInfisical, confSiteURL: client.SiteURL, confProjectID: project, confEnvironment: env, confClientID: runtimeID}
	// Settings from the legacy file and the usual port defaults fill gaps only: a value already in
	// bordo.conf stays, and the INFISICAL_* keys above are never touched by them.
	existing, _ := readConf(confPath(o.Dir))
	var movedSettings []string
	if legacy != nil {
		for k, v := range legacy.conf {
			if existing[k] == "" {
				conf[k] = v
				movedSettings = append(movedSettings, k)
			}
		}
	}
	for k, v := range map[string]string{"BORDOD_PORT": "7401", "AGENT_PORT": "7402", "CONSOLE_PORT": "3000"} {
		if _, set := conf[k]; !set && existing[k] == "" {
			conf[k] = v
		}
	}
	if err := mergeConf(confPath(o.Dir), conf); err != nil {
		return err
	}
	if err := writeClientSecret(o.Dir, runtimeSecret); err != nil {
		return fmt.Errorf("writing the client secret: %w", err)
	}
	fmt.Fprintf(out, "\nWrote %s (no secrets) and %s (mode 0400).\n", confPath(o.Dir), clientSecretPath(o.Dir))
	if len(movedSettings) > 0 {
		sort.Strings(movedSettings)
		fmt.Fprintf(out, "Settings moved from the old file into bordo.conf: %s\n", strings.Join(movedSettings, ", "))
	}

	// 'bordo agent chat' authenticates to the agent with this token.
	if err := config.Set("agent_token", values["BORDO_AGENT_TOKEN"]); err != nil {
		fmt.Fprintf(out, "Warning: could not save the agent token to the CLI config: %v\n", err)
	}
	if createdConsole != "" {
		fmt.Fprintf(out, "\nWeb console login. Username: bordo   Password: %s\n(shown once; read it again with 'bordo platform password')\n", createdConsole)
	}
	if o.FromEnv != "" {
		fmt.Fprintln(out, "\nNext: bordo upgrade   (restarts the stack with the new setup)")
	} else {
		fmt.Fprintln(out, "\nNext: bordo platform install && bordo platform up")
	}
	return nil
}

// ---- set / get ----

func secretsSetCmd() *cobra.Command {
	var dir, path, fromFile, clientID, secretFile string
	cmd := &cobra.Command{
		Use:   "set NAME",
		Short: "Store or replace one secret (value from stdin or --from-file)",
		Long: `Stores NAME in the Infisical folder it belongs to (use --path for a name this tool does not know).
The value is read from standard input (pipe it in) or --from-file, never from the command line.
Needs an identity that can write: pass --client-id and --client-secret-file if the stored runtime
identity is read-only.

  printf '%s' "$KEY" | bordo secrets set ANTHROPIC_API_KEY --client-id ID --client-secret-file ./writer.secret`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if dir == "" {
				dir = platformDir()
			}
			return runSecretsSet(ctxOf(cmd), dir, args[0], path, fromFile, clientID, secretFile, cmd.InOrStdin(), cmd.OutOrStdout(), stdinIsTerminal())
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "", "platform directory (default ~/.bordo/deploy)")
	cmd.Flags().StringVar(&path, "path", "", "Infisical folder (default: from the secret's name)")
	cmd.Flags().StringVar(&fromFile, "from-file", "", "read the value from this file")
	addIdentityFlags(cmd, &clientID, &secretFile)
	return cmd
}

func stdinIsTerminal() bool { return isTerminal(os.Stdin) }

func runSecretsSet(ctx context.Context, dir, name, pathFlag, fromFile, clientID, secretFile string, stdin io.Reader, out io.Writer, stdinTTY bool) error {
	if backendOf(dir) == backendLocal {
		return runLocalSet(dir, name, pathFlag, fromFile, stdin, out, stdinTTY)
	}
	path, err := secretPathFor(name, pathFlag)
	if err != nil {
		return err
	}
	var value string
	if fromFile != "" {
		data, err := os.ReadFile(fromFile)
		if err != nil {
			return err
		}
		value = string(data)
	} else {
		if stdinTTY {
			return errors.New("pipe the value in so it is not echoed or kept in your shell history, e.g.  printf '%s' \"$VALUE\" | bordo secrets set " + name + "   (or use --from-file)")
		}
		data, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
		if err != nil {
			return err
		}
		value = string(data)
	}
	value = strings.TrimRight(value, "\r\n")
	if value == "" {
		return errors.New("the value is empty")
	}
	s, err := openSession(ctx, dir, clientID, secretFile, stdin)
	if err != nil {
		return err
	}
	if err := s.c.EnsureFolder(ctx, s.token, s.proj, s.env, path); err != nil {
		return writeHint(err)
	}
	created, err := s.c.Set(ctx, s.token, s.scope(path), name, value)
	if err != nil {
		return writeHint(err)
	}
	verb := "updated"
	if created {
		verb = "created"
	}
	fmt.Fprintf(out, "%s %s in %s. Restart the services that use it ('bordo platform restart').\n", verb, name, path)
	return nil
}

// writeHint adds a pointer when a write is refused, which usually means a read-only identity.
func writeHint(err error) error {
	var ae *infisical.APIError
	if errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403) {
		return fmt.Errorf("%w\n(this identity may be read-only: pass --client-id and --client-secret-file for one that can write)", err)
	}
	return err
}

func secretsGetCmd() *cobra.Command {
	var dir, path string
	cmd := &cobra.Command{
		Use:   "get NAME",
		Short: "Print one secret's value (for you, the operator)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if dir == "" {
				dir = platformDir()
			}
			if backendOf(dir) == backendLocal {
				return runLocalGet(dir, args[0], path, cmd.OutOrStdout())
			}
			p, err := secretPathFor(args[0], path)
			if err != nil {
				return err
			}
			s, err := openSession(ctxOf(cmd), dir, "", "", cmd.InOrStdin())
			if err != nil {
				return err
			}
			v, found, err := s.c.Get(ctxOf(cmd), s.token, s.scope(p), args[0])
			if err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("%s is not set in %s", args[0], p)
			}
			fmt.Fprintln(cmd.OutOrStdout(), v)
			return nil
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "", "platform directory (default ~/.bordo/deploy)")
	cmd.Flags().StringVar(&path, "path", "", "Infisical folder (default: from the secret's name)")
	return cmd
}

// ---- status ----

func secretsStatusCmd() *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Check the identity can log in and the required secrets exist (never prints values)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if dir == "" {
				dir = platformDir()
			}
			return runSecretsStatus(ctxOf(cmd), dir, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "", "platform directory (default ~/.bordo/deploy)")
	return cmd
}

func runSecretsStatus(ctx context.Context, dir string, stdin io.Reader, out io.Writer) error {
	if backendOf(dir) == backendLocal {
		return runLocalStatus(dir, out)
	}
	s, err := openSession(ctx, dir, "", "", stdin)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Logged in to %s (project %s, environment %s).\n", s.site, s.proj, s.env)
	have := map[string]map[string]bool{}
	for _, p := range secretFolders {
		names, err := s.c.Names(ctx, s.token, s.scope(p))
		if err != nil {
			return err
		}
		have[p] = map[string]bool{}
		for _, n := range names {
			have[p][n] = true
		}
	}
	missing := 0
	known := make([]string, 0, len(secretPaths))
	for n := range secretPaths {
		known = append(known, n)
	}
	sort.Strings(known)
	required := map[string]bool{}
	for _, n := range requiredSecrets {
		required[n] = true
	}
	for _, n := range known {
		present := have[secretPaths[n]][n]
		switch {
		case present:
			fmt.Fprintf(out, "  ok       %-30s %s\n", n, secretPaths[n])
		case required[n]:
			missing++
			fmt.Fprintf(out, "  MISSING  %-30s %s (required)\n", n, secretPaths[n])
		default:
			fmt.Fprintf(out, "  not set  %-30s %s (optional)\n", n, secretPaths[n])
		}
	}
	if missing > 0 {
		return fmt.Errorf("%d required secret(s) missing: run 'bordo secrets init'", missing)
	}
	return nil
}

// ---- import-env ----

// importConfKeys are the non-secret settings of an old .env that move into bordo.conf.
var importConfKeys = []string{
	"BIND_ADDR", "BORDOD_BIND", "AGENT_BIND", "CONSOLE_BIND", "BORDOD_PORT", "AGENT_PORT", "CONSOLE_PORT",
	"BORDO_DOMAIN", "BORDOD_IMAGE", "AGENT_IMAGE", "CONSOLE_IMAGE", "SANDBOX_IMAGE", "BORDO_GITHUB_CLIENT_ID",
	"BORDO_SANDBOX_ALLOW_CIDRS", "BORDO_ANTHROPIC_MODEL", "BORDO_SUBAGENT_MODEL", "BORDO_LLM_EFFORT", "BORDO_BASE_URL",
}

// parseDotenv reads KEY=VALUE lines: blank lines and # comments ignored, an optional "export "
// prefix, single or double quotes around the value, and a trailing " # comment" on unquoted values.
func parseDotenv(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" || strings.ContainsAny(k, " \t") {
			continue
		}
		v = strings.TrimSpace(v)
		switch {
		case len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"':
			v = strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\n`, "\n").Replace(v[1 : len(v)-1])
		case len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'':
			v = v[1 : len(v)-1]
		default:
			if i := strings.Index(v, " #"); i >= 0 {
				v = strings.TrimSpace(v[:i])
			}
		}
		out[k] = v
	}
	return out, sc.Err()
}

func secretsImportEnvCmd() *cobra.Command {
	var dir, clientID, secretFile string
	cmd := &cobra.Command{
		Use:   "import-env FILE",
		Short: "Move an old .env file into Infisical and bordo.conf (the file is not deleted)",
		Long: `Reads a legacy .env and pushes its secrets to Infisical (overwriting, so existing tokens keep
working), then merges its non-secret settings into bordo.conf. Only key NAMES are printed. Delete
the old file yourself afterwards (and shred it if it was ever backed up in clear).

If the old file has BORDO_INTERNAL_TOKEN but no BORDO_AGENT_TOKEN, the agent used the internal
token, so it is stored as BORDO_AGENT_TOKEN too and everything keeps working.

Needs an identity that can write (--client-id, --client-secret-file) when the stored runtime
identity is read-only. Run 'bordo secrets init' first.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if dir == "" {
				dir = platformDir()
			}
			return runSecretsImportEnv(ctxOf(cmd), dir, args[0], clientID, secretFile, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "", "platform directory (default ~/.bordo/deploy)")
	addIdentityFlags(cmd, &clientID, &secretFile)
	return cmd
}

func runSecretsImportEnv(ctx context.Context, dir, file, clientID, secretFile string, stdin io.Reader, out io.Writer) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	env, err := parseDotenv(f)
	if err != nil {
		return err
	}
	// The old agent fell back to the internal token when it had no token of its own.
	if env["BORDO_AGENT_TOKEN"] == "" && env["BORDO_INTERNAL_TOKEN"] != "" {
		env["BORDO_AGENT_TOKEN"] = env["BORDO_INTERNAL_TOKEN"]
	}
	s, err := openSession(ctx, dir, clientID, secretFile, stdin)
	if err != nil {
		return err
	}

	confSet := map[string]bool{}
	for _, k := range importConfKeys {
		confSet[k] = true
	}
	var imported, skipped, unknown, confImported []string
	updates := map[string]string{}
	names := make([]string, 0, len(env))
	for k := range env {
		names = append(names, k)
	}
	sort.Strings(names)
	folders := map[string]bool{}
	for _, name := range names {
		val := env[name]
		switch {
		case secretPaths[name] != "":
			if val == "" {
				skipped = append(skipped, name+" (empty)")
				continue
			}
			p := secretPaths[name]
			if !folders[p] {
				if err := s.c.EnsureFolder(ctx, s.token, s.proj, s.env, p); err != nil {
					return writeHint(err)
				}
				folders[p] = true
			}
			if _, err := s.c.Set(ctx, s.token, s.scope(p), name, val); err != nil {
				return writeHint(err)
			}
			imported = append(imported, name)
		case confSet[name]:
			if val == "" {
				skipped = append(skipped, name+" (empty)")
				continue
			}
			updates[name] = val
			confImported = append(confImported, name)
		default:
			unknown = append(unknown, name)
		}
	}
	if len(updates) > 0 {
		if err := mergeConf(confPath(dir), updates); err != nil {
			return err
		}
	}
	if tok := env["BORDO_AGENT_TOKEN"]; tok != "" {
		if err := config.Set("agent_token", tok); err != nil {
			fmt.Fprintf(out, "Warning: could not save the agent token to the CLI config: %v\n", err)
		}
	}
	report := func(label string, list []string) {
		if len(list) > 0 {
			fmt.Fprintf(out, "%-26s %s\n", label, strings.Join(list, ", "))
		}
	}
	report("Secrets imported:", imported)
	report("Settings -> bordo.conf:", confImported)
	report("Skipped:", skipped)
	report("Unknown (left alone):", unknown)
	fmt.Fprintf(out, "\n%s was not changed or deleted. Once the platform runs from Infisical, remove it.\n", file)
	return nil
}

// ---- helpers shared with platform.go ----

// requireConf checks that dir holds a bordo.conf and the bootstrap secret, with a message that says
// what to do. It also points at a legacy .env.
func requireConf(dir string) error {
	if backendOf(dir) == backendLocal && fileExists(confPath(dir)) {
		sp, kp := localvault.Paths(dir)
		if fileExists(sp) && fileExists(kp) {
			return nil
		}
		return fmt.Errorf("the local secrets store is incomplete in %s (needs %s and %s).\nRun 'bordo secrets init' (it keeps existing values), or restore the files from a backup.",
			dir, filepath.Join("secrets", localvault.StoreFile), filepath.Join("secrets", localvault.KeyFile))
	}
	_, errConf := os.Stat(confPath(dir))
	_, errSec := os.Stat(clientSecretPath(dir))
	if errConf == nil && errSec == nil {
		return nil
	}
	legacy := filepath.Join(dir, ".env")
	if _, err := os.Stat(legacy); err == nil {
		return fmt.Errorf("This stack still uses a .env (%s; missing %s).\n"+
			"Run 'bordo secrets init' once: it asks for your Infisical project and identities, moves the .env into Infisical and checks it.\n"+
			"Then run 'bordo upgrade' (or 'bordo platform up'). Details: docs/guides/secrets.md.", legacy, missingList(errConf, errSec))
	}
	return fmt.Errorf("secrets are not set up in %s (missing %s).\n"+
		"Run 'bordo secrets init' first (no account needed; Infisical is optional, see docs/guides/secrets.md), then 'bordo platform install' or 'bordo upgrade'.",
		dir, missingList(errConf, errSec))
}

func missingList(errConf, errSec error) string {
	var m []string
	if errConf != nil {
		m = append(m, confFile)
	}
	if errSec != nil {
		m = append(m, filepath.Join("secrets", clientSecFile))
	}
	return strings.Join(m, " and ")
}

// warnLegacyEnv tells the operator a plaintext .env is still lying around.
func warnLegacyEnv(out io.Writer, dir string) {
	if _, err := os.Stat(filepath.Join(dir, ".env")); err == nil {
		fmt.Fprintf(out, "Note: %s still exists. Compose no longer reads it; once 'bordo secrets status' is happy, delete it.\n", filepath.Join(dir, ".env"))
	}
}
