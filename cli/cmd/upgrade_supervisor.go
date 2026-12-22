package cmd

import (
	"fmt"
	"io"
	"strings"
)

const (
	supervisorProfile = "supervisor"
	supervisorToken   = "BORDO_SUPERVISOR_TOKEN"
)

// isBootServer reports whether dir belongs to a server made by 'bordo boot' (the phone setup):
// the local secrets store plus the pairing bootstrap that only 'bordo boot' writes. Classic and
// Infisical installs keep the supervisor opt-in, so they never match.
func isBootServer(conf map[string]string) bool {
	return conf[confBackend] == backendLocal && conf["BORDO_PAIR_BOOTSTRAP_HASH"] != ""
}

// enableSupervisorForBootServer adds the supervisor to a phone-made server that predates it, so
// 'bordo upgrade' is the only command it needs to get the Updates screen in the app. It touches
// nothing else: other profiles and settings stay, an existing supervisor token is kept, and
// anything that is not a boot server is left exactly as it was. It is idempotent.
func enableSupervisorForBootServer(dir string, out io.Writer) error {
	conf, err := readConf(confPath(dir))
	if err != nil || !isBootServer(conf) {
		return nil
	}
	if err := ensureSupervisorToken(dir); err != nil {
		return err
	}
	var profiles []string
	for _, p := range strings.Split(conf["COMPOSE_PROFILES"], ",") {
		if p = strings.TrimSpace(p); p != "" {
			profiles = append(profiles, p)
		}
	}
	if contains(profiles, supervisorProfile) {
		return nil
	}
	profiles = append(profiles, supervisorProfile)
	if err := mergeConf(confPath(dir), map[string]string{"COMPOSE_PROFILES": strings.Join(profiles, ",")}); err != nil {
		return err
	}
	fmt.Fprintln(out, "Turned on the update helper so the app can update this server.")
	return nil
}

// ensureSupervisorToken creates BORDO_SUPERVISOR_TOKEN in the local store when it is missing and
// leaves every other secret alone.
func ensureSupervisorToken(dir string) error {
	s, _, err := openLocal(dir, false)
	if err != nil {
		return err
	}
	folder := secretPaths[supervisorToken]
	if v, ok := s.Get(folder, supervisorToken); ok && v != "" {
		return nil
	}
	v, err := randomToken()
	if err != nil {
		return err
	}
	s.Set(folder, supervisorToken, v)
	if err := s.Save(); err != nil {
		return fmt.Errorf("writing the secrets store: %w", err)
	}
	return nil
}
