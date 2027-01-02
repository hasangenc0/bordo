package supervisor

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/release"
)

func cid(n int64) string { return sha(fmt.Sprintf("cont-%d", n))[7:] } // Docker container IDs are bare hex

func sha(name string) string {
	h := sha256.Sum256([]byte(name))
	return "sha256:" + hex.EncodeToString(h[:])
}

type fImage struct {
	id      string
	tags    []string
	digests []string
}

type fCont struct {
	id, name, image, cfgImage string
	labels                    map[string]string
	running                   bool
	started                   time.Time
	created                   int64
	hostConfig                map[string]any
	networks                  map[string][]string
	hostname                  string
}

// fakeEngine is the part of the Docker Engine API the updater uses, with enough behaviour to
// recreate containers: names, labels, images, rename/stop/create/start/delete.
type fakeEngine struct {
	mu         sync.Mutex
	project    string
	conts      map[string]*fCont
	images     map[string]*fImage // by ID
	registry   map[string]*fImage // pullable: "repo:tag" or "repo@sha256:..."
	health     map[string]string  // image ID -> Docker health status of containers started from it ("" = no health check)
	failCreate map[string]bool    // image ID -> container create answers 500
	failPull   map[string]bool    // repo -> pull stream carries an error
	pullGate   chan struct{}      // when set, pulls block until it is closed
	calls      []string
	seq        int64
}

func repoOf(k string) string {
	k = strings.SplitN(k, "@", 2)[0]
	if i := strings.LastIndex(k, ":"); i > strings.LastIndex(k, "/") {
		k = k[:i]
	}
	return k
}

func newEngine(t *testing.T) (*fakeEngine, string) {
	t.Helper()
	f := &fakeEngine{project: "bordo", conts: map[string]*fCont{}, images: map[string]*fImage{}, registry: map[string]*fImage{},
		health: map[string]string{}, failCreate: map[string]bool{}, failPull: map[string]bool{}}
	for _, c := range release.Components {
		old := &fImage{id: sha("old-" + c.Key), tags: []string{c.Repository + ":latest", c.Repository + ":v1.3.0"}}
		f.images[old.id] = old
		if c.Key == "bordod" || c.Key == "agent" {
			f.health[old.id] = "healthy"
		}
		f.addCont(c.Service, old.id, c.Repository+":latest")
		nw := &fImage{id: sha("new-" + c.Key), tags: []string{c.Repository + ":v1.4.0"}, digests: []string{c.Repository + "@" + sha("manifest-"+c.Key)}}
		f.registry[c.Repository+":v1.4.0"] = nw
		f.registry[c.Repository+"@"+sha("manifest-"+c.Key)] = nw
		if c.Key == "bordod" || c.Key == "agent" {
			f.health[nw.id] = "healthy"
		}
	}
	dir, err := os.MkdirTemp("/tmp", "sv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(f.handle)}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return f, sock
}

func (f *fakeEngine) addCont(service, imageID, cfgImage string) *fCont {
	f.seq++
	c := &fCont{id: cid(f.seq), name: "bordo-" + service + "-1", image: imageID, cfgImage: cfgImage, running: true,
		started: time.Now().Add(-time.Hour), created: f.seq,
		labels:     map[string]string{projectLabel: f.project, serviceLabel: service, "com.docker.compose.config-hash": "abc"},
		hostConfig: map[string]any{"NetworkMode": "bordo_default", "Binds": []any{"vol:/data"}, "Memory": json.Number("268435456")},
		networks:   map[string][]string{"bordo_default": {service, "placeholder"}, "bordo_extra": {service}}}
	c.hostname = c.id[:12]
	c.networks["bordo_default"][1] = c.hostname
	f.conts[c.id] = c
	return c
}

func (f *fakeEngine) byRef(ref string) *fCont {
	ref = strings.TrimPrefix(ref, "/")
	if c, ok := f.conts[ref]; ok {
		return c
	}
	for _, c := range f.conts {
		if c.name == ref {
			return c
		}
	}
	return nil
}

func (f *fakeEngine) imageByRef(ref string) *fImage {
	if i := strings.Index(ref, "@"); i > 0 { // repo:tag@digest: Docker goes by the digest
		ref = repoOf(ref) + ref[i:]
	}
	if im, ok := f.images[ref]; ok {
		return im
	}
	for _, im := range f.images {
		for _, t := range im.tags {
			if t == ref {
				return im
			}
		}
		for _, d := range im.digests {
			if d == ref {
				return im
			}
		}
	}
	return nil
}

func (f *fakeEngine) inspectJSON(c *fCont) map[string]any {
	st := map[string]any{"Status": "exited", "Running": c.running, "StartedAt": c.started.UTC().Format(time.RFC3339Nano)}
	if c.running {
		st["Status"] = "running"
		if h := f.health[c.image]; h != "" {
			st["Health"] = map[string]any{"Status": h}
		}
	}
	labels := map[string]any{}
	for k, v := range c.labels {
		labels[k] = v
	}
	nets := map[string]any{}
	for n, al := range c.networks {
		nets[n] = map[string]any{"Aliases": al}
	}
	return map[string]any{"Id": c.id, "Name": "/" + c.name, "Image": c.image, "RestartCount": 0, "State": st,
		"Config":          map[string]any{"Image": c.cfgImage, "Hostname": c.hostname, "Labels": labels, "Env": []any{"A=b"}},
		"HostConfig":      c.hostConfig,
		"NetworkSettings": map[string]any{"Networks": nets}}
}

func (f *fakeEngine) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/images/create" && f.pullGate != nil {
		<-f.pullGate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	w.Header().Set("Content-Type", "application/json")
	p, q := r.URL.Path, r.URL.Query()
	msg := func(code int, m string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": m})
	}
	switch {
	case r.Method == "GET" && p == "/containers/json":
		var fl map[string][]string
		_ = json.Unmarshal([]byte(q.Get("filters")), &fl)
		out := []map[string]any{}
		for _, c := range f.conts {
			ok := true
			for _, l := range fl["label"] {
				kv := strings.SplitN(l, "=", 2)
				if c.labels[kv[0]] != kv[1] {
					ok = false
				}
			}
			if ok {
				state := "exited"
				if c.running {
					state = "running"
				}
				out = append(out, map[string]any{"Id": c.id, "State": state, "Created": c.created, "Labels": c.labels})
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == "GET" && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/json"):
		c := f.byRef(strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/json"))
		if c == nil {
			msg(404, "no such container")
			return
		}
		_ = json.NewEncoder(w).Encode(f.inspectJSON(c))
	case r.Method == "GET" && strings.HasPrefix(p, "/images/") && strings.HasSuffix(p, "/json"):
		im := f.imageByRef(strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json"))
		if im == nil {
			msg(404, "no such image")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": im.id, "RepoTags": im.tags, "RepoDigests": im.digests})
	case r.Method == "POST" && p == "/images/create":
		repo, tag := q.Get("fromImage"), q.Get("tag")
		key := repo + ":" + tag
		if strings.HasPrefix(tag, "sha256:") {
			key = repo + "@" + tag
		}
		if f.failPull[repo] {
			_, _ = w.Write([]byte(`{"status":"Pulling"}` + "\n" + `{"error":"manifest unknown"}` + "\n"))
			return
		}
		im := f.registry[key]
		if im == nil {
			msg(404, "not found")
			return
		}
		f.images[im.id] = im
		_, _ = w.Write([]byte(`{"status":"Pulling"}` + "\n" + `{"status":"Downloaded"}` + "\n"))
	case r.Method == "POST" && strings.HasSuffix(p, "/rename"):
		c := f.byRef(strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/rename"))
		if c == nil {
			msg(404, "no such container")
			return
		}
		for _, o := range f.conts {
			if o.name == q.Get("name") {
				msg(409, "name in use")
				return
			}
		}
		c.name = q.Get("name")
		w.WriteHeader(204)
	case r.Method == "POST" && strings.HasSuffix(p, "/stop"):
		c := f.byRef(strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/stop"))
		if c == nil {
			msg(404, "no such container")
			return
		}
		c.running = false
		w.WriteHeader(204)
	case r.Method == "POST" && strings.HasSuffix(p, "/start"):
		c := f.byRef(strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/start"))
		if c == nil {
			msg(404, "no such container")
			return
		}
		c.running, c.started = true, time.Now()
		if im := f.images[c.image]; im != nil && len(im.tags) > 0 && strings.HasSuffix(im.tags[0], ":latest") {
			c.started = time.Now().Add(-2 * time.Hour) // the old release has "been running" for a while
		}
		w.WriteHeader(204)
	case r.Method == "POST" && p == "/containers/create":
		var body map[string]any
		d := json.NewDecoder(r.Body)
		d.UseNumber()
		_ = d.Decode(&body)
		ref, _ := body["Image"].(string)
		im := f.imageByRef(ref)
		if im == nil {
			msg(404, "no such image "+ref)
			return
		}
		if f.failCreate[im.id] {
			msg(500, "create failed")
			return
		}
		for _, o := range f.conts {
			if o.name == q.Get("name") {
				msg(409, "name in use")
				return
			}
		}
		f.seq++
		labels := map[string]string{}
		for k, v := range body["Labels"].(map[string]any) {
			labels[k] = v.(string)
		}
		c := &fCont{id: cid(f.seq), name: q.Get("name"), image: im.id, cfgImage: ref, labels: labels, created: f.seq,
			hostConfig: body["HostConfig"].(map[string]any), networks: map[string][]string{}}
		if h, ok := body["Hostname"].(string); ok {
			c.hostname = h
		}
		if nc, ok := body["NetworkingConfig"].(map[string]any); ok {
			for n, ep := range nc["EndpointsConfig"].(map[string]any) {
				var al []string
				for _, a := range ep.(map[string]any)["Aliases"].([]any) {
					al = append(al, a.(string))
				}
				c.networks[n] = al
			}
		}
		f.conts[c.id] = c
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": c.id})
	case r.Method == "POST" && strings.HasPrefix(p, "/networks/") && strings.HasSuffix(p, "/connect"):
		var body struct {
			Container      string
			EndpointConfig struct{ Aliases []string }
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		c := f.byRef(body.Container)
		if c == nil {
			msg(404, "no such container")
			return
		}
		c.networks[strings.TrimSuffix(strings.TrimPrefix(p, "/networks/"), "/connect")] = body.EndpointConfig.Aliases
		w.WriteHeader(200)
	case r.Method == "DELETE" && strings.HasPrefix(p, "/containers/"):
		c := f.byRef(strings.TrimPrefix(p, "/containers/"))
		if c == nil {
			msg(404, "no such container")
			return
		}
		delete(f.conts, c.id)
		w.WriteHeader(204)
	default:
		msg(404, "not found")
	}
}

// service returns the container that currently owns a service's name.
func (f *fakeEngine) service(svc string) *fCont {
	f.mu.Lock()
	defer f.mu.Unlock()
	var best *fCont
	for _, c := range f.conts {
		if c.labels[serviceLabel] == svc && !strings.HasSuffix(c.name, parkedSuffix) {
			best = c
		}
	}
	return best
}

func (f *fakeEngine) count(svc string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.conts {
		if c.labels[serviceLabel] == svc {
			n++
		}
	}
	return n
}

func (f *fakeEngine) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.calls...)
}

func (f *fakeEngine) mutations() []string {
	var out []string
	for _, c := range f.log() {
		if !strings.HasPrefix(c, "GET ") {
			out = append(out, c)
		}
	}
	return out
}

// fakeReleases serves the manifest.
type fakeReleases struct {
	mu   sync.Mutex
	body []byte
	code int
	hits int
}

func (m *fakeReleases) set(v any) {
	raw, _ := json.Marshal(v)
	m.mu.Lock()
	m.body, m.code = raw, 200
	m.mu.Unlock()
}

func (m *fakeReleases) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hits++
	if m.code != 200 {
		http.Error(w, "boom", m.code)
		return
	}
	_, _ = w.Write(m.body)
}

func goodRelease() map[string]any {
	imgs := map[string]any{}
	for _, c := range release.Components {
		imgs[c.Key] = map[string]any{"image": c.Repository, "tag": "v1.4.0", "digest": sha("manifest-" + c.Key)}
	}
	return map[string]any{"schema": 1, "version": "v1.4.0", "min_supervisor": "v1.0.0", "images": imgs}
}

type updEnv struct {
	f   *fakeEngine
	rel *fakeReleases
	s   *Server
	ts  *httptest.Server
}

func newUpdEnv(t *testing.T) *updEnv {
	t.Helper()
	f, sock := newEngine(t)
	rel := &fakeReleases{}
	rel.set(goodRelease())
	rs := httptest.NewServer(rel)
	t.Cleanup(rs.Close)
	s, err := New(Config{Token: testToken, SocketPath: sock, Project: "bordo", HealthTimeout: 2 * time.Second, HealthPoll: 5 * time.Millisecond, Settle: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	s.upd.manifestURL, s.upd.hc = rs.URL, rs.Client()
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &updEnv{f, rel, s, ts}
}

func (e *updEnv) status(t *testing.T) map[string]any {
	t.Helper()
	code, out := do(t, e.ts, "GET", "/update/status", testToken, nil)
	if code != 200 {
		t.Fatalf("status %d %v", code, out)
	}
	return out
}

func (e *updEnv) apply(t *testing.T, body any) (int, map[string]any) {
	t.Helper()
	return do(t, e.ts, "POST", "/update/apply", testToken, body)
}

func (e *updEnv) phase(t *testing.T) string {
	return e.status(t)["update"].(map[string]any)["phase"].(string)
}

func (e *updEnv) finish(t *testing.T) {
	t.Helper()
	e.s.Wait()
}

func steps(out map[string]any) map[string]string {
	m := map[string]string{}
	for _, s := range out["update"].(map[string]any)["steps"].([]any) {
		x := s.(map[string]any)
		m[x["service"].(string)] = x["status"].(string)
	}
	return m
}

func TestUpdateEndpointsNeedAToken(t *testing.T) {
	e := newUpdEnv(t)
	for _, ep := range [][2]string{{"GET", "/update/status"}, {"POST", "/update/apply"}, {"POST", "/update/rollback"}} {
		for _, tok := range []string{"", "nope", testToken + "x"} {
			if code, _ := do(t, e.ts, ep[0], ep[1], tok, nil); code != 401 {
				t.Errorf("%s %s with %q: %d", ep[0], ep[1], tok, code)
			}
		}
	}
	if len(e.f.mutations()) != 0 {
		t.Fatalf("unauthenticated calls changed something: %v", e.f.mutations())
	}
}

func TestStatusUpdateAvailable(t *testing.T) {
	e := newUpdEnv(t)
	st := e.status(t)
	if st["update_available"] != true || st["latest_version"] != "v1.4.0" || st["current_version"] != "v1.3.0" || st["can_rollback"] != false {
		t.Fatalf("%v", st)
	}
	svcs := st["services"].([]any)
	if len(svcs) != 5 {
		t.Fatalf("%v", svcs)
	}
	first := svcs[0].(map[string]any)
	if first["name"] != "bordod" || first["up_to_date"] != false || first["running_image"] != "ghcr.io/hasangenc0/bordod:latest" ||
		first["target_image"] != "ghcr.io/hasangenc0/bordod:v1.4.0@"+sha("manifest-bordod") {
		t.Fatalf("%v", first)
	}
	if st["update"].(map[string]any)["phase"] != "idle" {
		t.Fatalf("%v", st["update"])
	}
	if len(e.f.mutations()) != 0 {
		t.Fatalf("status must not change anything: %v", e.f.mutations())
	}
}

func TestStatusNoUpdateAndApplyRefused(t *testing.T) {
	e := newUpdEnv(t)
	// Make every container already run the release's image.
	for _, c := range release.Components {
		e.f.mu.Lock()
		cont := e.f.conts[e.f.service2id(c.Service)]
		cont.image = sha("new-" + c.Key)
		e.f.images[cont.image] = e.f.registry[c.Repository+":v1.4.0"]
		e.f.mu.Unlock()
	}
	st := e.status(t)
	if st["update_available"] != false {
		t.Fatalf("%v", st)
	}
	if code, out := e.apply(t, nil); code != 409 || !strings.Contains(out["error"].(string), "up to date") {
		t.Fatalf("%d %v", code, out)
	}
	if len(e.f.mutations()) != 0 {
		t.Fatalf("%v", e.f.mutations())
	}
	if e.phase(t) != "idle" {
		t.Fatal("a refused apply must leave the state alone")
	}
	// The lock is released: a later apply is judged on its merits, not rejected as "running".
	if code, out := e.apply(t, nil); code != 409 || strings.Contains(out["error"].(string), "already running") {
		t.Fatalf("%d %v", code, out)
	}
}

func (f *fakeEngine) service2id(svc string) string {
	for id, c := range f.conts {
		if c.labels[serviceLabel] == svc {
			return id
		}
	}
	return ""
}

func TestApplyUpdatesInDependencyOrder(t *testing.T) {
	e := newUpdEnv(t)
	oldIDs := map[string]string{}
	for _, c := range release.Components {
		oldIDs[c.Service] = e.f.service(c.Service).id
	}
	code, out := e.apply(t, map[string]string{"version": "v1.4.0"})
	if code != 202 {
		t.Fatalf("%d %v", code, out)
	}
	e.finish(t)
	st := e.status(t)
	u := st["update"].(map[string]any)
	if u["phase"] != "succeeded" || u["target_version"] != "v1.4.0" || u["finished_at"] == nil {
		t.Fatalf("%v", u)
	}
	for svc, s := range steps(st) {
		if s != "done" {
			t.Errorf("%s: %s", svc, s)
		}
	}
	if st["update_available"] != false || st["can_rollback"] != true || st["current_version"] != "v1.4.0" {
		t.Fatalf("%v", st)
	}

	// Order: every pull happens before the first stop, then services are created in dependency order.
	var order, creates []string
	lastPull, firstStop := -1, -1
	for i, c := range e.f.log() {
		switch {
		case strings.HasPrefix(c, "POST /images/create"):
			lastPull = i
		case strings.HasSuffix(strings.SplitN(c, "?", 2)[0], "/stop") && firstStop < 0:
			firstStop = i
		case strings.HasPrefix(c, "POST /containers/create"):
			creates = append(creates, c)
		}
	}
	if lastPull < 0 || firstStop < 0 || lastPull > firstStop {
		t.Fatalf("pulls must all precede any stop (last pull %d, first stop %d)", lastPull, firstStop)
	}
	for _, c := range creates {
		order = append(order, strings.TrimSuffix(strings.TrimPrefix(strings.SplitN(c, "=", 2)[1], "bordo-"), "-1"))
	}
	if strings.Join(order, ",") != "bordod,bordo-sandbox,bordo-agent,bordo-console,cloudflared" {
		t.Fatalf("create order %v", order)
	}

	for _, comp := range release.Components {
		c := e.f.service(comp.Service)
		if c.id == oldIDs[comp.Service] || e.f.count(comp.Service) != 1 {
			t.Fatalf("%s was not replaced cleanly (%d containers)", comp.Service, e.f.count(comp.Service))
		}
		if c.name != "bordo-"+comp.Service+"-1" || !c.running || c.image != sha("new-"+comp.Key) {
			t.Errorf("%s: %+v", comp.Service, c)
		}
		if c.cfgImage != comp.Repository+":v1.4.0@"+sha("manifest-"+comp.Key) {
			t.Errorf("%s runs %s", comp.Service, c.cfgImage)
		}
		if c.labels[labelPrevImage] != sha("old-"+comp.Key) || c.labels[labelVersion] != "v1.4.0" || c.labels["com.docker.compose.config-hash"] != "abc" || c.labels[projectLabel] != "bordo" {
			t.Errorf("%s labels %v", comp.Service, c.labels)
		}
		if c.hostname != "" {
			t.Errorf("%s kept the old hostname %q", comp.Service, c.hostname)
		}
		if c.hostConfig["NetworkMode"] != "bordo_default" || fmt.Sprint(c.hostConfig["Memory"]) != "268435456" || len(c.hostConfig["Binds"].([]any)) != 1 {
			t.Errorf("%s host config not carried over: %v", comp.Service, c.hostConfig)
		}
		if len(c.networks) != 2 || len(c.networks["bordo_default"]) != 1 || c.networks["bordo_default"][0] != comp.Service {
			t.Errorf("%s networks %v", comp.Service, c.networks)
		}
	}
}

func TestOnlyExpectedDockerCallsAreMade(t *testing.T) {
	e := newUpdEnv(t)
	e.apply(t, nil)
	e.finish(t)
	e.do(t, "POST", "/update/rollback")
	e.finish(t)
	for _, c := range e.f.log() {
		for _, bad := range []string{"/exec", "/attach", "/build", "/commit", "/kill", "/volumes", "/swarm", "/plugins", "/pause"} {
			if strings.Contains(c, bad) {
				t.Errorf("forbidden Docker operation: %s", c)
			}
		}
		if strings.HasPrefix(c, "POST /images/create") && !strings.Contains(c, "fromImage=ghcr.io%2Fhasangenc0%2F") {
			t.Errorf("pull of a foreign image: %s", c)
		}
		if strings.HasPrefix(c, "DELETE ") && strings.Contains(c, "/images/") {
			t.Errorf("images must never be deleted: %s", c)
		}
	}
}

func (e *updEnv) do(t *testing.T, method, path string) (int, map[string]any) {
	return do(t, e.ts, method, path, testToken, nil)
}

func TestFailedHealthCheckRollsBack(t *testing.T) {
	e := newUpdEnv(t)
	e.f.mu.Lock()
	e.f.health[sha("new-agent")] = "unhealthy"
	e.f.mu.Unlock()
	if code, out := e.apply(t, nil); code != 202 {
		t.Fatalf("%d %v", code, out)
	}
	e.finish(t)
	st := e.status(t)
	u := st["update"].(map[string]any)
	if u["phase"] != "rolled_back" || !strings.Contains(u["message"].(string), "bordo-agent") {
		t.Fatalf("%v", u)
	}
	got := steps(st)
	if got["bordod"] != "rolled_back" || got["bordo-sandbox"] != "rolled_back" || got["bordo-agent"] != "rolled_back" || got["bordo-console"] != "pulled" {
		t.Fatalf("%v", got)
	}
	for _, comp := range release.Components {
		c := e.f.service(comp.Service)
		if c.image != sha("old-"+comp.Key) || !c.running || e.f.count(comp.Service) != 1 {
			t.Errorf("%s is not back on its old image: %+v (%d containers)", comp.Service, c, e.f.count(comp.Service))
		}
	}
	// Services that were never reached were never touched.
	for _, svc := range []string{"bordo-console", "cloudflared"} {
		if e.f.service(svc).labels[labelPrevImage] != "" {
			t.Errorf("%s was recreated", svc)
		}
	}
	if st["update_available"] != true {
		t.Error("the update is still available after a rollback")
	}
}

func TestFirstServiceUnhealthyRollsBack(t *testing.T) {
	e := newUpdEnv(t)
	e.f.mu.Lock()
	e.f.health[sha("new-bordod")] = "unhealthy"
	e.f.mu.Unlock()
	e.apply(t, nil)
	e.finish(t)
	if e.phase(t) != "rolled_back" || e.f.service("bordod").image != sha("old-bordod") {
		t.Fatalf("%v", e.status(t)["update"])
	}
	if len(steps(e.status(t))) == 0 {
		t.Fatal("steps missing")
	}
}

func TestHealthURLMustAnswer(t *testing.T) {
	e := newUpdEnv(t)
	down := true
	var mu sync.Mutex
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		// The new agent is broken; the old one answers.
		if down && e.f.service("bordo-agent").image == sha("new-agent") {
			http.Error(w, "no", 503)
			return
		}
		w.Write([]byte("ok"))
	}))
	defer hs.Close()
	e.s.upd.healthURLs["bordo-agent"] = hs.URL + "/healthz"
	e.s.upd.timeout = 100 * time.Millisecond
	e.apply(t, nil)
	e.finish(t)
	if e.phase(t) != "rolled_back" {
		t.Fatalf("a failing /healthz must roll back: %v", e.status(t)["update"])
	}
	mu.Lock()
	down = false
	mu.Unlock()
	e.s.upd.timeout = 2 * time.Second
	e.apply(t, nil)
	e.finish(t)
	if e.phase(t) != "succeeded" {
		t.Fatalf("%v", e.status(t)["update"])
	}
}

func TestConcurrentApplyRejected(t *testing.T) {
	e := newUpdEnv(t)
	e.f.pullGate = make(chan struct{})
	if code, out := e.apply(t, nil); code != 202 {
		t.Fatalf("%d %v", code, out)
	}
	if code, out := e.apply(t, nil); code != 409 || !strings.Contains(out["error"].(string), "already running") {
		t.Fatalf("second apply: %d %v", code, out)
	}
	if code, _ := e.do(t, "POST", "/update/rollback"); code != 409 {
		t.Fatalf("rollback during an update: %d", code)
	}
	if p := e.phase(t); p != "pulling" {
		t.Fatalf("progress should be visible while it runs: %s", p)
	}
	close(e.f.pullGate)
	e.finish(t)
	if e.phase(t) != "succeeded" {
		t.Fatalf("%v", e.status(t)["update"])
	}
	creates := 0
	for _, c := range e.f.log() {
		if strings.HasPrefix(c, "POST /containers/create") {
			creates++
		}
	}
	if creates != 5 {
		t.Fatalf("the second request must not have started another update: %d creates", creates)
	}
}

func TestApplyRacingRequestsStartExactlyOne(t *testing.T) {
	e := newUpdEnv(t)
	var wg sync.WaitGroup
	codes := make(chan int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, _ := e.apply(t, nil)
			codes <- c
		}()
	}
	wg.Wait()
	close(codes)
	ok := 0
	for c := range codes {
		if c == 202 {
			ok++
		}
	}
	e.finish(t)
	if ok != 1 {
		t.Fatalf("%d requests were accepted", ok)
	}
}

func TestForeignImagesInManifestRejected(t *testing.T) {
	e := newUpdEnv(t)
	for name, mut := range map[string]func(m map[string]any){
		"docker hub": func(m map[string]any) {
			m["images"].(map[string]any)["agent"].(map[string]any)["image"] = "docker.io/evil/agent"
		},
		"prefix trick": func(m map[string]any) {
			m["images"].(map[string]any)["agent"].(map[string]any)["image"] = "ghcr.io/hasangenc0evil/bordo-agent"
		},
		"other bordo": func(m map[string]any) {
			m["images"].(map[string]any)["agent"].(map[string]any)["image"] = release.ImagePrefix + "bordod"
		},
		"bad digest": func(m map[string]any) {
			m["images"].(map[string]any)["bordod"].(map[string]any)["digest"] = "sha256:short"
		},
	} {
		m := goodRelease()
		mut(m)
		e.rel.set(m)
		e.s.upd.cachedAt = time.Time{}
		if code, out := e.apply(t, nil); code != 502 {
			t.Errorf("%s: %d %v", name, code, out)
		}
		if st := e.status(t); st["manifest_error"] == nil || st["update_available"] != false {
			t.Errorf("%s: status %v", name, st)
		}
	}
	if len(e.f.mutations()) != 0 {
		t.Fatalf("a hostile manifest caused Docker changes: %v", e.f.mutations())
	}
	if e.phase(t) != "idle" {
		t.Fatal("state not restored")
	}
}

func TestPullRefusesForeignImageEvenIfAskedDirectly(t *testing.T) {
	e := newUpdEnv(t)
	if _, err := e.s.pull(t.Context(), release.Image{Image: "docker.io/library/alpine", Tag: "latest"}); err == nil {
		t.Fatal("pulled a foreign image")
	}
	if len(e.f.log()) != 0 {
		t.Fatalf("Docker was called: %v", e.f.log())
	}
}

func TestBadManifestRejected(t *testing.T) {
	e := newUpdEnv(t)
	for name, set := range map[string]func(){
		"junk":      func() { e.rel.mu.Lock(); e.rel.body = []byte("<html>"); e.rel.mu.Unlock() },
		"schema 2":  func() { m := goodRelease(); m["schema"] = 2; e.rel.set(m) },
		"no images": func() { m := goodRelease(); delete(m, "images"); e.rel.set(m) },
		"http 500":  func() { e.rel.mu.Lock(); e.rel.code = 500; e.rel.mu.Unlock() },
	} {
		set()
		e.s.upd.cachedAt = time.Time{}
		if code, out := e.apply(t, nil); code != 502 {
			t.Errorf("%s: %d %v", name, code, out)
		}
	}
	if len(e.f.mutations()) != 0 {
		t.Fatalf("%v", e.f.mutations())
	}
}

func TestManifestIsCached(t *testing.T) {
	e := newUpdEnv(t)
	for i := 0; i < 5; i++ {
		e.status(t)
	}
	e.rel.mu.Lock()
	hits := e.rel.hits
	e.rel.mu.Unlock()
	if hits != 1 {
		t.Fatalf("polling status fetched the manifest %d times", hits)
	}
}

func TestApplyVersionGuard(t *testing.T) {
	e := newUpdEnv(t)
	if code, out := e.apply(t, map[string]string{"version": "v1.3.9"}); code != 409 || !strings.Contains(out["error"].(string), "v1.4.0") {
		t.Fatalf("%d %v", code, out)
	}
	if code, _ := e.apply(t, `{"version":"v1.4.0","extra":1}`); code != 400 {
		t.Fatalf("unknown fields: %d", code)
	}
	if len(e.f.mutations()) != 0 {
		t.Fatal("refused requests changed something")
	}
}

func TestSupervisorTooOldRefuses(t *testing.T) {
	e := newUpdEnv(t)
	old := Version
	Version = "v0.9.0"
	defer func() { Version = old }()
	m := goodRelease()
	m["min_supervisor"] = "v1.2.0"
	e.rel.set(m)
	st := e.status(t)
	if st["supervisor_ok"] != false || !strings.Contains(st["supervisor_message"].(string), "bordo-supervisor") {
		t.Fatalf("%v", st)
	}
	if code, out := e.apply(t, nil); code != 409 || !strings.Contains(out["error"].(string), "v1.2.0") {
		t.Fatalf("%d %v", code, out)
	}
	if len(e.f.mutations()) != 0 {
		t.Fatal("changed something")
	}
	Version = "v1.2.0"
	if code, _ := e.apply(t, nil); code != 202 {
		t.Fatalf("an equal supervisor version is enough: %d", code)
	}
	e.finish(t)
}

func TestPullFailureChangesNothing(t *testing.T) {
	e := newUpdEnv(t)
	e.f.mu.Lock()
	e.f.failPull[release.ImagePrefix+"bordo-agent"] = true
	e.f.mu.Unlock()
	before := map[string]string{}
	for _, c := range release.Components {
		before[c.Service] = e.f.service(c.Service).id
	}
	e.apply(t, nil)
	e.finish(t)
	u := e.status(t)["update"].(map[string]any)
	if u["phase"] != "failed" || !strings.Contains(u["message"].(string), "nothing was changed") {
		t.Fatalf("%v", u)
	}
	for _, c := range release.Components {
		if e.f.service(c.Service).id != before[c.Service] {
			t.Errorf("%s was touched", c.Service)
		}
	}
	for _, c := range e.f.mutations() {
		if !strings.HasPrefix(c, "POST /images/create") {
			t.Errorf("unexpected change %s", c)
		}
	}
	// A later attempt works.
	e.f.mu.Lock()
	delete(e.f.failPull, release.ImagePrefix+"bordo-agent")
	e.f.mu.Unlock()
	if code, _ := e.apply(t, nil); code != 202 {
		t.Fatalf("retry: %d", code)
	}
	e.finish(t)
	if e.phase(t) != "succeeded" {
		t.Fatalf("%v", e.status(t)["update"])
	}
}

func TestCreateFailureRestoresTheService(t *testing.T) {
	e := newUpdEnv(t)
	e.f.mu.Lock()
	e.f.failCreate[sha("new-bordo-console")] = false
	e.f.failCreate[sha("new-console")] = true
	e.f.mu.Unlock()
	e.apply(t, nil)
	e.finish(t)
	u := e.status(t)["update"].(map[string]any)
	if u["phase"] != "rolled_back" || !strings.Contains(u["message"].(string), "bordo-console") {
		t.Fatalf("%v", u)
	}
	for _, comp := range release.Components {
		c := e.f.service(comp.Service)
		if c.image != sha("old-"+comp.Key) || !c.running || c.name != "bordo-"+comp.Service+"-1" || e.f.count(comp.Service) != 1 {
			t.Errorf("%s: %+v (%d)", comp.Service, c, e.f.count(comp.Service))
		}
	}
}

func TestManualRollback(t *testing.T) {
	e := newUpdEnv(t)
	if code, out := e.do(t, "POST", "/update/rollback"); code != 409 || !strings.Contains(out["error"].(string), "no previous version") {
		t.Fatalf("fresh stack: %d %v", code, out)
	}
	e.apply(t, nil)
	e.finish(t)
	if code, out := e.do(t, "POST", "/update/rollback"); code != 202 {
		t.Fatalf("%d %v", code, out)
	}
	e.finish(t)
	st := e.status(t)
	if u := st["update"].(map[string]any); u["phase"] != "rolled_back" || u["kind"] != "rollback" {
		t.Fatalf("%v", u)
	}
	for _, comp := range release.Components {
		c := e.f.service(comp.Service)
		if c.image != sha("old-"+comp.Key) || !c.running || e.f.count(comp.Service) != 1 {
			t.Errorf("%s: %+v", comp.Service, c)
		}
		// The image it came from is recorded, so a second rollback goes forward again.
		if c.labels[labelPrevImage] != sha("new-"+comp.Key) {
			t.Errorf("%s label %v", comp.Service, c.labels)
		}
	}
	if st["update_available"] != true {
		t.Fatal("after a rollback the update is offered again")
	}
}

func TestManualRollbackSkipsPrunedImages(t *testing.T) {
	e := newUpdEnv(t)
	e.apply(t, nil)
	e.finish(t)
	e.f.mu.Lock()
	for _, c := range release.Components {
		if c.Key != "bordod" {
			delete(e.f.images, sha("old-"+c.Key))
		}
	}
	e.f.mu.Unlock()
	if code, out := e.do(t, "POST", "/update/rollback"); code != 202 || len(out["rolling_back"].([]any)) != 1 {
		t.Fatalf("%d %v", code, out)
	}
	e.finish(t)
}

func TestDockerDownDuringStatusAndApply(t *testing.T) {
	s, err := New(Config{Token: testToken, SocketPath: "/tmp/no-such.sock", Project: "bordo"})
	if err != nil {
		t.Fatal(err)
	}
	rel := &fakeReleases{}
	rel.set(goodRelease())
	rs := httptest.NewServer(rel)
	defer rs.Close()
	s.upd.manifestURL, s.upd.hc = rs.URL, rs.Client()
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	if code, _ := do(t, ts, "GET", "/update/status", testToken, nil); code != 502 {
		t.Errorf("status: %d", code)
	}
	if code, _ := do(t, ts, "POST", "/update/apply", testToken, nil); code != 502 {
		t.Errorf("apply: %d", code)
	}
	if code, _ := do(t, ts, "POST", "/update/apply", testToken, nil); code == 409 {
		t.Error("the single-flight lock leaked after a failed start")
	}
}

func TestServiceWithoutHealthCheckMustSettle(t *testing.T) {
	e := newUpdEnv(t)
	e.s.upd.settle, e.s.upd.timeout = time.Hour, 60*time.Millisecond
	e.apply(t, nil)
	e.finish(t)
	st := e.status(t)
	u := st["update"].(map[string]any)
	// bordod has a Docker health check and passes; the sandbox has none and has not yet run long enough.
	if u["phase"] != "rolled_back" || steps(st)["bordo-sandbox"] != "rolled_back" || !strings.Contains(u["message"].(string), "bordo-sandbox") {
		t.Fatalf("%v", u)
	}
}

func TestManifestSurvivesOneFailedFetchAndKeepsTheLastGoodOne(t *testing.T) {
	manifestRetryWait = 0
	t.Cleanup(func() { manifestRetryWait = 2 * time.Second })
	e := newUpdEnv(t)
	if st := e.status(t); st["latest_version"] != "v1.4.0" {
		t.Fatalf("first load: %v", st)
	}
	// The release server goes away and the cache has expired: the last good release is still served.
	e.rel.mu.Lock()
	e.rel.code = 503
	e.rel.mu.Unlock()
	e.s.upd.mu.Lock()
	e.s.upd.cachedAt = time.Now().Add(-time.Hour)
	e.s.upd.mu.Unlock()
	st := e.status(t)
	if st["latest_version"] != "v1.4.0" || st["manifest_error"] != nil {
		t.Fatalf("a failed fetch should fall back to the last good release, got %v", st)
	}
}

func TestManifestFailureBeforeAnyGoodLoadIsReportedAndShortLived(t *testing.T) {
	manifestRetryWait = 0
	t.Cleanup(func() { manifestRetryWait = 2 * time.Second })
	e := newUpdEnv(t)
	e.rel.mu.Lock()
	e.rel.code = 503
	e.rel.mu.Unlock()
	if st := e.status(t); st["manifest_error"] == nil {
		t.Fatalf("with nothing loaded yet the error must be shown: %v", st)
	}
	// The error is remembered for seconds, not the whole manifest TTL.
	e.rel.set(goodRelease())
	e.s.upd.mu.Lock()
	e.s.upd.cachedAt = time.Now().Add(-manifestErrTTL - time.Second)
	e.s.upd.mu.Unlock()
	if st := e.status(t); st["manifest_error"] != nil || st["latest_version"] != "v1.4.0" {
		t.Fatalf("after the error TTL the release server is asked again: %v", st)
	}
}
