package tools

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/vault"
)

// The service tools give an app a database or object storage without the user ever seeing a
// credential. A service is created at a provider (Neon, Cloudflare R2) with an API key that stays in
// this process; what the provider hands back (a connection string, S3 keys) goes into an encrypted
// vault file and is copied to the control plane as the project's secrets, which the control plane
// turns into environment variables of the project's next deployment. The model gets names and ids
// back, never a value: a credential in a tool result would end up in the transcript.

const (
	kindPostgres = "postgres"
	kindObject   = "object_storage"

	servicesFile      = "services.json"
	servicesVaultFile = "services.vault.enc"
)

var (
	serviceNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`)
	envNames      = map[string][]string{
		kindPostgres: {"DATABASE_URL"},
		kindObject:   {"S3_ENDPOINT", "S3_ACCESS_KEY_ID", "S3_SECRET_ACCESS_KEY", "S3_BUCKET", "S3_REGION"},
	}
)

// serviceRecord is what the agent remembers about a service. It holds no secret: the credentials live
// in the vault under the record's id.
type serviceRecord struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Name     string   `json:"name"`
	Provider string   `json:"provider"`
	RemoteID string   `json:"remote_id"`          // Neon project id, or the R2 bucket name
	Account  string   `json:"account,omitempty"`  // Cloudflare account id
	TokenID  string   `json:"token_id,omitempty"` // Cloudflare API token behind the S3 keys
	Created  string   `json:"created_at"`
	Bound    []string `json:"bound,omitempty"` // project ids whose next deploy carries this service's env
}

type serviceState struct {
	Services []*serviceRecord `json:"services"`
}

// services is the shared state behind the service tools.
type services struct {
	cp   *CPClient
	cf   *cfClient
	neon *neonClient

	path string
	vlt  *vault.Vault
	verr error
	mu   sync.Mutex
}

// newServices opens the service state under home. A vault that cannot be opened (no BORDO_TOKEN) is
// reported when a service would be created, not at startup, so the other tools keep working.
func newServices(cp *CPClient, cf *cfClient, neon *neonClient, home, secret string) *services {
	s := &services{cp: cp, cf: cf, neon: neon, path: filepath.Join(home, servicesFile)}
	// A separate vault file from the integrations' one: two Vault values on one file would overwrite
	// each other's entries.
	s.vlt, s.verr = vault.Open(filepath.Join(home, servicesVaultFile), secret)
	return s
}

func bordoHomeDir() string {
	if h := os.Getenv("BORDO_HOME"); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".bordo")
}

func (s *services) load() (*serviceState, error) {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return &serviceState{}, nil
	}
	if err != nil {
		return nil, err
	}
	var st serviceState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("the services file is damaged: %w", err)
	}
	return &st, nil
}

func (s *services) save(st *serviceState) error {
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (st *serviceState) find(ref string) []*serviceRecord {
	var out []*serviceRecord
	for _, r := range st.Services {
		if r.ID == ref || r.Name == ref {
			out = append(out, r)
		}
	}
	return out
}

func vaultKey(id string) string { return "service:" + id }

func newServiceID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "svc-" + hex.EncodeToString(b)
}

// view is the model-facing description of a service: names only.
func (r *serviceRecord) view() map[string]any {
	bound := r.Bound
	if bound == nil {
		bound = []string{}
	}
	return map[string]any{
		"id": r.ID, "kind": r.Kind, "name": r.Name, "provider": r.Provider,
		"env_vars": envNames[r.Kind], "bound_projects": bound, "created_at": r.Created,
	}
}

const envUsage = "The app reads these from its process environment at runtime (for Postgres, DATABASE_URL is a standard connection string; " +
	"for object storage, S3_ENDPOINT, S3_ACCESS_KEY_ID, S3_SECRET_ACCESS_KEY, S3_BUCKET and S3_REGION work with any S3 SDK, with path-style addressing). " +
	"Use a service instead of a local SQLite file or local disk whenever data must survive a redeploy or the app runs in more than one region. " +
	"Never print, log, echo or write these values into code, files or commits: refer to them only by name."

// ---- provisioning ----

func (s *services) provision(ctx context.Context, p map[string]any) (any, error) {
	kind := str(p, "kind")
	name := strings.ToLower(strings.TrimSpace(str(p, "name")))
	if kind != kindPostgres && kind != kindObject {
		return nil, fmt.Errorf("kind must be %q or %q", kindPostgres, kindObject)
	}
	if !serviceNameRE.MatchString(name) {
		return nil, errors.New("name must be 3-40 characters: lowercase letters, digits and hyphens, starting and ending with a letter or digit")
	}
	project := str(p, "project")

	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.load()
	if err != nil {
		return nil, err
	}
	var rec *serviceRecord
	status := "exists"
	for _, r := range st.Services {
		if r.Kind == kind && r.Name == name {
			rec = r
		}
	}
	if rec == nil {
		if s.verr != nil {
			return nil, fmt.Errorf("credentials cannot be stored on this server, so nothing was created: %v", s.verr)
		}
		// Fail on a missing provider key before anything is created.
		if kind == kindPostgres && s.neon.key == "" {
			return nil, errors.New(neonMissingKey)
		}
		if kind == kindObject && !s.cf.connected() {
			return nil, errors.New(cfMissingToken + " (object storage also needs Account > Workers R2 Storage > Edit and Account > API Tokens > Edit)")
		}
		rec = &serviceRecord{ID: newServiceID(), Kind: kind, Name: name, Created: time.Now().UTC().Format(time.RFC3339)}
		var env map[string]string
		if kind == kindPostgres {
			env, err = s.createPostgres(ctx, rec)
		} else {
			env, err = s.createBucket(ctx, rec)
		}
		if err != nil {
			return nil, err
		}
		if err := s.vlt.Put(vaultKey(rec.ID), &vault.Credential{Headers: env}); err != nil {
			s.destroyRemote(ctx, rec)
			return nil, errors.New("the service was created but its credentials could not be stored, so it was removed again")
		}
		st.Services = append(st.Services, rec)
		if err := s.save(st); err != nil {
			_ = s.vlt.Delete(vaultKey(rec.ID))
			s.destroyRemote(ctx, rec)
			return nil, fmt.Errorf("could not record the service: %w", err)
		}
		status = "created"
	}
	out := rec.view()
	out["status"] = status
	if project != "" {
		names, err := s.bindLocked(ctx, st, rec, project)
		if err != nil {
			out["bind_error"] = err.Error()
		} else {
			out["bound_env_vars"] = names
			out["bound_projects"] = rec.view()["bound_projects"]
		}
	}
	out["usage"] = envUsage
	out["note"] = "The credentials are stored and never shown. A project gets them as environment variables on its next deploy after service_bind."
	return out, nil
}

func (s *services) createPostgres(ctx context.Context, rec *serviceRecord) (map[string]string, error) {
	remote := "bordo-" + rec.Name
	exists, err := s.neon.projectExists(ctx, remote)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, fmt.Errorf("a Neon project named %q already exists but Bordo has no record of it: pick another name", remote)
	}
	id, uri, err := s.neon.createProject(ctx, remote)
	if err != nil {
		return nil, err
	}
	rec.Provider, rec.RemoteID = "neon", id
	return map[string]string{"DATABASE_URL": uri}, nil
}

func (s *services) createBucket(ctx context.Context, rec *serviceRecord) (map[string]string, error) {
	account, err := s.cf.accountID(ctx)
	if err != nil {
		return nil, err
	}
	bucket := "bordo-" + rec.Name
	if err := s.cf.do(ctx, "POST", "/accounts/"+account+"/r2/buckets", map[string]any{"name": bucket}, nil); err != nil {
		if strings.Contains(err.Error(), "already exists") {
			return nil, fmt.Errorf("an R2 bucket named %q already exists but Bordo has no record of it: pick another name", bucket)
		}
		return nil, err
	}
	rec.Provider, rec.RemoteID, rec.Account = "cloudflare-r2", bucket, account
	id, secret, err := s.cf.bucketKeys(ctx, account, bucket)
	if err != nil {
		_ = s.cf.do(ctx, "DELETE", "/accounts/"+account+"/r2/buckets/"+bucket, nil, nil)
		return nil, err
	}
	rec.TokenID = id
	return map[string]string{
		"S3_ENDPOINT":          "https://" + account + ".r2.cloudflarestorage.com",
		"S3_ACCESS_KEY_ID":     id,
		"S3_SECRET_ACCESS_KEY": secret,
		"S3_BUCKET":            bucket,
		"S3_REGION":            "auto",
	}, nil
}

// destroyRemote removes a service at its provider. A resource that is already gone counts as removed.
func (s *services) destroyRemote(ctx context.Context, rec *serviceRecord) error {
	switch rec.Provider {
	case "neon":
		return s.neon.deleteProject(ctx, rec.RemoteID)
	case "cloudflare-r2":
		if err := s.cf.do(ctx, "DELETE", "/accounts/"+rec.Account+"/r2/buckets/"+rec.RemoteID, nil, nil); err != nil && !goneErr(err) {
			if strings.Contains(strings.ToLower(err.Error()), "not empty") {
				return errors.New("the bucket still holds objects: empty it first, R2 refuses to delete a bucket with files in it")
			}
			return err
		}
		if rec.TokenID != "" {
			if err := s.cf.do(ctx, "DELETE", "/accounts/"+rec.Account+"/tokens/"+rec.TokenID, nil, nil); err != nil && !goneErr(err) {
				return err
			}
		}
	}
	return nil
}

func goneErr(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "not found") || strings.Contains(m, "does not exist") || strings.Contains(m, "no such")
}

// ---- binding ----

// resolveProject maps a project id or exact name to its id through the control plane.
func (s *services) resolveProject(ctx context.Context, ref string) (string, error) {
	raw, err := s.cp.Get(ctx, "/v1/projects/"+url.PathEscape(ref))
	if err != nil {
		return "", fmt.Errorf("project %q not found (use the id or exact name from project_list)", ref)
	}
	var pr struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &pr) != nil || pr.ID == "" {
		return "", fmt.Errorf("project %q not found (use the id or exact name from project_list)", ref)
	}
	return pr.ID, nil
}

// bindLocked copies the service's env into the project's secrets at the control plane. Caller holds mu.
func (s *services) bindLocked(ctx context.Context, st *serviceState, rec *serviceRecord, projectRef string) ([]string, error) {
	pid, err := s.resolveProject(ctx, projectRef)
	if err != nil {
		return nil, err
	}
	// Two services of one kind would write the same variable names.
	for _, other := range st.Services {
		if other.ID != rec.ID && other.Kind == rec.Kind && contains(other.Bound, pid) {
			return nil, fmt.Errorf("project already uses %s %q, which sets the same variables: destroy it first or use that one", rec.Kind, other.Name)
		}
	}
	if s.verr != nil {
		return nil, fmt.Errorf("credentials cannot be read on this server: %v", s.verr)
	}
	cred, err := s.vlt.Get(vaultKey(rec.ID))
	if err != nil {
		return nil, errors.New("the stored credentials for this service cannot be read (the agent's key changed); destroy and provision it again")
	}
	names := make([]string, 0, len(cred.Headers))
	for k := range cred.Headers {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if _, err := s.cp.Post(ctx, "/v1/projects/"+url.PathEscape(pid)+"/secrets", map[string]any{"key": k, "value": cred.Headers[k]}); err != nil {
			// The control plane's error can echo the request; report only that it failed.
			return nil, fmt.Errorf("could not store %s for the project at the control plane", k)
		}
	}
	if !contains(rec.Bound, pid) {
		rec.Bound = append(rec.Bound, pid)
	}
	if err := s.save(st); err != nil {
		return nil, err
	}
	return names, nil
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// ---- tools ----

func serviceProvisionTool(s *services) *Tool {
	return &Tool{
		Name: "service_provision",
		Description: "Give an app a managed database or object storage. kind 'postgres' creates a serverless Postgres database (Neon); " +
			"'object_storage' creates an S3-compatible bucket (Cloudflare R2). Calling it again with the same kind and name returns the existing service instead of creating another. " +
			"The credentials are generated and stored encrypted by Bordo and are NEVER returned to you or the user: this result has only the service id and the environment variable NAMES. " +
			"Pass 'project' to also attach it to that project (same as service_bind); the app receives the variables on its next deploy, so deploy again afterwards. " +
			envUsage + " If the provider is not connected the tool says how to connect it; relay that and do not improvise.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"kind":    map[string]any{"type": "string", "enum": []string{kindPostgres, kindObject}},
				"name":    map[string]any{"type": "string", "description": "Short name, lowercase letters, digits and hyphens (e.g. orders-db)"},
				"project": map[string]any{"type": "string", "description": "Project id or exact name to attach it to (optional)"},
			},
			"required": []string{"kind", "name"},
		},
		CallFn: s.provision,
	}
}

func serviceListTool(s *services) *Tool {
	return &Tool{
		Name: "service_list",
		Description: "List the databases and storage buckets Bordo provisioned, which projects each is attached to and the environment variable names each provides. " +
			"Never shows credentials. Optionally filter by project to see what an app will receive on its next deploy.",
		Schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"project": map[string]any{"type": "string", "description": "Project id or exact name (optional)"}},
		},
		CallFn: func(ctx context.Context, p map[string]any) (any, error) {
			pid := ""
			if ref := str(p, "project"); ref != "" {
				id, err := s.resolveProject(ctx, ref)
				if err != nil {
					return nil, err
				}
				pid = id
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			st, err := s.load()
			if err != nil {
				return nil, err
			}
			out := []map[string]any{}
			for _, r := range st.Services {
				if pid == "" || contains(r.Bound, pid) {
					out = append(out, r.view())
				}
			}
			return map[string]any{"services": out}, nil
		},
	}
}

func serviceBindTool(s *services) *Tool {
	return &Tool{
		Name: "service_bind",
		Description: "Attach a service to a project so that project's NEXT deployment gets the service's environment variables (the already-running version does not change: deploy again). " +
			"Returns only the variable names. A project can use one postgres and one object_storage service. " + envUsage,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"project": map[string]any{"type": "string", "description": "Project id or exact name"},
				"service": map[string]any{"type": "string", "description": "Service id or name from service_list"},
			},
			"required": []string{"project", "service"},
		},
		CallFn: func(ctx context.Context, p map[string]any) (any, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			st, err := s.load()
			if err != nil {
				return nil, err
			}
			rec, err := pick(st, str(p, "service"))
			if err != nil {
				return nil, err
			}
			names, err := s.bindLocked(ctx, st, rec, str(p, "project"))
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"service": rec.ID, "project": str(p, "project"), "env_vars": names,
				"note": "The project's next deploy carries these variables. Deploy again for the running app to pick them up.",
			}, nil
		},
	}
}

func pick(st *serviceState, ref string) (*serviceRecord, error) {
	if ref == "" {
		return nil, errors.New("service is required")
	}
	m := st.find(ref)
	switch len(m) {
	case 0:
		return nil, fmt.Errorf("no service %q (see service_list)", ref)
	case 1:
		return m[0], nil
	}
	return nil, fmt.Errorf("%q matches several services: use the id from service_list", ref)
}

func serviceDestroyTool(s *services) *Tool {
	return &Tool{
		Name: "service_destroy",
		Description: "Permanently delete a database or storage bucket and its credentials. Destructive and irreversible: all data in it is lost, and apps that use it break on their next restart. " +
			"The user must approve first (an approval card appears and you wait for it). A bucket must be empty. Only works on services created by service_provision.",
		Schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"service": map[string]any{"type": "string", "description": "Service id or name from service_list"}},
			"required":   []string{"service"},
		},
		ApprovalSummary: func(p map[string]any) string {
			return fmt.Sprintf("Permanently delete the service %q, including all of its data, and remove its credentials from every project that uses it. This cannot be undone.", str(p, "service"))
		},
		CallFn: func(ctx context.Context, p map[string]any) (any, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			st, err := s.load()
			if err != nil {
				return nil, err
			}
			rec, err := pick(st, str(p, "service"))
			if err != nil {
				return nil, err
			}
			if err := s.destroyRemote(ctx, rec); err != nil {
				return nil, err
			}
			// The provider no longer has it; from here on, clean up what we hold, best effort.
			var cleanup []string
			for _, pid := range rec.Bound {
				for _, k := range envNames[rec.Kind] {
					if _, err := s.cp.Delete(ctx, "/v1/projects/"+url.PathEscape(pid)+"/secrets/"+url.PathEscape(k)); err != nil && !goneErr(err) {
						cleanup = append(cleanup, k+" on "+pid)
					}
				}
			}
			if s.vlt != nil {
				_ = s.vlt.Delete(vaultKey(rec.ID))
			}
			kept := st.Services[:0]
			for _, r := range st.Services {
				if r.ID != rec.ID {
					kept = append(kept, r)
				}
			}
			st.Services = kept
			if err := s.save(st); err != nil {
				return nil, err
			}
			out := map[string]any{"destroyed": rec.ID, "name": rec.Name, "kind": rec.Kind}
			if len(cleanup) > 0 {
				out["warning"] = "some project secrets could not be removed at the control plane: " + strings.Join(cleanup, ", ")
			}
			return out, nil
		},
	}
}
