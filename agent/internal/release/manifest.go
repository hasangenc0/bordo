// Package release describes a Bordo release: which image each part of the stack should run, and how
// to compare versions.
//
// Why it exists: the CLI (which embeds docker-compose.yml), the images and the reconciler used to be
// upgraded separately, so versions skewed. A release now publishes one manifest as a GitHub release
// asset, and the supervisor moves the whole stack to it in one step.
//
// The manifest is the one input that decides which images the supervisor pulls and starts with
// access to the Docker socket, so it is treated as hostile: the URL is fixed in code, the schema is
// strict, and every image must be one of Bordo's own repositories under ghcr.io/hasangenc0/. A
// manifest that names anything else is rejected whole, never partly applied.
package release

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ManifestURL is where the latest release manifest is published. It is a constant on purpose: no
// request, setting or environment variable can point the updater anywhere else.
const ManifestURL = "https://github.com/hasangenc0/bordo/releases/latest/download/bordo-release.json"

// SchemaVersion is the only manifest schema this code understands.
const SchemaVersion = 1

// ImagePrefix is what every image in a manifest must start with.
const ImagePrefix = "ghcr.io/hasangenc0/"

// maxManifestBytes caps what is read from the network; a real manifest is well under 2 KiB.
const maxManifestBytes = 64 << 10

// Components are the manifest keys, in the order a stack is brought up (dependencies first), mapped
// to the one repository each is allowed to use.
var Components = []Component{
	{Key: "bordod", Service: "bordod", Repository: ImagePrefix + "bordod"},
	{Key: "sandbox", Service: "bordo-sandbox", Repository: ImagePrefix + "bordo-sandbox"},
	{Key: "agent", Service: "bordo-agent", Repository: ImagePrefix + "bordo-agent"},
	{Key: "console", Service: "bordo-console", Repository: ImagePrefix + "bordo-console"},
	{Key: "cloudflared", Service: "cloudflared", Repository: ImagePrefix + "bordo-cloudflared"},
}

// Component ties a manifest key to its Compose service and the single repository it may use.
type Component struct {
	Key        string
	Service    string
	Repository string
}

// Image is one image reference: a repository, a tag, and a digest when the release knows it.
type Image struct {
	Image  string `json:"image"`
	Tag    string `json:"tag"`
	Digest string `json:"digest,omitempty"`
}

// Ref is the reference to give Docker: pinned by digest when there is one.
func (i Image) Ref() string {
	if i.Digest != "" {
		return i.Image + ":" + i.Tag + "@" + i.Digest
	}
	return i.Image + ":" + i.Tag
}

// Manifest is the parsed, validated release manifest.
type Manifest struct {
	Schema int `json:"schema"`
	// Version is the release, as a semantic version with a leading "v" (v1.4.0).
	Version string `json:"version"`
	// MinSupervisor is the oldest supervisor that may apply this release. The supervisor cannot
	// replace itself, so an older one must refuse and tell the owner to update it by hand.
	MinSupervisor string           `json:"min_supervisor"`
	Images        map[string]Image `json:"images"`
}

var (
	repoRE   = regexp.MustCompile(`^ghcr\.io/hasangenc0/[a-z0-9]+(?:[._-][a-z0-9]+)*$`)
	tagRE    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// ValidateImage reports whether img is acceptable on its own. It is also called again right before a
// pull, so a value that reached the supervisor any other way is held to the same rule.
func ValidateImage(img Image) error {
	if !strings.HasPrefix(img.Image, ImagePrefix) || !repoRE.MatchString(img.Image) {
		return fmt.Errorf("image %q is not a Bordo image (must be under %s)", clip(img.Image), ImagePrefix)
	}
	if !tagRE.MatchString(img.Tag) {
		return fmt.Errorf("image tag %q is not valid", clip(img.Tag))
	}
	if img.Digest != "" && !digestRE.MatchString(img.Digest) {
		return errors.New("image digest must be sha256:<64 hex characters>")
	}
	return nil
}

// ImageID reports whether s looks like a local image ID.
func ImageID(s string) bool { return digestRE.MatchString(s) }

func clip(s string) string {
	if len(s) > 80 {
		return s[:80] + "..."
	}
	return s
}

// Parse decodes and validates a manifest. Anything unexpected is an error.
func Parse(raw []byte) (*Manifest, error) {
	if len(raw) > maxManifestBytes {
		return nil, errors.New("release manifest is too large")
	}
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("release manifest is not valid JSON: %w", err)
	}
	if m.Schema != SchemaVersion {
		return nil, fmt.Errorf("release manifest schema %d is not supported (this supervisor reads schema %d)", m.Schema, SchemaVersion)
	}
	v, err := ParseVersion(m.Version)
	if err != nil {
		return nil, fmt.Errorf("release version: %w", err)
	}
	if v.Pre != "" {
		return nil, errors.New("release version must not be a pre-release")
	}
	if _, err := ParseVersion(m.MinSupervisor); err != nil {
		return nil, fmt.Errorf("min_supervisor: %w", err)
	}
	known := map[string]bool{}
	for _, c := range Components {
		known[c.Key] = true
		img, ok := m.Images[c.Key]
		if !ok {
			return nil, fmt.Errorf("release manifest has no image for %q", c.Key)
		}
		if err := ValidateImage(img); err != nil {
			return nil, fmt.Errorf("%s: %w", c.Key, err)
		}
		// Each component has exactly one repository: a manifest cannot swap the console for
		// some other Bordo-owned image.
		if img.Image != c.Repository {
			return nil, fmt.Errorf("%s: image must be %s", c.Key, c.Repository)
		}
	}
	for k := range m.Images {
		if !known[k] {
			return nil, fmt.Errorf("release manifest names an unknown component %q", clip(k))
		}
	}
	return &m, nil
}

// NewClient returns an HTTP client for fetching the manifest. GitHub answers a release download with
// a redirect to its asset host; only https and GitHub's own hosts are followed.
func NewClient() *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 4 {
				return errors.New("too many redirects")
			}
			h := req.URL.Hostname()
			if req.URL.Scheme != "https" || !(h == "github.com" || strings.HasSuffix(h, ".githubusercontent.com")) {
				return errors.New("redirect to a host that is not GitHub")
			}
			return nil
		},
	}
}

// Fetch downloads and validates the manifest at url (ManifestURL in production).
func Fetch(ctx context.Context, hc *http.Client, url string) (*Manifest, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, errors.New("could not reach the release server")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the release server answered HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return nil, errors.New("could not read the release manifest")
	}
	return Parse(raw)
}

// Version is a semantic version: major.minor.patch with an optional pre-release.
type Version struct {
	Major, Minor, Patch int
	Pre                 string
}

var versionRE = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$`)

// ParseVersion reads "v1.2.3", "1.2.3" or "1.2.3-rc.1" (build metadata is ignored).
func ParseVersion(s string) (Version, error) {
	m := versionRE.FindStringSubmatch(s)
	if m == nil {
		return Version{}, fmt.Errorf("%q is not a semantic version", clip(s))
	}
	n := func(x string) int { v, _ := strconv.Atoi(x); return v }
	return Version{Major: n(m[1]), Minor: n(m[2]), Patch: n(m[3]), Pre: m[4]}, nil
}

// Compare orders two versions: -1, 0 or 1. A pre-release sorts before its release.
func (v Version) Compare(o Version) int {
	for _, p := range [][2]int{{v.Major, o.Major}, {v.Minor, o.Minor}, {v.Patch, o.Patch}} {
		if p[0] != p[1] {
			if p[0] < p[1] {
				return -1
			}
			return 1
		}
	}
	switch {
	case v.Pre == o.Pre:
		return 0
	case v.Pre == "":
		return 1
	case o.Pre == "":
		return -1
	}
	return comparePre(v.Pre, o.Pre)
}

// comparePre follows semver: dot-separated identifiers, numeric ones below alphanumeric ones.
func comparePre(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		an, aerr := strconv.Atoi(as[i])
		bn, berr := strconv.Atoi(bs[i])
		switch {
		case aerr == nil && berr == nil && an != bn:
			if an < bn {
				return -1
			}
			return 1
		case aerr == nil && berr != nil:
			return -1
		case aerr != nil && berr == nil:
			return 1
		case aerr != nil && berr != nil && as[i] != bs[i]:
			if as[i] < bs[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(as) < len(bs):
		return -1
	case len(as) > len(bs):
		return 1
	}
	return 0
}

// CompareVersions parses and compares two version strings.
func CompareVersions(a, b string) (int, error) {
	av, err := ParseVersion(a)
	if err != nil {
		return 0, err
	}
	bv, err := ParseVersion(b)
	if err != nil {
		return 0, err
	}
	return av.Compare(bv), nil
}
