# Running Bordo with the CLI

The `bordo` CLI is the single control surface for the whole platform. Docker is
the runtime under the hood, but you never type a `docker compose` command. This
guide takes you from a fresh server to a running, configured Bordo.

---

## Prerequisites

- **Docker 24+** with the Compose plugin: `docker compose version` should print `v2.x`.
  The CLI checks for Docker and links the install docs if it's missing; it does
  not install Docker for you (that touches system packages).
- **Disk: 25 GB at least, 40 GB or more is comfortable**, on the server and on every region
  machine. Images (the sandbox image alone is over a GB), the sandbox dependency cache and
  logs all live there, and a nearly full disk is how a region goes offline (see
  [A region is unreachable](#a-region-is-unreachable)). `bordo platform status` and
  `bordo region list` show how full each disk is.
- The `bordo` binary (see [Install the CLI](#install-the-cli)).

---

## Install the CLI

One line, no Go toolchain needed (downloads a prebuilt binary):

```bash
curl -fsSL https://raw.githubusercontent.com/hasangenc0/bordo/master/install-cli.sh | sh
bordo version
```

Alternatives: `go install github.com/hasangenc0/bordo/cli/bordo@latest` (needs Go),
or build from source with `make build` (produces `./bin/bordo`).

---

## Shortcut: one command

On the server, `bordo setup` does everything in the next three sections: it
installs and starts the platform if needed, reads the setup token, asks for your
DeepSeek API key, and offers to connect GitHub at the end.

```bash
bordo setup
```

Flags: `--deepseek-key` (or `DEEPSEEK_API_KEY`), `--setup-token` (or
`BORDO_SETUP_TOKEN`), `--skip-github`, and `--advanced` to also set the public
URL, LLM model/endpoint and registry. `curl ... install-cli.sh | BORDO_SETUP=1 sh`
runs it straight after installing. The steps below are the same flow, one at a
time.

---

You can also finish setup in the web console instead of the terminal: after
`bordo platform install` and `bordo platform up`, open `http://<server>:3000` and
follow the setup screen (see `console/README.md`).

---

## Bring up the platform

```bash
bordo secrets init ...    # once: seed the secret store (see docs/guides/secrets.md)
bordo platform install    # write config to ~/.bordo/deploy, pull images
bordo platform up         # start bordod + agent + console
```

Bordo keeps its secrets in Infisical, not in a file: see [secrets.md](secrets.md) for the one-time
setup (`bordo secrets init`). `install` writes to `~/.bordo/deploy`:

- `docker-compose.yml` — embedded in the binary, no git clone needed
- `bordo.conf` — settings only (ports, images, Infisical project and identity IDs); never a secret
- `secrets/infisical_client_secret` — the one credential kept on disk, mode 0400

Tunables live in `bordo.conf`. Edit it and re-run `bordo platform up` to apply:

```dotenv
BORDOD_PORT=7401                   # control-plane API
AGENT_PORT=7402                    # AI agent
CONSOLE_PORT=3000                  # web console
```

---

## Complete first-run setup

On first start bordod prints a one-time **setup token**. Retrieve it, then run the
setup wizard (you'll also need a DeepSeek API key for the agent's LLM):

```bash
bordo platform token    # prints the setup token
bordo setup             # defaults to http://localhost:7401 — no flag needed on the server
```

> From your laptop instead of the server, point at the tunnel/URL:
> `bordo setup --server http://localhost:7401` (with an SSH tunnel) or
> `bordo setup --server http://<SERVER_IP>:7401`.

Setup returns your **admin token**. Save it; it is shown only once.

---

## Connect GitHub

Bordo builds your code in GitHub Actions, so it needs access to your GitHub
account. This uses GitHub's device flow, so nothing opens a browser on the server:

```bash
bordo github login
```

It prints a short code and a link. Open the link in any browser (laptop or phone),
enter the code, and approve. You'll see `✓ GitHub connected`.

> One-time prerequisite: register a public GitHub OAuth App (GitHub → Settings →
> Developer settings → OAuth Apps → New), turn on **Enable Device Flow**, and set
> `export BORDO_GITHUB_CLIENT_ID=<its client id>` before running `bordo github login`.

---

## Create and deploy your first app

**The easy way, ask the agent** (it drives everything via tool calls):

```bash
bordo agent chat
› create a java web service called hello-api and build it
› deploy hello-api to <region> and expose it to the internet
```

The agent scaffolds the project, builds the image in GitHub Actions, deploys it,
and reports the URL. Keep chatting to inspect logs, redeploy, or roll back.

**The explicit way, plain commands:**

```bash
bordo project create hello-api --template go-web-service
bordo build trigger hello-api                       # builds in GitHub Actions → image in GHCR
bordo build status <build-id>                       # wait for "success"

bordo deploy create <project-id> ghcr.io/<owner>/hello-api:<tag> \
  --region <region> --expose nodeport
```

> Templates: `go-web-service`, `go-job`, and `go-kafka` produce static Go binaries
> that run in a few MB of RAM. The `java-*` templates carry a richer SDK. List them
> all with `bordo template list`, or just ask the agent for the kind of app you want.

`--expose` controls public reach:

| Value | Effect |
|---|---|
| `none` (default) | Internal only (inside the cluster) |
| `nodeport` | Reachable at `http://<server-ip>:<nodeport>` |
| `ingress --host app.example.com` | HTTP(S) at a hostname (needs an ingress controller) |

---

## Add a server (region)

A "region" is a machine that runs your apps. Register one and Bordo prints a
single command to run on that machine, with no SSH keys handed around:

```bash
bordo region add my-server            # prints the one-line join command
```

On the target machine, run that printed command. It installs lightweight
Kubernetes (k3s), joins the fleet with a one-time token, and starts pulling its
own config. After that, `--region my-server` on any deploy ships there.

> The join is outbound-only and least-privilege: the control plane never stores
> an SSH key or cluster-admin credentials. See
> [`../architecture/ADR-0006-hardened-deployment.md`](../architecture/ADR-0006-hardened-deployment.md).

---

## Access the console

Keep the services private (admin-only). From your laptop, tunnel over SSH rather
than exposing ports publicly:

```bash
ssh -L 3000:localhost:3000 -L 7401:localhost:7401 root@<SERVER_IP>
```

Then open **http://localhost:3000**, the chat-first web console.

Point the CLI at the same tunnel:

```bash
bordo config set server http://localhost:7401
bordo login          # paste your admin token
bordo whoami
```

---

## Day-to-day operations

| Command | What it does |
|---|---|
| `bordo platform status` | Show service health (`docker compose ps`) |
| `bordo platform logs -f` | Stream logs; add a service name to filter (e.g. `logs -f bordod`) |
| `bordo platform restart [service]` | Restart all services, or one |
| `bordo platform upgrade` | Pull the latest images and restart — **data is preserved** |
| `bordo platform down` | Stop and remove containers; volumes are kept |
| `bordo platform down --volumes` | Stop **and delete all data** — destructive |

---

## Upgrades

```bash
bordo platform upgrade
```

Pulls the newest images from GHCR and restarts services in place. Data volumes
(`bordod-data`, `agent-data`) are never touched.

---

## Disk usage

```bash
bordo region list        # status + disk usage of every region, and the Bordo server
bordo platform status    # services, plus this machine's disk
```

The web console and the iOS app show the same bars on the Regions screen, and the agent
can read them (ask it "how full are my disks?"). A reading turns **warn** at 80% used and
**critical** at 90%. A region reports its disk on every pull, so a region whose reconciler
predates this (`bordo region upgrade <name>`) shows "not reported yet".

`bordo upgrade` warns when the disk is tight before it pulls, removes the images it
replaced, and clears Docker's build cache. The sandbox dependency cache is capped per
slot (`BORDO_SANDBOX_CACHE_MAX_MB`, default 3072, times `BORDO_SANDBOX_PARALLEL` slots).

## A region is unreachable

A region is unreachable when its reconciler has not pulled for 90 seconds. The reason is
usually on the machine, not in Bordo:

```bash
df -h                                                    # is the disk full?
kubectl describe node | grep -iE 'pressure|taints'       # DiskPressure=True / disk-pressure taint
kubectl -n bordo-system get pods                         # is the reconciler Running?
kubectl -n bordo-system logs deploy/bordo-reconciler --tail=30
```

- **Disk full** (the common case). Kubelet taints the node `disk-pressure`, evicts pods and
  will not schedule new ones, so the reconciler cannot restart. Free space
  (`docker system df -v` shows what uses it; the `sandbox-cache` volume is safe to remove:
  `docker compose rm -sf bordo-sandbox && docker volume rm <project>_sandbox-cache`), then
  wait a few minutes: kubelet holds the taint for about five minutes after pressure clears.
- **Reconciler logs show `invalid cluster token`.** The region's credential was revoked or the
  control plane's database was reset. Only then run the join command again
  (`bordo region token <name>`).
- **Logs show connection errors.** The control plane URL the reconciler was given is no longer
  reachable from the machine (the server's address or port changed, or it is down).
- **The machine is offline.** Nothing to fix in Bordo.

Re-running the join command is *not* the fix for a full disk: it installs k3s onto the same
full disk.

Regions created before the reconciler was hardened keep their old Deployment, which is
`BestEffort` (the first thing kubelet evicts) and cannot be rescheduled while the node is
tainted. `bordo region upgrade <name>` prints a one-line `kubectl patch` that gives it
critical priority, tolerations for the pressure taints and resource requests. New regions
get all of this at join time, plus kubelet image garbage collection from 70% disk usage and
container log rotation.

---

## Where things live

| Path | Purpose |
|---|---|
| `~/.bordo/deploy/docker-compose.yml` | Service definitions (rewritten by `install`) |
| `~/.bordo/deploy/bordo.conf` | Ports, images, Infisical IDs (no secrets; yours to edit) |
| `~/.bordo/deploy/secrets/` | The Infisical client secret (0400) |
| `bordod-data` volume | Control-plane SQLite database |
| `agent-data` volume | Agent chat history |

To change ports, edit `bordo.conf`; to rotate the internal and agent tokens, run
`bordo secrets init --rotate`. Then run `bordo platform up`.
