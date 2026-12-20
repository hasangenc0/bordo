package release

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"text/template"
	"time"

	"github.com/hasangenc0/bordo/control-plane/internal/fleet"
	githubpkg "github.com/hasangenc0/bordo/control-plane/internal/github"
)

// Controller watches for reconciling releases and applies them to k3s clusters.
// kubectl must be in PATH inside the container.
type Controller struct {
	db      *sql.DB
	logger  *slog.Logger
	ghStore *githubpkg.Store // may be nil
	env     EnvSource        // may be nil: no project env
}

// SetEnvSource makes releases carry the project's secrets as environment variables.
func (c *Controller) SetEnvSource(e EnvSource) { c.env = e }

// NewController creates a release controller.
func NewController(db *sql.DB, logger *slog.Logger, ghStore *githubpkg.Store) *Controller {
	return &Controller{db: db, logger: logger, ghStore: ghStore}
}

// Start runs the reconcile loop until ctx is cancelled.
func (c *Controller) Start(ctx context.Context) error {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			c.reconcile(ctx)
		}
	}
}

func (c *Controller) reconcile(ctx context.Context) {
	rows, err := c.db.QueryContext(ctx,
		`SELECT id, project_id, image_tag, region, strategy, expose, expose_host FROM bordo_releases WHERE status = 'reconciling'`)
	if err != nil {
		c.logger.Warn("release controller: query failed", "err", err)
		return
	}
	defer rows.Close()

	type pending struct {
		id, projectID, imageTag, region, strategy, expose, exposeHost string
	}
	var releases []pending
	for rows.Next() {
		var r pending
		if err := rows.Scan(&r.id, &r.projectID, &r.imageTag, &r.region, &r.strategy, &r.expose, &r.exposeHost); err == nil {
			releases = append(releases, r)
		}
	}

	for _, r := range releases {
		// Skip regions reconciled by the on-cluster agent (ADR-0006 Phase 2):
		// those pull their desired state, so the control plane must NOT push to
		// them. Leave the release 'reconciling' for the reconciler to apply.
		if c.regionIsPullManaged(ctx, r.region) {
			continue
		}
		if err := c.apply(ctx, r.id, r.projectID, r.imageTag, r.region, r.strategy, r.expose, r.exposeHost); err != nil {
			c.logger.Error("release controller: apply failed", "id", r.id, "err", err)
			c.setStatus(ctx, r.id, "failed")
		} else {
			c.logger.Info("release controller: deployed", "id", r.id, "region", r.region)
			c.setStatus(ctx, r.id, "deployed")
		}
	}
}

// regionIsPullManaged reports whether a region has an active cluster token,
// meaning an on-cluster reconciler pulls its desired state. The push controller
// skips such regions.
func (c *Controller) regionIsPullManaged(ctx context.Context, region string) bool {
	var n int
	err := c.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM fleet_cluster_tokens WHERE region_name = ? AND revoked = 0`,
		region).Scan(&n)
	return err == nil && n > 0
}

func (c *Controller) apply(ctx context.Context, id, projectID, imageTag, regionName, strategy, expose, exposeHost string) error {
	var kubeconfig string
	err := c.db.QueryRowContext(ctx,
		`SELECT kubeconfig FROM regions WHERE name = ?`, regionName).Scan(&kubeconfig)
	if err == sql.ErrNoRows {
		return fmt.Errorf("region %q not found", regionName)
	}
	if err != nil {
		return fmt.Errorf("lookup region: %w", err)
	}
	if kubeconfig == "" {
		return fmt.Errorf("region %q has no kubeconfig (not yet bootstrapped)", regionName)
	}

	kubeconfigPath, err := fleet.WriteTempKubeconfig(kubeconfig)
	if err != nil {
		return err
	}
	defer os.Remove(kubeconfigPath)

	var logBuf strings.Builder

	// Ensure image pull secret if using GHCR.
	if strings.HasPrefix(imageTag, "ghcr.io/") {
		if token, err := c.githubToken(ctx); err == nil && token != "" {
			// Extract owner from ghcr.io/owner/repo:sha
			parts := strings.SplitN(strings.TrimPrefix(imageTag, "ghcr.io/"), "/", 2)
			owner := parts[0]
			if pullErr := fleet.EnsureImagePullSecret(ctx, kubeconfigPath, "ghcr.io", owner, token, "bordo-apps"); pullErr != nil {
				logBuf.WriteString(fmt.Sprintf("[warn] image pull secret: %v\n", pullErr))
			} else {
				logBuf.WriteString("[bordo] image pull secret applied\n")
			}
		}
	}

	manifest, err := renderManifestEnv(projectID, imageTag, strategy, expose, exposeHost, loadEnv(ctx, c.env, projectID))
	if err != nil {
		return fmt.Errorf("render manifest: %w", err)
	}

	kubectlPath, err := exec.LookPath("kubectl")
	if err != nil {
		return fmt.Errorf("kubectl not found in PATH — add 'RUN apk add --no-cache kubectl' to Dockerfile.bordod")
	}

	applyCmd := exec.CommandContext(ctx, kubectlPath,
		"--kubeconfig", kubeconfigPath,
		"apply", "--namespace", "bordo-apps", "-f", "-")
	applyCmd.Stdin = strings.NewReader(manifest)
	var applyOut bytes.Buffer
	applyCmd.Stdout = &applyOut
	applyCmd.Stderr = &applyOut

	if err := applyCmd.Run(); err != nil {
		logBuf.WriteString(applyOut.String())
		c.setLog(ctx, id, logBuf.String())
		return fmt.Errorf("kubectl apply: %w\noutput: %s", err, applyOut.String())
	}
	logBuf.WriteString(applyOut.String())

	// Wait for rollout to complete.
	deployName := appLabel(projectID)
	rolloutCmd := exec.CommandContext(ctx, kubectlPath,
		"--kubeconfig", kubeconfigPath,
		"rollout", "status",
		fmt.Sprintf("deployment/%s", deployName),
		"--namespace", "bordo-apps",
		"--timeout=300s")
	var rolloutOut bytes.Buffer
	rolloutCmd.Stdout = &rolloutOut
	rolloutCmd.Stderr = &rolloutOut

	if err := rolloutCmd.Run(); err != nil {
		logBuf.WriteString(rolloutOut.String())
		c.setLog(ctx, id, logBuf.String())
		return fmt.Errorf("rollout failed: %w\noutput: %s", err, rolloutOut.String())
	}
	logBuf.WriteString(rolloutOut.String())
	c.setLog(ctx, id, logBuf.String())
	return nil
}

func (c *Controller) setStatus(ctx context.Context, id, status string) {
	_, _ = c.db.ExecContext(ctx,
		`UPDATE bordo_releases SET status = ?, updated_at = ? WHERE id = ?`,
		status, time.Now().UTC().Format(time.RFC3339), id)
}

func (c *Controller) setLog(ctx context.Context, id, log string) {
	_, _ = c.db.ExecContext(ctx,
		`UPDATE bordo_releases SET log = ?, updated_at = ? WHERE id = ?`,
		log, time.Now().UTC().Format(time.RFC3339), id)
}

// githubToken returns a fresh GitHub installation token (or user token as fallback).
func (c *Controller) githubToken(ctx context.Context) (string, error) {
	if c.ghStore == nil {
		return "", nil
	}
	creds, err := c.ghStore.LoadApp(ctx)
	if err != nil || creds == nil {
		userToken, _, err2 := c.ghStore.LoadUserToken(ctx)
		return userToken, err2
	}
	installID, _, _, err := c.ghStore.LoadInstallationID(ctx)
	if err != nil || installID == 0 {
		userToken, _, err2 := c.ghStore.LoadUserToken(ctx)
		return userToken, err2
	}
	jwtToken, err := githubpkg.GenerateJWT(creds.AppID, creds.PrivateKeyPEM)
	if err != nil {
		return "", err
	}
	return githubpkg.GetInstallationToken(jwtToken, installID)
}

// appLabel returns a short, k8s-safe label from a project UUID.
func appLabel(projectID string) string {
	s := strings.ReplaceAll(projectID, "-", "")
	if len(s) > 20 {
		s = s[:20]
	}
	return "bordo-" + s
}

var manifestTmpl = template.Must(template.New("manifest").Parse(`
apiVersion: v1
kind: Namespace
metadata:
  name: bordo-apps
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{.AppLabel}}
  namespace: bordo-apps
  labels:
    app: {{.AppLabel}}
    bordo.io/project: {{.ProjectID}}
    bordo.io/managed: "true"
spec:
  replicas: {{.Replicas}}
  selector:
    matchLabels:
      app: {{.AppLabel}}
  template:
    metadata:
      labels:
        app: {{.AppLabel}}
        bordo.io/project: {{.ProjectID}}
      {{- if .EnvHash}}
      annotations:
        # A changed env value changes this hash, which rolls the pods: a Secret edit alone never restarts them.
        bordo.io/env-hash: "{{.EnvHash}}"
      {{- end}}
    spec:
      {{- if .UseImagePullSecret}}
      imagePullSecrets:
        - name: bordo-registry-creds
      {{- end}}
      containers:
        - name: app
          image: {{.ImageTag}}
          ports:
            - containerPort: {{.Port}}
          {{- if .EnvSecret}}
          envFrom:
            - secretRef:
                name: {{.EnvSecret}}
          {{- end}}
          env:
            - name: PORT
              value: "{{.Port}}"
{{- if .EnvSecret}}
---
apiVersion: v1
kind: Secret
metadata:
  name: {{.EnvSecret}}
  namespace: bordo-apps
  labels:
    # The reconciler applies only objects with this label.
    bordo.io/managed: "true"
    bordo.io/project: {{.ProjectID}}
type: Opaque
data:
{{- range .EnvData}}
  {{.Key}}: {{.Value}}
{{- end}}
{{- end}}
---
apiVersion: v1
kind: Service
metadata:
  name: {{.AppLabel}}
  namespace: bordo-apps
  labels:
    bordo.io/managed: "true"
spec:
  selector:
    app: {{.AppLabel}}
  ports:
    - port: 80
      targetPort: {{.Port}}
  type: {{.ServiceType}}
{{- if .Ingress}}
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: {{.AppLabel}}
  namespace: bordo-apps
  labels:
    bordo.io/managed: "true"
spec:
  rules:
    - host: {{.Host}}
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: {{.AppLabel}}
                port:
                  number: 80
{{- end}}
`))

type manifestVars struct {
	AppLabel           string
	ProjectID          string
	ImageTag           string
	Replicas           int
	Port               int
	UseImagePullSecret bool
	ServiceType        string // ClusterIP | NodePort
	Ingress            bool   // render an Ingress
	Host               string // ingress host
	EnvSecret          string // name of the Secret holding the project's env, empty when it has none
	EnvHash            string
	EnvData            []envEntry
}

type envEntry struct{ Key, Value string }

func renderManifest(projectID, imageTag, strategy, expose, host string) (string, error) {
	return renderManifestEnv(projectID, imageTag, strategy, expose, host, nil)
}

// renderManifestEnv renders the app's manifests with env as environment variables. The values travel
// in a Secret (base64 in "data", so no value can break the YAML) that the Deployment reads with
// envFrom; PORT, set explicitly, stays in charge.
func renderManifestEnv(projectID, imageTag, strategy, expose, host string, env map[string]string) (string, error) {
	replicas := 1
	if strategy == "canary" || strategy == "blue-green" {
		replicas = 2
	}

	port := 8080
	lower := strings.ToLower(imageTag)
	if strings.Contains(lower, "node") || strings.Contains(lower, "react") || strings.Contains(lower, "ts-") {
		port = 3000
	}

	serviceType := "ClusterIP"
	if expose == "nodeport" {
		serviceType = "NodePort"
	}

	vars := manifestVars{
		AppLabel:           appLabel(projectID),
		ProjectID:          projectID,
		ImageTag:           imageTag,
		Replicas:           replicas,
		Port:               port,
		UseImagePullSecret: strings.HasPrefix(imageTag, "ghcr.io/"),
		ServiceType:        serviceType,
		Ingress:            expose == "ingress" && host != "",
		Host:               host,
	}
	if data, hash := envEntries(env); len(data) > 0 {
		vars.EnvSecret = appLabel(projectID) + "-env"
		vars.EnvData = data
		vars.EnvHash = hash
	}

	var buf bytes.Buffer
	if err := manifestTmpl.Execute(&buf, vars); err != nil {
		return "", err
	}
	return buf.String(), nil
}
