package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hasangenc0/bordo/cli/internal/config"
	"github.com/hasangenc0/bordo/cli/internal/localvault"
	"github.com/spf13/cobra"
)

// localBackendConf is what bordo.conf holds for the local backend: which backend, and where Compose
// finds the store and its key. The vault files default to /dev/null in the Compose file, so an install
// that uses Infisical needs no extra files; here the real paths are switched on and the (then unused)
// Infisical credential file is pointed at /dev/null, so 'docker compose up' needs nothing it lacks.
func localBackendConf() map[string]string {
	return map[string]string{
		confBackend:                       backendLocal,
		"BORDO_VAULT_FILE":                "./secrets/vault.enc",
		"BORDO_VAULT_KEY_FILE":            "./secrets/vault.key",
		"BORDO_INFISICAL_CREDENTIAL_FILE": "/dev/null",
	}
}

// The secrets backend is chosen in bordo.conf. 'local' needs no account: an encrypted file on this
// host. 'infisical' keeps the team setup working unchanged.
const (
	confBackend      = "SECRETS_BACKEND"
	backendLocal     = "local"
	backendInfisical = "infisical"
)

// backendOf resolves which backend a deploy directory uses. An explicit SECRETS_BACKEND wins. An
// install that predates the setting but has Infisical coordinates keeps Infisical (so an upgrade
// never moves anyone's secrets), and everything else, a new install, is local.
func backendOf(dir string) string {
	m, err := readConf(confPath(dir))
	if err != nil {
		return backendLocal
	}
	switch m[confBackend] {
	case backendLocal, backendInfisical:
		return m[confBackend]
	}
	if m[confProjectID] != "" {
		return backendInfisical
	}
	return backendLocal
}

// initBackend picks the backend for 'secrets init': --backend, else Infisical when any Infisical
// flag was given, else whatever the directory already uses.
func initBackend(flag string, o initOpts) (string, error) {
	switch flag {
	case backendLocal, backendInfisical:
		return flag, nil
	case "":
	default:
		return "", fmt.Errorf("--backend must be %s or %s", backendLocal, backendInfisical)
	}
	if o.ProjectID != "" || o.SiteURL != "" || o.ClientID != "" || o.SecretFile != "" || o.RuntimeID != "" || o.RuntimeFile != "" {
		return backendInfisical, nil
	}
	return backendOf(o.Dir), nil
}

// openLocal opens the store of dir with its key file. With create it makes the key on first use,
// but never when a store already exists without its key: a new key would orphan those secrets.
func openLocal(dir string, create bool) (*localvault.Store, bool, error) {
	sp, kp := localvault.Paths(dir)
	created := false
	key, err := localvault.ReadKey(kp)
	switch {
	case err == nil:
	case os.IsNotExist(err) && create:
		if fileExists(sp) {
			return nil, false, fmt.Errorf("%w (%s): restore it from a backup, or remove %s to start over", localvault.ErrNoKey, kp, sp)
		}
		if key, err = localvault.GenerateKey(); err != nil {
			return nil, false, err
		}
		if err = localvault.WriteKey(kp, key); err != nil {
			return nil, false, err
		}
		created = true
	case os.IsNotExist(err):
		return nil, false, fmt.Errorf("no local secrets store in %s: run 'bordo secrets init'", dir)
	default:
		return nil, false, err
	}
	s, err := localvault.Open(sp, key)
	return s, created, err
}

// runLocalInit is 'bordo secrets init' for the local backend: nothing is asked. It generates the
// tokens and console password, keeps whatever already exists (except with --rotate), and writes
// bordo.conf.
func runLocalInit(o initOpts, out io.Writer) error {
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", o.Dir, err)
	}
	var legacy *legacyValues
	if o.FromEnv != "" {
		var err error
		if legacy, err = loadLegacy(o.FromEnv); err != nil {
			return err
		}
		fmt.Fprintf(out, "Moving the secrets of %s into the local store (values are never printed).\n", o.FromEnv)
	}
	s, newKey, err := openLocal(o.Dir, true)
	if err != nil {
		return err
	}
	if newKey {
		fmt.Fprintf(out, "Created the master key %s (mode 0400). Back it up: without it the store cannot be read.\n", filepath.Join("secrets", localvault.KeyFile))
	}
	legacyValue := func(name string) string {
		if legacy == nil {
			return ""
		}
		return legacy.secrets[name]
	}

	var createdConsole string
	values := map[string]string{}
	wanted := append(append([]string{}, requiredSecrets...), generatedOptional...)
	for n := range secretPaths {
		if legacyValue(n) != "" && !contains(wanted, n) {
			wanted = append(wanted, n)
		}
	}
	for i, name := range wanted {
		folder := secretPaths[name]
		cur, found := s.Get(folder, name)
		rotate := (o.Rotate && name != "BORDO_CONSOLE_PASSWORD" && i < len(requiredSecrets)) || (o.RotateConsole && name == "BORDO_CONSOLE_PASSWORD")
		if found && cur != "" && !rotate {
			values[name] = cur
			fmt.Fprintf(out, "  %-24s kept (already in %s)\n", name, folder)
			continue
		}
		v, imported := legacyValue(name), false
		if v != "" && !rotate {
			imported = true
		} else if v, err = randomToken(); err != nil {
			return err
		}
		s.Set(folder, name, v)
		values[name] = v
		switch {
		case imported:
			fmt.Fprintf(out, "  %-24s imported into %s (your existing value, unchanged)\n", name, folder)
		case found && rotate:
			fmt.Fprintf(out, "  %-24s rotated\n", name)
		default:
			fmt.Fprintf(out, "  %-24s created in %s\n", name, folder)
		}
		if name == "BORDO_CONSOLE_PASSWORD" && !imported {
			createdConsole = v
		}
	}
	if err := s.Save(); err != nil {
		return fmt.Errorf("writing the secrets store: %w", err)
	}

	conf := localBackendConf()
	existing, _ := readConf(confPath(o.Dir))
	var moved []string
	if legacy != nil {
		for k, v := range legacy.conf {
			if existing[k] == "" {
				conf[k] = v
				moved = append(moved, k)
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
	sp, _ := localvault.Paths(o.Dir)
	fmt.Fprintf(out, "\nWrote %s (no secrets) and the encrypted store %s (mode 0600). No account needed.\n", confPath(o.Dir), sp)
	if len(moved) > 0 {
		sort.Strings(moved)
		fmt.Fprintf(out, "Settings moved from the old file into bordo.conf: %s\n", strings.Join(moved, ", "))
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

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// runLocalInitCmd wraps runLocalInit like runSecretsInitCmd wraps the Infisical one: it offers to
// move a legacy .env and finishes that migration with a status check.
func runLocalInitCmd(ctx context.Context, o initOpts, stdin io.Reader, out io.Writer, interactive bool) error {
	if o.FromEnv == "" {
		if legacy := filepath.Join(o.Dir, ".env"); fileExists(legacy) {
			if !interactive {
				fmt.Fprintf(out, "Found %s from the old setup. To move its secrets into the local store, run again with:  --from-env %s\n\n", legacy, legacy)
			} else if yes, err := askYesNo(out, fmt.Sprintf("Found %s from the old setup. Move its secrets into the local store?", legacy), true); err != nil {
				return err
			} else if yes {
				o.FromEnv = legacy
			}
		}
	}
	if err := runLocalInit(o, out); err != nil {
		return err
	}
	if o.FromEnv != "" {
		return finishLegacy(ctx, o, stdin, out, interactive)
	}
	return nil
}

func runLocalSet(dir, name, pathFlag, fromFile string, stdin io.Reader, out io.Writer, stdinTTY bool) error {
	folder, err := secretPathFor(name, pathFlag)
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
	s, _, err := openLocal(dir, false)
	if err != nil {
		return err
	}
	_, existed := s.Get(folder, name)
	s.Set(folder, name, value)
	if err := s.Save(); err != nil {
		return err
	}
	verb := "created"
	if existed {
		verb = "updated"
	}
	fmt.Fprintf(out, "%s %s in %s. Restart the services that use it ('bordo platform restart').\n", verb, name, folder)
	return nil
}

func runLocalGet(dir, name, pathFlag string, out io.Writer) error {
	folder, err := secretPathFor(name, pathFlag)
	if err != nil {
		return err
	}
	s, _, err := openLocal(dir, false)
	if err != nil {
		return err
	}
	v, ok := s.Get(folder, name)
	if !ok {
		return fmt.Errorf("%s is not set in %s", name, folder)
	}
	fmt.Fprintln(out, v)
	return nil
}

// runLocalStatus lists which known secrets exist. Like the Infisical status it prints names, never
// values.
func runLocalStatus(dir string, out io.Writer) error {
	s, _, err := openLocal(dir, false)
	if err != nil {
		return err
	}
	sp, _ := localvault.Paths(dir)
	fmt.Fprintf(out, "Local secrets store %s opened (backend: local).\n", sp)
	missing := 0
	known := make([]string, 0, len(secretPaths))
	for n := range secretPaths {
		known = append(known, n)
	}
	sort.Strings(known)
	for _, n := range known {
		folder := secretPaths[n]
		v, present := s.Get(folder, n)
		present = present && v != ""
		switch {
		case present:
			fmt.Fprintf(out, "  ok       %-30s %s\n", n, folder)
		case contains(requiredSecrets, n):
			missing++
			fmt.Fprintf(out, "  MISSING  %-30s %s (required)\n", n, folder)
		default:
			fmt.Fprintf(out, "  not set  %-30s %s (optional)\n", n, folder)
		}
	}
	if missing > 0 {
		return fmt.Errorf("%d required secret(s) missing: run 'bordo secrets init'", missing)
	}
	return nil
}

// ---- migrate ----

func secretsMigrateCmd() *cobra.Command {
	var dir string
	var activate bool
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Copy the secrets from Infisical into the local encrypted store",
		Long: `Reads every secret this tool knows about from the Infisical project in bordo.conf and writes it to
the local store (creating the master key if needed). Existing local values are kept. Nothing is
deleted from Infisical and no value is printed.

By default the platform keeps using Infisical: check with 'bordo secrets status', then pass
--activate (or set SECRETS_BACKEND=local in bordo.conf) to switch. The Infisical settings stay in
bordo.conf, so switching back is one line.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if dir == "" {
				dir = platformDir()
			}
			return runSecretsMigrate(ctxOf(cmd), dir, activate, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "", "platform directory (default ~/.bordo/deploy)")
	cmd.Flags().BoolVar(&activate, "activate", false, "also set SECRETS_BACKEND=local in bordo.conf")
	return cmd
}

func runSecretsMigrate(ctx context.Context, dir string, activate bool, stdin io.Reader, out io.Writer) error {
	// Read from Infisical regardless of the current backend setting, using the stored identity.
	s, err := openSession(ctx, dir, "", "", stdin)
	if err != nil {
		return fmt.Errorf("cannot read from Infisical: %w", err)
	}
	local, newKey, err := openLocal(dir, true)
	if err != nil {
		return err
	}
	if newKey {
		fmt.Fprintf(out, "Created the master key %s (mode 0400). Back it up.\n", filepath.Join("secrets", localvault.KeyFile))
	}
	names := make([]string, 0, len(secretPaths))
	for n := range secretPaths {
		names = append(names, n)
	}
	sort.Strings(names)
	var copied, kept, absent []string
	for _, n := range names {
		folder := secretPaths[n]
		v, found, err := s.c.Get(ctx, s.token, s.scope(folder), n)
		if err != nil {
			return err
		}
		if !found || v == "" {
			absent = append(absent, n)
			continue
		}
		if cur, ok := local.Get(folder, n); ok && cur != "" {
			kept = append(kept, n)
			continue
		}
		local.Set(folder, n, v)
		copied = append(copied, n)
	}
	if err := local.Save(); err != nil {
		return err
	}
	report := func(label string, list []string) {
		if len(list) > 0 {
			fmt.Fprintf(out, "%-22s %s\n", label, strings.Join(list, ", "))
		}
	}
	report("Copied:", copied)
	report("Kept (already local):", kept)
	report("Not in Infisical:", absent)
	if activate {
		if err := mergeConf(confPath(dir), localBackendConf()); err != nil {
			return err
		}
		fmt.Fprintln(out, "\nSECRETS_BACKEND=local is set. Restart the platform ('bordo upgrade') so containers read the local store.")
	} else {
		fmt.Fprintln(out, "\nThe platform still uses Infisical. When ready: bordo secrets migrate --activate, then 'bordo upgrade'.")
	}
	return nil
}
