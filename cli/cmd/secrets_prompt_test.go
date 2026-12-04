package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const legacyEnv = "BORDO_INTERNAL_TOKEN=oldinternal0123456789abcdef0123456789abcdef0123456789abcdef01\n" +
	"BORDO_CONSOLE_PASSWORD=old-console-password-123\n" +
	"ANTHROPIC_API_KEY=sk-ant-oldkey-value\n" +
	"CLOUDFLARE_TUNNEL_TOKEN=cf-tunnel-token-value\n" +
	"BORDO_CF_ACCESS_CLIENT_ID=cfid\nBORDO_CF_ACCESS_CLIENT_SECRET=cfsecret-value\n" +
	"BORDOD_PORT=7500\nBIND_ADDR=100.64.0.5\nBORDO_ANTHROPIC_MODEL=claude-opus-5-5\n" +
	"BORDO_SECRET_KEY=dbkey-must-not-move\nWHATEVER=1\n"

const oldInternal = "oldinternal0123456789abcdef0123456789abcdef0123456789abcdef01"

func TestInitFromEnvKeepsTheOldValues(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFake(t)
	dir := filepath.Join(t.TempDir(), "deploy")
	envFile := writeTemp(t, t.TempDir(), "old.env", legacyEnv)
	o := initOptsFor(t, f, dir)
	o.FromEnv = envFile
	var out bytes.Buffer
	if err := runSecretsInit(context.Background(), o, strings.NewReader(""), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	want := map[[2]string]string{
		{"/shared", "BORDO_INTERNAL_TOKEN"}:          oldInternal,
		{"/shared", "BORDO_AGENT_TOKEN"}:             oldInternal, // the old agent used the internal token
		{"/console", "BORDO_CONSOLE_PASSWORD"}:       "old-console-password-123",
		{"/agent", "ANTHROPIC_API_KEY"}:              "sk-ant-oldkey-value",
		{"/cloudflared", "CLOUDFLARE_TUNNEL_TOKEN"}:  "cf-tunnel-token-value",
		{"/access", "BORDO_CF_ACCESS_CLIENT_ID"}:     "cfid",
		{"/access", "BORDO_CF_ACCESS_CLIENT_SECRET"}: "cfsecret-value",
	}
	for k, v := range want {
		if got, ok := f.get(k[0], k[1]); !ok || got != v {
			t.Errorf("%s%s = %q (found %v), want %q", k[0], k[1], got, ok, v)
		}
	}
	if v, ok := f.get("/shared", "BORDO_SUPERVISOR_TOKEN"); !ok || len(v) != 64 {
		t.Errorf("the supervisor token is generated when the old file has none: %q %v", v, ok)
	}
	if _, ok := f.get("/agent", "DEEPSEEK_API_KEY"); ok {
		t.Error("a key the old file does not have was invented")
	}
	o2 := out.String()
	if strings.Contains(o2, "Password:") || strings.Contains(o2, "shown once") {
		t.Errorf("an imported console password must not be presented as new:\n%s", o2)
	}
	if !strings.Contains(o2, "imported") || !strings.Contains(o2, "bordo upgrade") {
		t.Errorf("report lacks 'imported' or the upgrade hint:\n%s", o2)
	}
	for _, leak := range []string{oldInternal, "old-console-password-123", "sk-ant-oldkey-value", "cf-tunnel-token-value", "cfsecret-value", "dbkey-must-not-move", seedSecret} {
		if strings.Contains(o2, leak) {
			t.Errorf("output leaks %q", leak)
		}
	}
	// Settings land in bordo.conf; no secret and no unknown key ever does.
	conf, _ := readConf(confPath(dir))
	if conf["BORDOD_PORT"] != "7500" || conf["BIND_ADDR"] != "100.64.0.5" || conf["BORDO_ANTHROPIC_MODEL"] != "claude-opus-5-5" {
		t.Errorf("settings not moved: %v", conf)
	}
	if conf[confProjectID] != projID || conf[confClientID] != seedID || conf["AGENT_PORT"] != "7402" {
		t.Errorf("INFISICAL_* or the port defaults wrong: %v", conf)
	}
	raw, _ := os.ReadFile(confPath(dir))
	for _, s := range []string{"oldinternal", "sk-ant", "cf-tunnel", "cfsecret", "old-console", "dbkey", "BORDO_SECRET_KEY", "WHATEVER"} {
		if strings.Contains(string(raw), s) {
			t.Errorf("bordo.conf contains %q", s)
		}
	}
	if _, err := os.Stat(envFile); err != nil {
		t.Error("init itself must not delete the old file")
	}
}

func TestInitFromEnvNeverOverwritesWhatInfisicalAlreadyHas(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFake(t)
	f.put("/shared", "BORDO_INTERNAL_TOKEN", "already-in-infisical-token")
	f.put("/agent", "ANTHROPIC_API_KEY", "sk-ant-already-there")
	dir := filepath.Join(t.TempDir(), "deploy")
	// bordo.conf already has a port: the old file must not clobber it, nor the INFISICAL_* keys.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(confPath(dir), []byte("# mine\nBORDOD_PORT=7777\nCUSTOM_KEY=keepme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := initOptsFor(t, f, dir)
	o.FromEnv = writeTemp(t, t.TempDir(), "old.env", legacyEnv)
	var out bytes.Buffer
	if err := runSecretsInit(context.Background(), o, strings.NewReader(""), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if v, _ := f.get("/shared", "BORDO_INTERNAL_TOKEN"); v != "already-in-infisical-token" {
		t.Errorf("an existing value was overwritten: %q", v)
	}
	if v, _ := f.get("/agent", "ANTHROPIC_API_KEY"); v != "sk-ant-already-there" {
		t.Errorf("an existing optional value was overwritten: %q", v)
	}
	if v, _ := f.get("/shared", "BORDO_AGENT_TOKEN"); v != "already-in-infisical-token" && v != oldInternal {
		// the agent token was missing: it comes from the old file (which fell back to ITS internal token)
		t.Errorf("agent token = %q", v)
	}
	conf, _ := readConf(confPath(dir))
	if conf["BORDOD_PORT"] != "7777" || conf["CUSTOM_KEY"] != "keepme" || conf[confProjectID] != projID {
		t.Errorf("bordo.conf clobbered: %v", conf)
	}
	if !strings.Contains(out.String(), "kept (already in /shared)") {
		t.Errorf("report should say the value was kept:\n%s", out.String())
	}
}

func TestInitValidatesCoordinatesLikeTheEntrypoint(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFake(t)
	for name, mut := range map[string]func(*initOpts){
		"project with a slash": func(o *initOpts) { o.ProjectID = "a/b" },
		"environment caps":     func(o *initOpts) { o.Environment = "Prod" },
		"client id with space": func(o *initOpts) { o.ClientID = "bad id" },
	} {
		o := initOptsFor(t, f, filepath.Join(t.TempDir(), "deploy"))
		mut(&o)
		if err := runSecretsInit(context.Background(), o, strings.NewReader(""), io.Discard); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// ---- prompts ----

type scripted struct {
	answers []string // consumed in order, by both line and hidden prompts
	asked   []string // every label shown
	hidden  []string // labels of the hidden prompts
}

func (s *scripted) install(t *testing.T) {
	t.Helper()
	oldLine, oldHidden, oldInter := promptLine, promptHidden, isInteractive
	next := func(label string) string {
		s.asked = append(s.asked, label)
		if len(s.answers) == 0 {
			t.Fatalf("unexpected prompt %q", label)
		}
		a := s.answers[0]
		s.answers = s.answers[1:]
		return a
	}
	promptLine = func(_ io.Writer, label string) (string, error) { return next(label), nil }
	promptHidden = func(_ io.Writer, label string) (string, error) {
		s.hidden = append(s.hidden, label)
		return next(label), nil
	}
	isInteractive = func() bool { return true }
	t.Cleanup(func() { promptLine, promptHidden, isInteractive = oldLine, oldHidden, oldInter })
}

func forbidPrompts(t *testing.T) {
	t.Helper()
	oldLine, oldHidden := promptLine, promptHidden
	promptLine = func(_ io.Writer, label string) (string, error) {
		t.Fatalf("prompted %q although input is not a terminal", label)
		return "", nil
	}
	promptHidden = promptLine
	t.Cleanup(func() { promptLine, promptHidden = oldLine, oldHidden })
}

func TestPromptFlowFillsEverythingAndWritesNoSeedingSecret(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	f := newFake(t)
	dir := filepath.Join(t.TempDir(), "deploy")
	sc := &scripted{answers: []string{
		projID,     // project id
		"",         // environment: Enter = prod
		seedID,     // seeding client id
		seedSecret, // seeding secret (hidden)
		rtID,       // runtime client id
		rtSecret,   // runtime secret (hidden)
	}}
	sc.install(t)
	o := initOpts{Dir: dir, SiteURL: f.srv.URL}
	var out bytes.Buffer
	if err := runSecretsInitCmd(context.Background(), o, strings.NewReader(""), &out, true); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if len(sc.answers) != 0 {
		t.Errorf("unused answers: %v", sc.answers)
	}
	if len(sc.hidden) != 2 || !strings.Contains(sc.hidden[0], "secret") || !strings.Contains(sc.hidden[1], "secret") {
		t.Errorf("both client secrets must be asked hidden: %v", sc.hidden)
	}
	conf, _ := readConf(confPath(dir))
	if conf[confProjectID] != projID || conf[confEnvironment] != "prod" || conf[confClientID] != rtID {
		t.Errorf("bordo.conf: %v", conf)
	}
	st, err := os.Stat(clientSecretPath(dir))
	if err != nil || st.Mode().Perm() != 0o400 {
		t.Fatalf("secret file: %v %v", st, err)
	}
	if b, _ := os.ReadFile(clientSecretPath(dir)); string(b) != rtSecret {
		t.Errorf("stored secret is not the runtime one")
	}
	// Nothing of the seeding identity, and no secret of any kind besides the runtime file, on disk.
	for _, root := range []string{dir, home} {
		for p, content := range allFiles(t, root) {
			if strings.Contains(content, seedSecret) || strings.Contains(content, seedID) {
				t.Errorf("seeding identity written to %s", p)
			}
			if p != clientSecretPath(dir) && strings.Contains(content, rtSecret) {
				t.Errorf("runtime secret written to %s", p)
			}
		}
	}
	if strings.Contains(out.String(), seedSecret) || strings.Contains(out.String(), rtSecret) {
		t.Error("output echoes a client secret")
	}
	if !strings.Contains(out.String(), "Runtime identity verified") {
		t.Errorf("runtime identity not verified:\n%s", out.String())
	}
}

func TestPromptEnterOnRuntimeIdentityReusesTheSeedingOneWithTheWarning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFake(t)
	dir := filepath.Join(t.TempDir(), "deploy")
	sc := &scripted{answers: []string{projID, "dev", seedID, seedSecret, ""}}
	sc.install(t)
	var out bytes.Buffer
	if err := runSecretsInitCmd(context.Background(), initOpts{Dir: dir, SiteURL: f.srv.URL}, strings.NewReader(""), &out, true); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	conf, _ := readConf(confPath(dir))
	if conf[confEnvironment] != "dev" || conf[confClientID] != seedID {
		t.Errorf("%v", conf)
	}
	if !strings.Contains(out.String(), "no runtime identity") {
		t.Errorf("the not-recommended warning is missing:\n%s", out.String())
	}
}

func TestPromptAsksOnlyForWhatIsMissing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFake(t)
	dir := filepath.Join(t.TempDir(), "deploy")
	sc := &scripted{answers: []string{rtID, rtSecret}} // only the runtime identity
	sc.install(t)
	o := initOptsFor(t, f, dir) // project, environment and the seeding identity come from flags
	if err := runSecretsInitCmd(context.Background(), o, strings.NewReader(""), io.Discard, true); err != nil {
		t.Fatal(err)
	}
	if len(sc.asked) != 2 {
		t.Errorf("asked too much: %q", sc.asked)
	}
}

func TestNothingIsAskedWhenInputIsNotATerminal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFake(t)
	dir := filepath.Join(t.TempDir(), "deploy")
	forbidPrompts(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := writeTemp(t, dir, ".env", legacyEnv)
	var out bytes.Buffer
	// Everything given by flags; a legacy .env is there but not chosen: only a hint is printed.
	if err := runSecretsInitCmd(context.Background(), initOptsFor(t, f, dir), strings.NewReader(""), &out, false); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "--from-env "+legacy) {
		t.Errorf("no hint with the exact flag:\n%s", out.String())
	}
	if v, _ := f.get("/shared", "BORDO_INTERNAL_TOKEN"); v == oldInternal {
		t.Error("the legacy file was used without being asked for")
	}
	if !strings.Contains(out.String(), "Password:") {
		t.Error("without migration a new console password is generated and shown")
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Error("the file must not be touched")
	}
	// Missing values stay plain errors, never prompts.
	err := runSecretsInitCmd(context.Background(), initOpts{Dir: filepath.Join(t.TempDir(), "x"), SiteURL: f.srv.URL}, strings.NewReader(""), io.Discard, false)
	if err == nil || !strings.Contains(err.Error(), "--project-id") {
		t.Fatalf("%v", err)
	}
}

func TestLegacyDetectionOnATerminalAsksAndMigrates(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFake(t)
	dir := filepath.Join(t.TempDir(), "deploy")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := writeTemp(t, dir, ".env", legacyEnv)
	// yes to the move, then the flags supply the rest, then yes to deleting.
	sc := &scripted{answers: []string{"", rtID, rtSecret, ""}}
	sc.install(t)
	o := initOptsFor(t, f, dir)
	var out bytes.Buffer
	if err := runSecretsInitCmd(context.Background(), o, strings.NewReader(""), &out, true); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(sc.asked[0], "Found "+legacy) {
		t.Errorf("first question: %q", sc.asked[0])
	}
	if v, _ := f.get("/shared", "BORDO_INTERNAL_TOKEN"); v != oldInternal {
		t.Errorf("tokens not kept: %q", v)
	}
	// BORDO_SECRET_KEY is still in the file: it must not be offered for deletion.
	if _, err := os.Stat(legacy); err != nil {
		t.Errorf("the old file was deleted although it still holds the database key")
	}
	if !strings.Contains(out.String(), "BORDO_SECRET_KEY") || !strings.Contains(out.String(), "Not offering to delete") {
		t.Errorf("no explanation for keeping the file:\n%s", out.String())
	}
}

// ---- finishing: status, then delete ----

func legacyIn(t *testing.T, dir, content string) string {
	t.Helper()
	return writeTemp(t, dir, ".env", content)
}

func TestFinishLegacyDeletesOnYesAndOverwritesFirst(t *testing.T) {
	_, dir := seeded(t)
	file := legacyIn(t, dir, "BORDO_INTERNAL_TOKEN=abc\nANTHROPIC_API_KEY=sk-ant-x\n")
	// A second hard link sees the same bytes: it shows the file was zeroed before it was removed.
	link := filepath.Join(dir, "old.env.link")
	if err := os.Link(file, link); err != nil {
		t.Skipf("hard links unsupported: %v", err)
	}
	size := int64(len("BORDO_INTERNAL_TOKEN=abc\nANTHROPIC_API_KEY=sk-ant-x\n"))
	sc := &scripted{answers: []string{"y"}}
	sc.install(t)
	var out bytes.Buffer
	if err := finishLegacy(context.Background(), initOpts{Dir: dir, FromEnv: file}, strings.NewReader(""), &out, true); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Error("the file was not removed")
	}
	b, _ := os.ReadFile(link)
	if int64(len(b)) != size || strings.Trim(string(b), "\x00") != "" {
		t.Errorf("not zero-overwritten in place: %q", b)
	}
	if !strings.Contains(sc.asked[0], "Delete the old") {
		t.Errorf("question: %q", sc.asked[0])
	}
}

func TestFinishLegacyKeepsTheFileOnNoOrOffATerminal(t *testing.T) {
	_, dir := seeded(t)
	file := legacyIn(t, dir, "BORDO_INTERNAL_TOKEN=abc\n")
	sc := &scripted{answers: []string{"n"}}
	sc.install(t)
	if err := finishLegacy(context.Background(), initOpts{Dir: dir, FromEnv: file}, strings.NewReader(""), io.Discard, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Error("deleted although the answer was no")
	}
	forbidPrompts(t)
	var out bytes.Buffer
	if err := finishLegacy(context.Background(), initOpts{Dir: dir, FromEnv: file}, strings.NewReader(""), &out, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil || !strings.Contains(out.String(), "shred -u "+file) {
		t.Errorf("off a terminal the file stays and the command is printed:\n%s", out.String())
	}
}

func TestFinishLegacyDoesNotOfferWhenTheStatusCheckFails(t *testing.T) {
	_, dir := seeded(t)
	file := legacyIn(t, dir, "BORDO_INTERNAL_TOKEN=abc\n")
	// Break the stored identity: the check must fail and the file must stay, with no question asked.
	if err := writeClientSecret(dir, "wrong-secret-value"); err != nil {
		t.Fatal(err)
	}
	forbidPrompts(t)
	var out bytes.Buffer
	err := finishLegacy(context.Background(), initOpts{Dir: dir, FromEnv: file}, strings.NewReader(""), &out, true)
	if err == nil || !strings.Contains(err.Error(), "not healthy") {
		t.Fatalf("%v", err)
	}
	if _, serr := os.Stat(file); serr != nil {
		t.Error("the file must be kept")
	}
	if !strings.Contains(out.String(), "was kept") {
		t.Errorf("the operator is not told:\n%s", out.String())
	}
}

func TestFinishLegacyRefusesToDeleteAFileHoldingTheDatabaseKey(t *testing.T) {
	_, dir := seeded(t)
	file := legacyIn(t, dir, "BORDO_INTERNAL_TOKEN=abc\nBORDO_SECRET_KEY=dbkey\n")
	forbidPrompts(t) // not even asked
	var out bytes.Buffer
	if err := finishLegacy(context.Background(), initOpts{Dir: dir, FromEnv: file}, strings.NewReader(""), &out, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Error("the file with BORDO_SECRET_KEY was deleted")
	}
	if !strings.Contains(out.String(), "BORDO_SECRET_KEY") {
		t.Errorf("no explanation:\n%s", out.String())
	}
}

func TestSecureDeleteRefusesSymlinksAndNonRegularFiles(t *testing.T) {
	d := t.TempDir()
	target := filepath.Join(d, "target.txt")
	if err := os.WriteFile(target, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(d, "link.env")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unsupported")
	}
	if err := secureDelete(link); err == nil {
		t.Fatal("deleted through a symlink")
	}
	if b, _ := os.ReadFile(target); string(b) != "precious" {
		t.Errorf("the symlink target was modified: %q", b)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Error("the symlink itself was removed")
	}
	if err := secureDelete(d); err == nil {
		t.Error("a directory was accepted")
	}
	if err := secureDelete(filepath.Join(d, "missing")); err == nil {
		t.Error("a missing file was accepted")
	}
}

func TestRequireConfMessagesGuideTheMigration(t *testing.T) {
	dir := t.TempDir()
	err := requireConf(dir)
	if err == nil || !strings.Contains(err.Error(), "bordo secrets init") || strings.Contains(err.Error(), ".env into") {
		t.Fatalf("%v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("X=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = requireConf(dir)
	for _, want := range []string{"This stack still uses a .env", "bordo secrets init", "asks for your Infisical project and identities", "moves the .env into Infisical and checks it", "bordo upgrade"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("message lacks %q: %v", want, err)
		}
	}
}
