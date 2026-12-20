package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/release"
)

// The Docker Engine calls the updater adds to the restart/list ones in supervisor.go. Each is a
// plain HTTP call on the local socket; there is no exec, no attach and no build.
//
//	GET    /images/<ref>/json                  what an image is (ID, tags, digests)
//	POST   /images/create?fromImage&tag        pull one image
//	GET    /containers/<id>/json               a container's config, state and health
//	POST   /containers/<id>/rename|stop        park the old container
//	POST   /containers/create?name             the replacement, from the old one's own config
//	POST   /networks/<name>/connect            the replacement's secondary networks
//	POST   /containers/<id>/start              start it
//	DELETE /containers/<id>                    remove the parked or the failed container

const (
	// Labels the updater puts on a container it creates, so a rollback needs no state of its own and
	// survives a supervisor restart.
	labelPrevImage = "bordo.update.previous-image"
	labelVersion   = "bordo.update.version"
	parkedSuffix   = ".bordo-old"
	stopGrace      = 10
)

// dockerReq is a Docker Engine call with an optional JSON body. Statuses of 400 and above are errors;
// 304 (already stopped) is not.
func (s *Server) dockerReq(ctx context.Context, hc *http.Client, method, path string, q url.Values, body, out any) (int, error) {
	u := "http://docker" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("docker socket: %w", errors.Unwrap(err))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 400 {
		var m struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &m)
		if len(m.Message) > 160 {
			m.Message = m.Message[:160]
		}
		return resp.StatusCode, fmt.Errorf("docker answered %d %s", resp.StatusCode, m.Message)
	}
	if out != nil && len(raw) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber() // a container's config is copied back verbatim: keep numbers exact
		if err := dec.Decode(out); err != nil {
			return resp.StatusCode, fmt.Errorf("decoding docker response: %w", err)
		}
	}
	return resp.StatusCode, nil
}

type imageInfo struct {
	ID          string   `json:"Id"`
	RepoTags    []string `json:"RepoTags"`
	RepoDigests []string `json:"RepoDigests"`
}

func (s *Server) inspectImage(ctx context.Context, ref string) (*imageInfo, error) {
	var in imageInfo
	if _, err := s.dockerReq(ctx, s.docker, http.MethodGet, "/images/"+ref+"/json", nil, nil, &in); err != nil {
		return nil, err
	}
	return &in, nil
}

// matches reports whether a local image is the release's image: by digest when the release has one,
// by tag otherwise. A rolled-back container runs a bare image ID, so tags come from the image itself.
func (in *imageInfo) matches(t release.Image) bool {
	if t.Digest != "" {
		for _, d := range in.RepoDigests {
			if d == t.Image+"@"+t.Digest {
				return true
			}
		}
		return false
	}
	for _, tag := range in.RepoTags {
		if tag == t.Image+":"+t.Tag {
			return true
		}
	}
	return false
}

// version is the highest semantic-version tag the image carries ("" when none).
func (in *imageInfo) version() string {
	best, bestV := "", release.Version{}
	for _, tag := range in.RepoTags {
		i := strings.LastIndex(tag, ":")
		if i < 0 {
			continue
		}
		if v, err := release.ParseVersion(tag[i+1:]); err == nil && (best == "" || v.Compare(bestV) > 0) {
			best, bestV = tag[i+1:], v
		}
	}
	return best
}

// pull downloads one release image. The release was validated, and it is validated again here: this
// is the line that decides what the Docker daemon fetches.
func (s *Server) pull(ctx context.Context, img release.Image) (*imageInfo, error) {
	if err := release.ValidateImage(img); err != nil {
		return nil, err
	}
	tag := img.Tag
	if img.Digest != "" {
		tag = img.Digest
	}
	q := url.Values{"fromImage": {img.Image}, "tag": {tag}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://docker/images/create?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.dockerLong.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker socket: %w", errors.Unwrap(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("could not pull %s: docker answered %d", img.Image+":"+img.Tag, resp.StatusCode)
	}
	// The pull is a stream of JSON progress lines; an error arrives inside a 200.
	dec := json.NewDecoder(io.LimitReader(resp.Body, 32<<20))
	for {
		var line struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&line); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("could not pull %s: %v", img.Image+":"+img.Tag, err)
		}
		if line.Error != "" {
			return nil, fmt.Errorf("could not pull %s: %s", img.Image+":"+img.Tag, clipErr(line.Error))
		}
	}
	ref := img.Image + ":" + img.Tag
	if img.Digest != "" {
		ref = img.Image + "@" + img.Digest
	}
	in, err := s.inspectImage(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("pulled %s but it is not present: %w", img.Image, err)
	}
	if !in.matches(img) {
		return nil, fmt.Errorf("pulled %s but it does not match the release", img.Image)
	}
	return in, nil
}

func clipErr(s string) string {
	if len(s) > 160 {
		return s[:160]
	}
	return s
}

type inspected struct {
	ID           string         `json:"Id"`
	Name         string         `json:"Name"`
	Image        string         `json:"Image"`
	RestartCount int            `json:"RestartCount"`
	Config       map[string]any `json:"Config"`
	HostConfig   map[string]any `json:"HostConfig"`
	State        struct {
		Status     string `json:"Status"`
		Running    bool   `json:"Running"`
		Restarting bool   `json:"Restarting"`
		StartedAt  string `json:"StartedAt"`
		Health     *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	NetworkSettings struct {
		Networks map[string]struct {
			Aliases []string `json:"Aliases"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

func (c *inspected) labels() map[string]string {
	out := map[string]string{}
	if m, ok := c.Config["Labels"].(map[string]any); ok {
		for k, v := range m {
			if sv, ok := v.(string); ok {
				out[k] = sv
			}
		}
	}
	return out
}

func (s *Server) inspectContainer(ctx context.Context, id string) (*inspected, error) {
	var in inspected
	if _, err := s.dockerReq(ctx, s.docker, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, nil, &in); err != nil {
		return nil, err
	}
	return &in, nil
}

// recreate replaces one service's container with a copy of itself that runs newImage, keeping its
// name, config, mounts, ports and networks. The old container is parked under another name and only
// removed once the new one has started; if anything fails on the way, it is put back. It returns the
// ID of the image the service ran before.
func (s *Server) recreate(ctx context.Context, project, service, newImage, version string) (string, error) {
	c, err := s.find(ctx, project, service)
	if err != nil {
		return "", err
	}
	if c == nil {
		return "", fmt.Errorf("no container for service %s", service)
	}
	old, err := s.inspectContainer(ctx, c.ID)
	if err != nil {
		return "", err
	}
	name := strings.TrimPrefix(old.Name, "/")
	if name == "" {
		return "", errors.New("the container has no name")
	}
	shortID := old.ID
	if len(shortID) > 12 {
		shortID = shortID[:12]
	}

	cfg := map[string]any{}
	for k, v := range old.Config {
		cfg[k] = v
	}
	cfg["Image"] = newImage
	if h, _ := cfg["Hostname"].(string); h == shortID {
		delete(cfg, "Hostname") // the default hostname is the old container's ID
	}
	labels := old.labels()
	labels[labelPrevImage] = old.Image
	labels[labelVersion] = version
	cfg["Labels"] = labels

	primary, others := splitNetworks(old, shortID)
	body := cfg
	body["HostConfig"] = old.HostConfig
	if primary.name != "" {
		body["NetworkingConfig"] = map[string]any{"EndpointsConfig": map[string]any{primary.name: map[string]any{"Aliases": primary.aliases}}}
	}

	parked := name + parkedSuffix
	if _, err := s.dockerReq(ctx, s.docker, http.MethodPost, "/containers/"+old.ID+"/rename", url.Values{"name": {parked}}, nil, nil); err != nil {
		return "", fmt.Errorf("parking %s: %w", service, err)
	}
	newID := ""
	undo := func(cause error) (string, error) {
		// A fresh context: the caller's may be what failed.
		bg, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if newID != "" {
			_, _ = s.dockerReq(bg, s.docker, http.MethodDelete, "/containers/"+newID, url.Values{"force": {"true"}}, nil, nil)
		}
		_, _ = s.dockerReq(bg, s.docker, http.MethodPost, "/containers/"+old.ID+"/rename", url.Values{"name": {name}}, nil, nil)
		if old.State.Running {
			_, _ = s.dockerReq(bg, s.docker, http.MethodPost, "/containers/"+old.ID+"/start", nil, nil, nil)
		}
		return "", cause
	}
	if _, err := s.dockerReq(ctx, s.docker, http.MethodPost, "/containers/"+old.ID+"/stop", url.Values{"t": {fmt.Sprint(stopGrace)}}, nil, nil); err != nil {
		return undo(fmt.Errorf("stopping %s: %w", service, err))
	}
	var created struct {
		ID string `json:"Id"`
	}
	if _, err := s.dockerReq(ctx, s.docker, http.MethodPost, "/containers/create", url.Values{"name": {name}}, body, &created); err != nil {
		return undo(fmt.Errorf("creating %s: %w", service, err))
	}
	newID = created.ID
	for _, n := range others {
		ep := map[string]any{"Aliases": n.aliases}
		if _, err := s.dockerReq(ctx, s.docker, http.MethodPost, "/networks/"+url.PathEscape(n.name)+"/connect", nil, map[string]any{"Container": newID, "EndpointConfig": ep}, nil); err != nil {
			return undo(fmt.Errorf("connecting %s to %s: %w", service, n.name, err))
		}
	}
	if _, err := s.dockerReq(ctx, s.docker, http.MethodPost, "/containers/"+newID+"/start", nil, nil, nil); err != nil {
		return undo(fmt.Errorf("starting %s: %w", service, err))
	}
	// The replacement is up: the parked container is no longer needed. Failing to remove it is
	// not worth undoing the update for (the next update's rename would report it).
	if _, err := s.dockerReq(ctx, s.docker, http.MethodDelete, "/containers/"+old.ID, nil, nil, nil); err != nil {
		s.log.Warn("could not remove the previous container", "service", service, "error", err)
	}
	return old.Image, nil
}

type netAttach struct {
	name    string
	aliases []string
}

// splitNetworks picks the network the container is created on (its NetworkMode) and the rest, which
// are connected after creation. The old container's ID is dropped from the aliases: Docker adds the
// new one's.
func splitNetworks(old *inspected, shortID string) (netAttach, []netAttach) {
	var all []netAttach
	for name, n := range old.NetworkSettings.Networks {
		var al []string
		for _, a := range n.Aliases {
			if a != shortID && a != old.ID {
				al = append(al, a)
			}
		}
		all = append(all, netAttach{name: name, aliases: al})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].name < all[j].name })
	mode, _ := old.HostConfig["NetworkMode"].(string)
	var primary netAttach
	var rest []netAttach
	for _, n := range all {
		if primary.name == "" && n.name == mode {
			primary = n
			continue
		}
		rest = append(rest, n)
	}
	if primary.name == "" && len(rest) > 0 {
		primary, rest = rest[0], rest[1:]
	}
	return primary, rest
}
