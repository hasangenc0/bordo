package release

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"sort"
)

// EnvSource supplies a project's environment variables for its deployments. The control plane backs
// it with the project's encrypted secrets, so a value an agent or a person stored once reaches every
// later release without being passed around by whoever deploys.
type EnvSource interface {
	Values(ctx context.Context, projectID string) (map[string]string, error)
}

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// loadEnv reads a project's env. A failure yields no env rather than failing the release: the app
// then starts without it and says so itself, which is easier to act on than a release that never applies.
func loadEnv(ctx context.Context, src EnvSource, projectID string) map[string]string {
	if src == nil {
		return nil
	}
	env, err := src.Values(ctx, projectID)
	if err != nil {
		return nil
	}
	return env
}

// envEntries returns the Secret's data entries (sorted, names that are not valid variable names left
// out) and a short digest of the whole set.
func envEntries(env map[string]string) ([]envEntry, string) {
	keys := make([]string, 0, len(env))
	for k := range env {
		if envNameRE.MatchString(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	h := sha256.New()
	out := make([]envEntry, 0, len(keys))
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write([]byte(env[k]))
		h.Write([]byte{0})
		out = append(out, envEntry{Key: k, Value: base64.StdEncoding.EncodeToString([]byte(env[k]))})
	}
	return out, hex.EncodeToString(h.Sum(nil))[:16]
}
