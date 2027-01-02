package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/release"
)

// Version is this supervisor's own version, set at build time (-ldflags "-X .../supervisor.Version=v1.4.0").
// "dev" (an unversioned build) is never refused by a release's min_supervisor.
var Version = "dev"

const manifestTTL = time.Minute

// Update phases, as reported to the phone.
const (
	phaseIdle        = "idle"
	phasePulling     = "pulling"
	phaseUpdating    = "updating"
	phaseVerifying   = "verifying"
	phaseRollingBack = "rolling_back"
	phaseSucceeded   = "succeeded"
	phaseRolledBack  = "rolled_back"
	phaseFailed      = "failed"
)

// StepState is one service's progress in the running or last update.
type StepState struct {
	Service string `json:"service"`
	Status  string `json:"status"` // pending, pulled, updating, verifying, done, failed, rolled_back
	Error   string `json:"error,omitempty"`
}

// UpdateState is the progress of the running (or last finished) update or rollback.
type UpdateState struct {
	Phase         string      `json:"phase"`
	Kind          string      `json:"kind,omitempty"` // update or rollback
	TargetVersion string      `json:"target_version,omitempty"`
	StartedAt     *time.Time  `json:"started_at,omitempty"`
	FinishedAt    *time.Time  `json:"finished_at,omitempty"`
	Message       string      `json:"message,omitempty"`
	Steps         []StepState `json:"steps"`
}

// updater holds the update state and the single-flight lock. Only one update or rollback runs at a
// time: two would fight over the same containers.
type updater struct {
	mu    sync.Mutex
	busy  bool
	state UpdateState

	manifestURL string
	hc          *http.Client
	probe       *http.Client
	healthURLs  map[string]string
	timeout     time.Duration
	poll        time.Duration
	settle      time.Duration

	cached   *release.Manifest
	cachedAt time.Time
	cacheErr string
	// lastGood is the newest manifest that loaded, served when a later fetch fails.
	lastGood *release.Manifest
}

func newUpdater(cfg Config) *updater {
	u := &updater{
		state:       UpdateState{Phase: phaseIdle, Steps: []StepState{}},
		manifestURL: release.ManifestURL,
		hc:          release.NewClient(),
		probe:       &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		healthURLs:  map[string]string{},
		timeout:     cfg.HealthTimeout,
		poll:        cfg.HealthPoll,
		settle:      cfg.Settle,
	}
	if u.timeout <= 0 {
		u.timeout = 120 * time.Second
	}
	if u.poll <= 0 {
		u.poll = 2 * time.Second
	}
	if u.settle <= 0 {
		u.settle = 8 * time.Second
	}
	for svc, env := range map[string]string{"bordod": "BORDO_UPDATE_HEALTH_BORDOD_URL", "bordo-agent": "BORDO_UPDATE_HEALTH_AGENT_URL"} {
		if v := os.Getenv(env); v != "" {
			u.healthURLs[svc] = v
		}
	}
	for svc, v := range cfg.HealthURLs {
		u.healthURLs[svc] = v
	}
	return u
}

func (s *Server) updateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /update/status", s.auth(s.handleUpdateStatus))
	mux.HandleFunc("POST /update/apply", s.auth(s.handleUpdateApply))
	mux.HandleFunc("POST /update/rollback", s.auth(s.handleUpdateRollback))
}

// ---- state helpers ----

func (s *Server) snapshot() UpdateState {
	s.upd.mu.Lock()
	defer s.upd.mu.Unlock()
	st := s.upd.state
	st.Steps = append([]StepState{}, st.Steps...)
	return st
}

func (s *Server) setPhase(phase, msg string) {
	s.upd.mu.Lock()
	s.upd.state.Phase, s.upd.state.Message = phase, msg
	s.upd.mu.Unlock()
}

func (s *Server) setStep(service, status, errMsg string) {
	s.upd.mu.Lock()
	defer s.upd.mu.Unlock()
	for i := range s.upd.state.Steps {
		if s.upd.state.Steps[i].Service == service {
			s.upd.state.Steps[i].Status, s.upd.state.Steps[i].Error = status, errMsg
			return
		}
	}
}

// begin takes the single-flight lock and starts a fresh state.
func (s *Server) begin(kind, target string, services []string) bool {
	s.upd.mu.Lock()
	defer s.upd.mu.Unlock()
	if s.upd.busy {
		return false
	}
	now := s.now()
	steps := make([]StepState, len(services))
	for i, svc := range services {
		steps[i] = StepState{Service: svc, Status: "pending"}
	}
	s.upd.busy = true
	s.upd.state = UpdateState{Phase: phasePulling, Kind: kind, TargetVersion: target, StartedAt: &now, Steps: steps}
	return true
}

func (s *Server) finish(phase, msg string) {
	s.upd.mu.Lock()
	now := s.now()
	s.upd.state.Phase, s.upd.state.Message, s.upd.state.FinishedAt = phase, msg, &now
	s.upd.busy = false
	s.upd.mu.Unlock()
}

// abandon gives the lock back and restores the previous state (the request was refused early).
func (s *Server) abandon(prev UpdateState) {
	s.upd.mu.Lock()
	s.upd.state, s.upd.busy = prev, false
	s.upd.mu.Unlock()
}

func errJSON(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// ---- manifest ----

// manifestErrTTL is how long a failed fetch is remembered. A release server that was unreachable for
// a moment (the network coming back after a restart) must not be reported for a whole minute.
const manifestErrTTL = 10 * time.Second

// manifestRetryWait is the pause before the one retry. A variable so tests do not wait.
var manifestRetryWait = 2 * time.Second

func (s *Server) manifest(ctx context.Context, fresh bool) (*release.Manifest, error) {
	s.upd.mu.Lock()
	if !fresh && !s.upd.cachedAt.IsZero() {
		ttl := manifestTTL
		if s.upd.cacheErr != "" {
			ttl = manifestErrTTL
		}
		if s.upd.cachedAt.Add(ttl).After(s.now()) {
			m, e := s.upd.cached, s.upd.cacheErr
			s.upd.mu.Unlock()
			if e != "" {
				return nil, errors.New(e)
			}
			return m, nil
		}
	}
	s.upd.mu.Unlock()
	m, err := release.Fetch(ctx, s.upd.hc, s.upd.manifestURL)
	if err != nil && ctx.Err() == nil {
		// One more try: the first request after a restart often fails while DNS and routes settle.
		time.Sleep(manifestRetryWait)
		m, err = release.Fetch(ctx, s.upd.hc, s.upd.manifestURL)
	}
	s.upd.mu.Lock()
	defer s.upd.mu.Unlock()
	if err != nil {
		// Keep the last manifest that did load: a release that was known a minute ago is still the
		// release, and "could not look for a new version" on a server that just looked is noise.
		if s.upd.lastGood != nil && !fresh {
			s.upd.cached, s.upd.cachedAt, s.upd.cacheErr = s.upd.lastGood, s.now(), ""
			return s.upd.lastGood, nil
		}
		s.upd.cached, s.upd.cachedAt, s.upd.cacheErr = nil, s.now(), err.Error()
		return nil, err
	}
	s.upd.cached, s.upd.cachedAt, s.upd.cacheErr, s.upd.lastGood = m, s.now(), "", m
	return m, nil
}

// supervisorOK reports whether this supervisor is new enough for the release.
func supervisorOK(m *release.Manifest) bool {
	if Version == "dev" {
		return true
	}
	c, err := release.CompareVersions(Version, m.MinSupervisor)
	return err == nil && c >= 0
}

// ---- GET /update/status ----

// ServiceUpdate compares one service's running image with the release.
type ServiceUpdate struct {
	Name         string `json:"name"`
	State        string `json:"state"`
	RunningImage string `json:"running_image,omitempty"`
	TargetImage  string `json:"target_image,omitempty"`
	UpToDate     bool   `json:"up_to_date"`
}

func (s *Server) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	project, err := s.projectName(ctx)
	if err != nil {
		errJSON(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	m, merr := s.manifest(ctx, false)
	out := map[string]any{"supervisor_version": Version, "update": s.snapshot()}
	if merr != nil {
		out["manifest_error"] = merr.Error()
	} else {
		out["latest_version"] = m.Version
		out["supervisor_ok"] = supervisorOK(m)
		if !supervisorOK(m) {
			out["supervisor_message"] = "this release needs supervisor " + m.MinSupervisor + " or newer: run 'docker compose pull bordo-supervisor && docker compose up -d bordo-supervisor' on the server once"
		}
	}
	services := []ServiceUpdate{}
	available, canRollback, current := false, false, ""
	for _, comp := range release.Components {
		c, err := s.find(ctx, project, comp.Service)
		if err != nil {
			errJSON(w, http.StatusBadGateway, err.Error())
			return
		}
		su := ServiceUpdate{Name: comp.Service, State: "absent"}
		if c == nil {
			services = append(services, su)
			continue
		}
		su.State = c.State
		in, err := s.inspectContainer(ctx, c.ID)
		if err != nil {
			errJSON(w, http.StatusBadGateway, err.Error())
			return
		}
		su.RunningImage, _ = in.Config["Image"].(string)
		img, ierr := s.inspectImage(ctx, in.Image)
		if p := in.labels()[labelPrevImage]; release.ImageID(p) {
			if _, err := s.inspectImage(ctx, p); err == nil {
				canRollback = true
			}
		}
		if comp.Key == "bordod" {
			// An update records the release it applied on the container. An image pulled as :latest
			// carries no version tag, so a fresh server has no other way to know its version.
			if v := in.labels()[labelVersion]; v != "" {
				current = v
			} else if ierr == nil {
				current = img.version()
			}
		}
		if m != nil {
			t := m.Images[comp.Key]
			su.TargetImage = t.Ref()
			su.UpToDate = ierr == nil && img.matches(t)
			if !su.UpToDate {
				available = true
			}
		}
		services = append(services, su)
	}
	out["services"] = services
	out["current_version"] = current
	out["update_available"] = available && merr == nil
	out["can_rollback"] = canRollback
	writeJSON(w, http.StatusOK, out)
}

// ---- POST /update/apply ----

func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		// Version, when set, must be the release the phone is showing: a newer one published since
		// is not applied behind the owner's back.
		Version string `json:"version"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		errJSON(w, http.StatusBadRequest, "invalid request body")
		return
	}
	prev := s.snapshot()
	if !s.begin("update", "", nil) {
		errJSON(w, http.StatusConflict, "an update is already running")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	refuse := func(code int, msg string) {
		s.abandon(prev)
		errJSON(w, code, msg)
	}
	m, err := s.manifest(ctx, true)
	if err != nil {
		refuse(http.StatusBadGateway, "could not get the release manifest: "+err.Error())
		return
	}
	if req.Version != "" && req.Version != m.Version {
		refuse(http.StatusConflict, fmt.Sprintf("the latest release is %s, not %s: check again", m.Version, req.Version))
		return
	}
	if !supervisorOK(m) {
		refuse(http.StatusConflict, "this release needs supervisor "+m.MinSupervisor+" or newer: run 'docker compose pull bordo-supervisor && docker compose up -d bordo-supervisor' on the server once")
		return
	}
	project, err := s.projectName(ctx)
	if err != nil {
		refuse(http.StatusServiceUnavailable, err.Error())
		return
	}
	var plan []release.Component
	for _, comp := range release.Components {
		c, err := s.find(ctx, project, comp.Service)
		if err != nil {
			refuse(http.StatusBadGateway, err.Error())
			return
		}
		if c == nil {
			if comp.Key == "bordod" || comp.Key == "agent" {
				refuse(http.StatusConflict, "no container for "+comp.Service+": the stack must be running to be updated")
				return
			}
			continue // an optional part (cloudflared, the sandbox) that is not part of this install
		}
		in, err := s.inspectContainer(ctx, c.ID)
		if err != nil {
			refuse(http.StatusBadGateway, err.Error())
			return
		}
		if img, err := s.inspectImage(ctx, in.Image); err == nil && img.matches(m.Images[comp.Key]) {
			continue
		}
		plan = append(plan, comp)
	}
	if len(plan) == 0 {
		refuse(http.StatusConflict, "everything is already up to date")
		return
	}
	names := make([]string, len(plan))
	for i, p := range plan {
		names[i] = p.Service
	}
	s.upd.mu.Lock()
	s.upd.state.TargetVersion = m.Version
	s.upd.state.Steps = make([]StepState, len(names))
	for i, n := range names {
		s.upd.state.Steps[i] = StepState{Service: n, Status: "pending"}
	}
	s.upd.mu.Unlock()

	writeJSON(w, http.StatusAccepted, map[string]any{"updating": names, "version": m.Version})
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.runUpdate(project, m, plan)
	}()
}

func (s *Server) runUpdate(project string, m *release.Manifest, plan []release.Component) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	s.log.Info("update started", "version", m.Version)

	// Pull everything before stopping anything: a bad network or registry must cost nothing.
	s.setPhase(phasePulling, "downloading "+m.Version)
	for _, comp := range plan {
		if _, err := s.pull(ctx, m.Images[comp.Key]); err != nil {
			s.setStep(comp.Service, "failed", err.Error())
			s.log.Error("update pull failed", "service", comp.Service, "error", err)
			s.finish(phaseFailed, "nothing was changed: "+err.Error())
			return
		}
		s.setStep(comp.Service, "pulled", "")
	}

	s.setPhase(phaseUpdating, "restarting services on "+m.Version)
	prev := map[string]string{} // service -> image ID it ran before
	var failure error
	for _, comp := range plan {
		s.setStep(comp.Service, "updating", "")
		old, err := s.recreate(ctx, project, comp.Service, m.Images[comp.Key].Ref(), m.Version)
		if err != nil {
			s.setStep(comp.Service, "failed", err.Error())
			failure = fmt.Errorf("%s: %w", comp.Service, err)
			break
		}
		prev[comp.Service] = old
		s.setStep(comp.Service, "verifying", "")
		s.setPhase(phaseVerifying, "checking "+comp.Service)
		if err := s.waitHealthy(ctx, project, comp.Service); err != nil {
			s.setStep(comp.Service, "failed", err.Error())
			failure = fmt.Errorf("%s: %w", comp.Service, err)
			break
		}
		s.setStep(comp.Service, "done", "")
		s.setPhase(phaseUpdating, "restarting services on "+m.Version)
	}
	if failure == nil {
		// The stack as a whole: a later service can break an earlier one.
		s.setPhase(phaseVerifying, "checking the whole stack")
		for _, svc := range []string{"bordod", "bordo-agent"} {
			if err := s.waitHealthy(ctx, project, svc); err != nil {
				failure = fmt.Errorf("%s: %w", svc, err)
				break
			}
		}
	}
	if failure == nil {
		s.log.Info("update finished", "version", m.Version)
		s.finish(phaseSucceeded, "running "+m.Version)
		return
	}

	s.log.Error("update failed, rolling back", "error", failure)
	s.setPhase(phaseRollingBack, "going back to the previous version: "+failure.Error())
	var bad []string
	for _, comp := range plan {
		id, touched := prev[comp.Service]
		if !touched {
			continue // never reached, or its recreate failed and undid itself: still on the old image
		}
		if _, err := s.recreate(ctx, project, comp.Service, id, "rollback"); err != nil {
			bad = append(bad, comp.Service)
			s.setStep(comp.Service, "failed", "rollback: "+err.Error())
			continue
		}
		if err := s.waitHealthy(ctx, project, comp.Service); err != nil {
			bad = append(bad, comp.Service)
			s.setStep(comp.Service, "failed", "rollback: "+err.Error())
			continue
		}
		s.setStep(comp.Service, "rolled_back", "")
	}
	if len(bad) > 0 {
		s.finish(phaseFailed, "the update failed ("+failure.Error()+") and rolling back "+strings.Join(bad, ", ")+" did not work: check the server")
		return
	}
	s.finish(phaseRolledBack, "the update failed and the previous version is running again: "+failure.Error())
}

// ---- POST /update/rollback ----

func (s *Server) handleUpdateRollback(w http.ResponseWriter, r *http.Request) {
	prev := s.snapshot()
	if !s.begin("rollback", "", nil) {
		errJSON(w, http.StatusConflict, "an update is already running")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	refuse := func(code int, msg string) {
		s.abandon(prev)
		errJSON(w, code, msg)
	}
	project, err := s.projectName(ctx)
	if err != nil {
		refuse(http.StatusServiceUnavailable, err.Error())
		return
	}
	type target struct {
		comp release.Component
		id   string
	}
	var plan []target
	for _, comp := range release.Components {
		c, err := s.find(ctx, project, comp.Service)
		if err != nil {
			refuse(http.StatusBadGateway, err.Error())
			return
		}
		if c == nil {
			continue
		}
		in, err := s.inspectContainer(ctx, c.ID)
		if err != nil {
			refuse(http.StatusBadGateway, err.Error())
			return
		}
		id := in.labels()[labelPrevImage]
		if !release.ImageID(id) || id == in.Image {
			continue
		}
		if _, err := s.inspectImage(ctx, id); err != nil {
			continue // the old image was pruned: it cannot be restored
		}
		plan = append(plan, target{comp, id})
	}
	if len(plan) == 0 {
		refuse(http.StatusConflict, "there is no previous version to go back to")
		return
	}
	names := make([]string, len(plan))
	for i, p := range plan {
		names[i] = p.comp.Service
	}
	s.upd.mu.Lock()
	s.upd.state.Phase = phaseRollingBack
	s.upd.state.Steps = make([]StepState, len(names))
	for i, n := range names {
		s.upd.state.Steps[i] = StepState{Service: n, Status: "pending"}
	}
	s.upd.mu.Unlock()
	writeJSON(w, http.StatusAccepted, map[string]any{"rolling_back": names})
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		bg, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		s.log.Info("rollback started")
		var bad []string
		for _, t := range plan {
			s.setStep(t.comp.Service, "updating", "")
			// The label on the replacement records the image it replaced, so a second rollback goes forward again.
			if _, err := s.recreate(bg, project, t.comp.Service, t.id, "rollback"); err != nil {
				bad = append(bad, t.comp.Service)
				s.setStep(t.comp.Service, "failed", err.Error())
				continue
			}
			if err := s.waitHealthy(bg, project, t.comp.Service); err != nil {
				bad = append(bad, t.comp.Service)
				s.setStep(t.comp.Service, "failed", err.Error())
				continue
			}
			s.setStep(t.comp.Service, "rolled_back", "")
		}
		if len(bad) > 0 {
			s.finish(phaseFailed, "rolling back "+strings.Join(bad, ", ")+" did not work: check the server")
			return
		}
		s.finish(phaseRolledBack, "the previous version is running again")
	}()
}

// ---- health ----

// waitHealthy waits for a service's current container to be healthy: by its Docker health check when
// it has one, otherwise by running for the settle time without restarting. When a /healthz URL is
// configured for the service it must answer 200 too.
func (s *Server) waitHealthy(ctx context.Context, project, service string) error {
	deadline := s.now().Add(s.upd.timeout)
	for {
		ok, fatal, why := s.containerHealthy(ctx, project, service)
		if fatal != "" {
			return errors.New(fatal)
		}
		if ok {
			if u := s.upd.healthURLs[service]; u != "" {
				if why = s.probeURL(ctx, u); why == "" {
					return nil
				}
			} else {
				return nil
			}
		}
		if s.now().After(deadline) {
			return fmt.Errorf("not healthy after %s (%s)", s.upd.timeout.Round(time.Second), why)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.upd.poll):
		}
	}
}

// containerHealthy returns ok, or fatal text when waiting longer cannot help.
func (s *Server) containerHealthy(ctx context.Context, project, service string) (ok bool, fatal, why string) {
	c, err := s.find(ctx, project, service)
	if err != nil {
		return false, "", err.Error()
	}
	if c == nil {
		return false, "the container is gone", ""
	}
	in, err := s.inspectContainer(ctx, c.ID)
	if err != nil {
		return false, "", err.Error()
	}
	switch {
	case in.State.Status == "exited" || in.State.Status == "dead":
		return false, "the container stopped", ""
	case in.State.Health != nil && in.State.Health.Status == "unhealthy":
		return false, "its health check failed", ""
	case in.State.Health != nil:
		return in.State.Health.Status == "healthy", "", "health check " + in.State.Health.Status
	case in.RestartCount > 0:
		return false, "the container keeps restarting", ""
	case !in.State.Running:
		return false, "", "not running yet"
	}
	t, err := time.Parse(time.RFC3339Nano, in.State.StartedAt)
	if err != nil || s.now().Sub(t) < s.upd.settle {
		return false, "", "starting"
	}
	return true, "", ""
}

func (s *Server) probeURL(ctx context.Context, u string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "bad health URL"
	}
	resp, err := s.upd.probe.Do(req)
	if err != nil {
		return "healthz did not answer"
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("healthz answered %d", resp.StatusCode)
	}
	return ""
}
