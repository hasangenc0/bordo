package localvault

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
)

// Item is one environment variable a service reads from the store, as its varlock schema declares
// it. Reading the schema (already baked into each image) keeps the Infisical and local backends
// delivering exactly the same variables, with no second list to keep in sync.
type Item struct {
	Env      string // variable the process sees, e.g. BORDO_TOKEN
	Name     string // secret name in the store, e.g. BORDO_INTERNAL_TOKEN
	Folder   string // folder, e.g. /shared
	Optional bool   // allowMissing=true in the schema: absent is fine
}

var (
	itemLine = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)\s*=(.*)$`)
	itemCall = regexp.MustCompile(`infisical\(\s*"_default"\s*,\s*"([A-Z][A-Z0-9_]*)"\s*,\s*"(/[a-z]+)"([^)]*)\)`)
)

// ParseSchema extracts the items from a varlock schema. Comment lines and variables that do not
// come from the secret store (the internal bootstrap credential) are ignored.
func ParseSchema(text string) []Item {
	var items []Item
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := itemLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		c := itemCall.FindStringSubmatch(m[2])
		if c == nil {
			continue
		}
		items = append(items, Item{
			Env: m[1], Name: c[1], Folder: c[2],
			Optional: strings.Contains(c[3], "allowMissing=true"),
		})
	}
	return items
}

// Resolve returns the environment entries for items. A missing required secret is an error naming
// the secret, never its value.
func Resolve(s *Store, items []Item) (map[string]string, error) {
	env := map[string]string{}
	var missing []string
	for _, it := range items {
		v, ok := s.Get(it.Folder, it.Name)
		if !ok || v == "" {
			if !it.Optional {
				missing = append(missing, it.Folder+"/"+it.Name)
			}
			continue
		}
		env[it.Env] = v
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("required secret(s) missing from the store: %s (run 'bordo secrets init')", strings.Join(missing, ", "))
	}
	return env, nil
}

// Environ overlays resolved secrets on a base environment (KEY=VALUE entries). A secret replaces
// any inherited variable of the same name, so a stale value in the container config cannot win.
func Environ(base []string, secrets map[string]string) []string {
	out := make([]string, 0, len(base)+len(secrets))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := secrets[k]; !ok {
			out = append(out, kv)
		}
	}
	for k, v := range secrets {
		out = append(out, k+"="+v)
	}
	return out
}

// Exec is what the container entrypoint runs: open the store with the key file, resolve the
// service's secrets from its schema and replace this process with the service. Nothing is printed
// and nothing secret goes into argv.
func Exec(schemaPath, storePath, keyPath string, argv []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("no command given")
	}
	text, err := os.ReadFile(schemaPath)
	if err != nil {
		return fmt.Errorf("reading the schema: %w", err)
	}
	if _, err := os.Stat(storePath); err != nil {
		return fmt.Errorf("the secrets store is missing (%s): run 'bordo secrets init'", storePath)
	}
	key, err := ReadKey(keyPath)
	if err != nil {
		return fmt.Errorf("the master key file cannot be read (%s): %w", keyPath, err)
	}
	s, err := Open(storePath, key)
	if err != nil {
		return err
	}
	vals, err := Resolve(s, ParseSchema(string(text)))
	if err != nil {
		return err
	}
	bin, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	return syscall.Exec(bin, argv, Environ(os.Environ(), vals))
}
