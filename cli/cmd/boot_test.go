package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hasangenc0/bordo/cli/internal/boot"
)

type bootRig struct {
	env      bootEnv
	cfgPath  string
	log      *bytes.Buffer
	calls    []string
	setups   []setupOpts
	failStep string // a step name whose fake fails once
}

func newBootRig(t *testing.T, c boot.Config) *bootRig {
	t.Helper()
	t.Setenv("HOME", t.TempDir()) // config.Set (agent token) and platformDir() use it
	dir := t.TempDir()
	r := &bootRig{log: &bytes.Buffer{}, cfgPath: filepath.Join(dir, "boot.json")}
	bj, err := c.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.cfgPath, bj, 0o600); err != nil {
		t.Fatal(err)
	}
	def := defaultBootEnv(r.log)
	r.env = bootEnv{
		log:         r.log,
		deployDir:   filepath.Join(dir, "deploy"),
		stateDir:    filepath.Join(dir, "state"),
		initSecrets: def.initSecrets, // the real local store, in a temp dir
		setSecret:   def.setSecret,
		mergeConf:   def.mergeConf,
	}
	step := func(name string, f func() error) func() error {
		return func() error {
			r.calls = append(r.calls, name)
			if r.failStep == name {
				r.failStep = ""
				return errors.New(name + " exploded")
			}
			if f != nil {
				return f()
			}
			return nil
		}
	}
	r.env.platformInstall = step("install", nil)
	r.env.platformUp = step("up", nil)
	r.env.setup = func(ctx context.Context, o setupOpts) error {
		r.setups = append(r.setups, o)
		return step("setup", nil)()
	}
	return r
}

func (r *bootRig) secret(t *testing.T, name string) (string, bool) {
	t.Helper()
	s, _, err := openLocal(r.env.deployDir, false)
	if err != nil {
		t.Fatal(err)
	}
	return s.Get(secretPaths[name], name)
}

func (r *bootRig) conf(t *testing.T) map[string]string {
	t.Helper()
	m, err := readConf(confPath(r.env.deployDir))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

var fullBoot = boot.Config{
	Hostname:           "agent.example.com",
	TunnelToken:        "tunnel-token-0123456789abcdef-SECRET1",
	PairHash:           strings.Repeat("ab", 32),
	LLMProvider:        "deepseek",
	LLMKey:             "sk-deepseek-SECRET2-0123456789",
	CloudflareAPIToken: "cf-api-token-SECRET3-0123456789",
	HCloudToken:        "hcloud-token-SECRET4-0123456789",
}

func TestBootHappyPath(t *testing.T) {
	r := newBootRig(t, fullBoot)
	if err := runBoot(context.Background(), r.env, r.cfgPath); err != nil {
		t.Fatal(err)
	}
	if v, _ := r.secret(t, "CLOUDFLARE_TUNNEL_TOKEN"); v != fullBoot.TunnelToken {
		t.Error("tunnel token not stored")
	}
	if v, _ := r.secret(t, "HCLOUD_TOKEN"); v != fullBoot.HCloudToken {
		t.Errorf("HCLOUD_TOKEN not stored: %q", v)
	}
	if v, _ := r.secret(t, "CLOUDFLARE_API_TOKEN"); v != fullBoot.CloudflareAPIToken {
		t.Error("cloudflare api token not stored")
	}
	if _, ok := r.secret(t, "ANTHROPIC_API_KEY"); ok {
		t.Error("deepseek provider must not store an Anthropic key")
	}
	c := r.conf(t)
	if c["COMPOSE_PROFILES"] != "cloudflare,supervisor" || c["BORDO_PAIR_BOOTSTRAP_HASH"] != fullBoot.PairHash || c["SECRETS_BACKEND"] != "local" {
		t.Errorf("conf: %v", c)
	}
	if c["BORDO_PUBLIC_HOSTNAME"] != "agent.example.com" {
		t.Errorf("BORDO_PUBLIC_HOSTNAME not written: %v", c)
	}
	if got := strings.Join(r.calls, ","); got != "install,up,setup" {
		t.Errorf("calls %s", got)
	}
	if len(r.setups) != 1 || r.setups[0].deepSeekKey != fullBoot.LLMKey || !r.setups[0].skipGithub || r.setups[0].baseURL != "https://agent.example.com" {
		t.Errorf("setup opts %+v", r.setups)
	}
	if _, err := os.Stat(r.cfgPath); !os.IsNotExist(err) {
		t.Error("boot.json not removed")
	}
	if !fileExists(filepath.Join(r.env.stateDir, "provisioned")) {
		t.Error("marker missing")
	}
	// Nothing secret in the log, and bordo.conf stays free of secrets.
	raw, _ := os.ReadFile(confPath(r.env.deployDir))
	for _, s := range fullBoot.Secrets() {
		if strings.Contains(r.log.String(), s) || strings.Contains(string(raw), s) {
			t.Errorf("secret leaked into log or bordo.conf")
		}
	}
	if strings.Contains(r.log.String(), "Password") {
		t.Error("console password reached the log")
	}
}

func TestBootAnthropic(t *testing.T) {
	c := fullBoot
	c.LLMProvider, c.LLMKey = "anthropic", "sk-ant-api03-SECRET4-0123456789"
	r := newBootRig(t, c)
	if err := runBoot(context.Background(), r.env, r.cfgPath); err != nil {
		t.Fatal(err)
	}
	if v, _ := r.secret(t, "ANTHROPIC_API_KEY"); v != c.LLMKey {
		t.Error("anthropic key not stored")
	}
	if len(r.setups) != 1 || r.setups[0].deepSeekKey != anthropicSetupPlaceholder || r.setups[0].llmProvider != "anthropic" {
		t.Errorf("setup opts %+v", r.setups)
	}
}

func TestBootOptionalFieldsAbsent(t *testing.T) {
	r := newBootRig(t, boot.Config{})
	if err := runBoot(context.Background(), r.env, r.cfgPath); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"CLOUDFLARE_TUNNEL_TOKEN", "CLOUDFLARE_API_TOKEN", "ANTHROPIC_API_KEY"} {
		if v, ok := r.secret(t, n); ok && v != "" {
			t.Errorf("%s set without being asked", n)
		}
	}
	c := r.conf(t)
	if c["COMPOSE_PROFILES"] != "supervisor" {
		t.Errorf("COMPOSE_PROFILES = %q, want only the supervisor without a tunnel", c["COMPOSE_PROFILES"])
	}
	if _, ok := c["BORDO_PAIR_BOOTSTRAP_HASH"]; ok {
		t.Error("pair hash written without one")
	}
	if _, ok := c["BORDO_PUBLIC_HOSTNAME"]; ok {
		t.Error("public hostname written without one")
	}
	if len(r.setups) != 0 {
		t.Error("setup ran without an LLM key")
	}
	if got := strings.Join(r.calls, ","); got != "install,up" {
		t.Errorf("calls %s", got)
	}
	if !fileExists(filepath.Join(r.env.stateDir, "provisioned")) {
		t.Error("marker missing")
	}
}

func TestBootRerunAfterPartialFailure(t *testing.T) {
	r := newBootRig(t, fullBoot)
	r.failStep = "up"
	err := runBoot(context.Background(), r.env, r.cfgPath)
	if err == nil || !strings.Contains(err.Error(), "platform") {
		t.Fatalf("want a platform failure, got %v", err)
	}
	for _, s := range fullBoot.Secrets() {
		if strings.Contains(err.Error(), s) {
			t.Fatal("error leaks a secret")
		}
	}
	if _, serr := os.Stat(r.cfgPath); serr != nil {
		t.Fatal("boot.json must stay after a failed run, so a re-run works")
	}
	if fileExists(filepath.Join(r.env.stateDir, "provisioned")) {
		t.Fatal("marker written after a failure")
	}
	tokenBefore, _ := r.secret(t, "BORDO_AGENT_TOKEN")

	r.calls = nil
	if err := runBoot(context.Background(), r.env, r.cfgPath); err != nil {
		t.Fatalf("re-run: %v", err)
	}
	if got := strings.Join(r.calls, ","); got != "install,up,setup" {
		t.Errorf("re-run calls %s", got)
	}
	if after, _ := r.secret(t, "BORDO_AGENT_TOKEN"); after != tokenBefore {
		t.Error("re-run rotated the agent token")
	}
	if _, serr := os.Stat(r.cfgPath); !os.IsNotExist(serr) {
		t.Error("boot.json not removed after the successful re-run")
	}

	// A third run is a no-op.
	r.calls = nil
	if err := runBoot(context.Background(), r.env, r.cfgPath); err != nil || len(r.calls) != 0 {
		t.Fatalf("third run: %v %v", err, r.calls)
	}
}

func TestBootSetupFailureScrubbed(t *testing.T) {
	r := newBootRig(t, fullBoot)
	r.env.setup = func(ctx context.Context, o setupOpts) error {
		return errors.New("server said no to key " + o.deepSeekKey)
	}
	err := runBoot(context.Background(), r.env, r.cfgPath)
	if err == nil || strings.Contains(err.Error(), fullBoot.LLMKey) || !strings.Contains(err.Error(), "<redacted>") {
		t.Fatalf("error not scrubbed: %v", err)
	}
}

func TestBootRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		mode os.FileMode
		body string
		want string
	}{
		"group readable": {0o640, `{"version":1}`, "readable by group or others"},
		"world readable": {0o644, `{"version":1}`, "readable by group or others"},
		"bad version":    {0o600, `{"version":2}`, "unsupported version"},
		"no version":     {0o600, `{}`, "unsupported version"},
		"not json":       {0o600, `nope`, "not valid JSON"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newBootRig(t, boot.Config{})
			if err := os.WriteFile(r.cfgPath, []byte(tc.body), tc.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(r.cfgPath, tc.mode); err != nil {
				t.Fatal(err)
			}
			err := runBoot(context.Background(), r.env, r.cfgPath)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if len(r.calls) != 0 || fileExists(confPath(r.env.deployDir)) {
				t.Error("something ran before the file was accepted")
			}
		})
	}
}

func TestBootAlreadyProvisionedRemovesLeftover(t *testing.T) {
	r := newBootRig(t, fullBoot)
	if err := os.MkdirAll(r.env.stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.env.stateDir, "provisioned"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runBoot(context.Background(), r.env, r.cfgPath); err != nil || len(r.calls) != 0 {
		t.Fatalf("%v %v", err, r.calls)
	}
	if _, err := os.Stat(r.cfgPath); !os.IsNotExist(err) {
		t.Error("leftover boot.json kept")
	}
}

func TestShredOverwritesThenRemoves(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("topsecret"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Keep a second handle to see what was written before the unlink.
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := shred(p); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 9)
	if _, err := f.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, make([]byte, 9)) {
		t.Fatalf("content not overwritten: %q", buf)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("file still there")
	}
	if err := shred(p); err != nil {
		t.Fatalf("shredding a missing file: %v", err)
	}
}
