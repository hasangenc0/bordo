package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/term"
)

// Input helpers are package-level variables so tests can drive the prompt flow without a terminal.
var (
	// promptLine prints label and reads one line from standard input (echoed, as the user types it).
	promptLine = func(out io.Writer, label string) (string, error) {
		fmt.Fprint(out, label)
		return readLineUnbuffered(os.Stdin)
	}
	// promptHidden prints label and reads one line from the terminal without echoing it.
	promptHidden = func(out io.Writer, label string) (string, error) {
		fmt.Fprint(out, label)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(out)
		return string(b), err
	}
	// isInteractive reports whether prompts may be shown: standard input is a terminal.
	isInteractive = stdinIsTerminal
)

// readLineUnbuffered reads up to a newline one byte at a time, so nothing beyond the line is consumed
// (a terminal hands over one line per read anyway; this keeps a later hidden read exact).
func readLineUnbuffered(r io.Reader) (string, error) {
	var sb strings.Builder
	buf := make([]byte, 1)
	for {
		n, err := r.Read(buf)
		if n == 1 {
			if buf[0] == '\n' {
				break
			}
			sb.WriteByte(buf[0])
		}
		if err != nil {
			if err == io.EOF && sb.Len() > 0 {
				break
			}
			return "", err
		}
		if sb.Len() > 1<<16 {
			return "", errors.New("input too long")
		}
	}
	return strings.TrimRight(sb.String(), "\r"), nil
}

// Allow-lists the container entrypoint also applies (deploy/bordo/bordo-entrypoint.sh): catching a
// bad value here saves a crash loop later.
var (
	idRe      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	envSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
)

func validateInitCoordinates(project, env, clientID string) error {
	if project != "" && !idRe.MatchString(project) {
		return fmt.Errorf("the project id %q has characters that are not allowed (letters, digits, - and _ only)", project)
	}
	if env != "" && !envSlugRe.MatchString(env) {
		return fmt.Errorf("the environment %q must be a slug such as prod or dev", env)
	}
	if clientID != "" && !idRe.MatchString(clientID) {
		return fmt.Errorf("the client id %q has characters that are not allowed (letters, digits, - and _ only)", clientID)
	}
	return nil
}

func askRequired(out io.Writer, label string, check func(string) error) (string, error) {
	for tries := 0; tries < 3; tries++ {
		v, err := promptLine(out, label)
		if err != nil {
			return "", err
		}
		v = strings.TrimSpace(v)
		if v == "" {
			fmt.Fprintln(out, "  This is required.")
			continue
		}
		if check != nil {
			if err := check(v); err != nil {
				fmt.Fprintln(out, "  "+err.Error())
				continue
			}
		}
		return v, nil
	}
	return "", errors.New("no valid answer; giving up")
}

func askHiddenRequired(out io.Writer, label string) (string, error) {
	for tries := 0; tries < 3; tries++ {
		v, err := promptHidden(out, label)
		if err != nil {
			return "", err
		}
		if v = strings.TrimSpace(v); v != "" {
			return v, nil
		}
		fmt.Fprintln(out, "  This is required.")
	}
	return "", errors.New("no value entered; giving up")
}

// askYesNo asks a question; Enter picks def.
func askYesNo(out io.Writer, question string, def bool) (bool, error) {
	hint := "[Y/n]"
	if !def {
		hint = "[y/N]"
	}
	for tries := 0; tries < 3; tries++ {
		v, err := promptLine(out, question+" "+hint+" ")
		if err != nil {
			return false, err
		}
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "":
			return def, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
	}
	return false, nil
}

// promptInit fills in what 'secrets init' still lacks by asking, for a first-time setup on a
// terminal. It asks only for what is missing: values from flags or from an existing bordo.conf are
// never asked again, and nothing it reads is written anywhere (the seeding secret stays in memory;
// the runtime secret goes to the 0400 file through the normal init path).
func promptInit(o *initOpts, out io.Writer) error {
	_, storedProj, storedEnv, storedID := storedSettings(o.Dir)
	haveStoredSecret := fileExists(clientSecretPath(o.Dir))

	if o.ProjectID == "" && storedProj == "" {
		v, err := askRequired(out, "Infisical project ID (Project Settings in Infisical): ", func(s string) error {
			return validateInitCoordinates(s, "", "")
		})
		if err != nil {
			return err
		}
		o.ProjectID = v
	}
	if o.Environment == "" && storedEnv == "" {
		v, err := promptLine(out, "Environment slug [prod] (the Production environment's slug is usually prod, Development is dev): ")
		if err != nil {
			return err
		}
		v = strings.TrimSpace(v)
		if v == "" {
			v = "prod"
		}
		if err := validateInitCoordinates("", v, ""); err != nil {
			return err
		}
		o.Environment = v
	}

	seedGiven := o.ClientID != "" || o.SecretFile != "" || o.SeedSecret != ""
	if !seedGiven && !(storedID != "" && haveStoredSecret) {
		fmt.Fprintln(out, "\nSeeding identity: a machine identity that can WRITE to the project. It is used for this run only and is never stored.")
		id, err := askRequired(out, "  Client ID: ", func(s string) error { return validateInitCoordinates("", "", s) })
		if err != nil {
			return err
		}
		sec, err := askHiddenRequired(out, "  Client secret (hidden): ")
		if err != nil {
			return err
		}
		o.ClientID, o.SeedSecret = id, sec
	}

	runtimeGiven := o.RuntimeID != "" || o.RuntimeFile != "" || o.RuntimeSecret != ""
	firstTime := storedProj == "" || !haveStoredSecret
	if !runtimeGiven && firstTime {
		fmt.Fprintln(out, "\nRuntime identity: a READ-ONLY machine identity that stays on this server for the containers to use.")
		id, err := promptLine(out, "  Client ID (Enter to reuse the seeding identity: not recommended): ")
		if err != nil {
			return err
		}
		if id = strings.TrimSpace(id); id != "" {
			if err := validateInitCoordinates("", "", id); err != nil {
				return err
			}
			sec, err := askHiddenRequired(out, "  Client secret (hidden): ")
			if err != nil {
				return err
			}
			o.RuntimeID, o.RuntimeSecret = id, sec
		}
	}
	return nil
}

// ---- finishing a legacy migration ----

// legacyLeftovers lists what a legacy .env still holds after the secrets it knows were moved:
// blockers are secret-looking keys with a value that were NOT moved (for example BORDO_SECRET_KEY,
// the database encryption key), which would be lost if the file were deleted; other are plain
// settings the platform does not use any more.
func legacyLeftovers(path string) (blockers, other []string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	env, err := parseDotenv(f)
	if err != nil {
		return nil, nil, err
	}
	conf := map[string]bool{}
	for _, k := range importConfKeys {
		conf[k] = true
	}
	for k, v := range env {
		if v == "" || secretPaths[k] != "" || conf[k] {
			continue
		}
		if secretKeyRe.MatchString(k) {
			blockers = append(blockers, k)
		} else {
			other = append(other, k)
		}
	}
	sort.Strings(blockers)
	sort.Strings(other)
	return blockers, other, nil
}

// secureDelete overwrites a regular file with zero bytes of the same length and removes it. It
// refuses symlinks and anything that is not a regular file. Best effort: copy-on-write filesystems
// and backups may still hold the old bytes.
func secureDelete(path string) error {
	li, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !li.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file (symlink or special file): not deleting it", path)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil || !os.SameFile(li, fi) {
		f.Close()
		return fmt.Errorf("%s changed while being opened: not deleting it", path)
	}
	zeros := make([]byte, 32<<10)
	for left := fi.Size(); left > 0; {
		n := int64(len(zeros))
		if left < n {
			n = left
		}
		if _, err := f.Write(zeros[:n]); err != nil {
			f.Close()
			return err
		}
		left -= n
	}
	_ = f.Sync()
	if err := f.Close(); err != nil {
		return err
	}
	return os.Remove(path)
}

// finishLegacy runs after a successful 'init' that moved a legacy .env: it checks the new setup the
// way 'bordo secrets status' does, and only then offers to delete the old file.
func finishLegacy(ctx context.Context, o initOpts, stdin io.Reader, out io.Writer, interactive bool) error {
	file := o.FromEnv
	fmt.Fprintln(out, "\nChecking the new setup...")
	if err := runSecretsStatus(ctx, o.Dir, stdin, out); err != nil {
		fmt.Fprintf(out, "\nThe new setup did not pass the check, so %s was kept.\n", file)
		return fmt.Errorf("the migrated setup is not healthy: %w", err)
	}
	blockers, other, err := legacyLeftovers(file)
	if err != nil {
		return err
	}
	if len(blockers) > 0 {
		fmt.Fprintf(out, "\nNot offering to delete %s: it still holds %s, which is not stored in Infisical.\n"+
			"(BORDO_SECRET_KEY, for example, is the key to the control plane's database: losing it makes the stored GitHub token and settings unreadable.)\n"+
			"Keep the file, or move those values yourself first.\n", file, strings.Join(blockers, ", "))
		return nil
	}
	if len(other) > 0 {
		fmt.Fprintf(out, "\nNote: %s has settings the platform no longer uses and that were not moved: %s\n", file, strings.Join(other, ", "))
	}
	if !interactive {
		fmt.Fprintf(out, "\nWhen you are happy, remove the old file:  shred -u %s   (or rm)\n", file)
		return nil
	}
	yes, err := askYesNo(out, fmt.Sprintf("Delete the old %s now?", file), true)
	if err != nil {
		return err
	}
	if !yes {
		fmt.Fprintf(out, "Kept %s. Remove it once you are happy:  shred -u %s\n", file, file)
		return nil
	}
	if err := secureDelete(file); err != nil {
		fmt.Fprintf(out, "Could not delete %s: %v\nRemove it yourself:  shred -u %s\n", file, err, file)
		return nil
	}
	fmt.Fprintf(out, "Deleted %s (overwritten first; backups of it may still exist).\n", filepath.Base(file))
	return nil
}
