package cmd

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// First boot leaves copies of the boot data behind that `bordo boot` did not create: cloud-init
// keeps the user data it was given under /var/lib/cloud and may echo pieces into its logs. Once
// the server is provisioned none of that is needed, so boot removes what it can and says plainly
// what it cannot (the provider's metadata service, see docs/guides/security.md).

const (
	metadataIP        = "169.254.169.254"
	metadataGuardUnit = "bordo-metadata-guard.service"
	defaultSystemdDir = "/etc/systemd/system"
)

// traceLocations are the places boot data can linger. Tests point them at a temp directory.
type traceLocations struct {
	cloudDir string   // /var/lib/cloud
	runDir   string   // /run/cloud-init
	logs     []string // files that may echo boot data, redacted in place
}

func defaultTraceLocations() traceLocations {
	return traceLocations{
		cloudDir: "/var/lib/cloud",
		runDir:   "/run/cloud-init",
		logs: []string{
			"/var/log/cloud-init.log",
			"/var/log/cloud-init-output.log",
			"/var/log/bordo-bootstrap.log",
		},
	}
}

// cloudInitCopies are the per-instance files that hold the raw user data (obj.pkl pickles the
// datasource, including the user data it fetched). cloud-init rebuilds what it needs without them.
var cloudInitCopies = []string{
	"user-data.txt", "user-data.txt.i", "cloud-config.txt",
	"vendor-data.txt", "vendor-data.txt.i", "vendor-cloud-config.txt",
	"obj.pkl",
}

// bootNeedles are the byte strings that identify boot data in a log: every secret, and the base64
// of the boot file (that is how user data carries it).
func bootNeedles(secrets []string, raw ...[]byte) [][]byte {
	var out [][]byte
	for _, s := range secrets {
		if len(s) >= 8 {
			out = append(out, []byte(s))
		}
	}
	for _, r := range raw {
		if len(r) > 0 {
			out = append(out, []byte(base64.StdEncoding.EncodeToString(r)))
		}
	}
	return out
}

// scrubBootTraces removes cloud-init's copies of the user data and redacts boot data from the
// given logs. It is best effort: it keeps going after an error and reports the first one. Only
// regular files are touched; links are skipped so nothing outside these directories is reached.
func scrubBootTraces(loc traceLocations, needles [][]byte) error {
	var first error
	note := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	instances, _ := filepath.Glob(filepath.Join(loc.cloudDir, "instances", "*"))
	for _, dir := range instances {
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			continue
		}
		for _, name := range cloudInitCopies {
			note(shredRegular(filepath.Join(dir, name)))
		}
		scripts, _ := filepath.Glob(filepath.Join(dir, "scripts", "*"))
		for _, s := range scripts {
			note(shredRegular(s))
		}
	}
	// The sensitive instance data is a tmpfs copy of the same user data; cloud-init writes it again
	// on the next boot, from the metadata service.
	note(shredRegular(filepath.Join(loc.runDir, "instance-data-sensitive.json")))
	for _, l := range loc.logs {
		note(redactFile(l, needles))
	}
	return first
}

// shredRegular shreds path when it is a regular file and does nothing when it is absent or a link.
func shredRegular(path string) error {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	return shred(path)
}

// redactFile overwrites every needle in a log with asterisks of the same length. The file is
// rewritten in place (same inode, same size) because cloud-init may still hold it open for append.
func redactFile(path string, needles [][]byte) error {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || len(needles) == 0 {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	out := b
	for _, n := range needles {
		out = bytes.ReplaceAll(out, n, bytes.Repeat([]byte("*"), len(n)))
	}
	if bytes.Equal(out, b) {
		return nil
	}
	return os.WriteFile(path, out, fi.Mode().Perm())
}

// metadataGuardUnitText returns the systemd unit that drops container traffic to the provider's
// metadata address. Docker sends traffic that leaves a container through the DOCKER-USER chain
// first, so one rule there covers every container, including the one that runs the agent's
// commands. Processes on the host itself are not affected. PartOf makes the unit follow Docker
// restarts; the rule is added only when it is missing.
func metadataGuardUnitText() string {
	return `[Unit]
Description=Bordo: keep containers away from the cloud metadata service
After=docker.service
Requires=docker.service
PartOf=docker.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c 'iptables -C DOCKER-USER -d ` + metadataIP + ` -j DROP 2>/dev/null || iptables -I DOCKER-USER 1 -d ` + metadataIP + ` -j DROP'
ExecStop=/bin/sh -c 'iptables -D DOCKER-USER -d ` + metadataIP + ` -j DROP 2>/dev/null || true'

[Install]
WantedBy=multi-user.target
`
}

// installMetadataGuard writes the unit into dir and starts it through run (systemctl).
func installMetadataGuard(dir string, run func(args ...string) error) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, metadataGuardUnit), []byte(metadataGuardUnitText()), 0o644); err != nil {
		return err
	}
	if err := run("daemon-reload"); err != nil {
		return err
	}
	return run("enable", "--now", metadataGuardUnit)
}

func systemctl(args ...string) error {
	if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl %v: %w (%s)", args, err, bytes.TrimSpace(out))
	}
	return nil
}
