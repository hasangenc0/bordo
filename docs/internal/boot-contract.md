# Boot contract

How a Bordo server is told what to be on its first boot. Two implementations emit it: the Go CLI
(`bordo provision hetzner`, `cli/internal/boot`) and the iOS app. They must produce the same bytes
for the same input. The fixtures in `deploy/boot/testdata/` are the test for that.

The creator hands the server cloud-init user data. It carries two files and one command:

- `/etc/bordo/boot.json`: everything that varies, including secrets.
- `/usr/local/sbin/bordo-first-boot`: a static shell script, `deploy/boot/first-boot.sh`. It never changes
  per server and contains no secret.
- `runcmd` runs the script. The script installs Docker and the bordo CLI, then runs
  `bordo boot --config /etc/bordo/boot.json`, which does the real work and ships with each CLI release.

## 1. The script

`deploy/boot/first-boot.sh` is embedded verbatim, byte for byte, with no templating. Read the file
and base64 it. (The Go copy in `cli/internal/boot/first-boot.sh` is checked against it by a test.)

What it does: logs to `/var/log/bordo-bootstrap.log`; exits 0 if `/var/lib/bordo/provisioned`
exists; installs Docker if missing; installs the bordo CLI from `install-cli.sh` into
`/usr/local/bin`, pinned to `cli_version` from boot.json when set (read with `sed`, so no `jq`);
`exec`s `bordo boot`. No secret is ever on a command line.

## 2. User data layout

Exactly this, with LF line endings, two-space indentation and a final newline. Both `content` values
are standard-alphabet, padded, single-line base64, so no YAML quoting rules can differ between
languages.

```
#cloud-config
write_files:
  - path: /etc/bordo/boot.json
    owner: root:root
    permissions: "0600"
    encoding: b64
    content: <base64 of the boot.json bytes>
  - path: /usr/local/sbin/bordo-first-boot
    owner: root:root
    permissions: "0755"
    encoding: b64
    content: <base64 of the first-boot.sh bytes>
runcmd:
  - [ /usr/local/sbin/bordo-first-boot ]
```

The whole user data must stay under Hetzner's limit of 32 KiB (32768 bytes). The Go side fails when it
would not; the real output is about 2.5 KB.

## 3. boot.json

Compact JSON (no spaces or newlines, no trailing newline), UTF-8, keys in exactly this order. Every
key except `version` is omitted when empty.

```json
{"version":1,"hostname":"agent.example.com","tunnel_token":"...","pair_hash":"<hex sha256>","llm_provider":"deepseek|anthropic","llm_key":"...","cloudflare_api_token":"...","hcloud_token":"...","cli_version":"v0.4.1"}
```

| key | meaning |
| --- | --- |
| `version` | always `1`. A server refuses any other value. |
| `hostname` | public hostname of the agent, lowercase, no scheme or port. Recorded as the server's base URL (`https://<hostname>`) and written to `bordo.conf` as `BORDO_PUBLIC_HOSTNAME`, which the agent uses to give machines it adds a control-plane address. |
| `tunnel_token` | Cloudflare Tunnel connector token. Stored as `CLOUDFLARE_TUNNEL_TOKEN`; turns on the compose `cloudflare` profile. |
| `pair_hash` | lowercase hex SHA-256 of the normalised first pairing code (see section 5). Written to `bordo.conf` as `BORDO_PAIR_BOOTSTRAP_HASH`. |
| `llm_provider` | `deepseek` or `anthropic`. Required when `llm_key` is set. |
| `llm_key` | the provider's API key. With `anthropic` it is stored as `ANTHROPIC_API_KEY`; with `deepseek` it is given to first-run setup. |
| `hcloud_token` | stored as `HCLOUD_TOKEN` so the agent can create region machines on Hetzner. Optional. |
| `cloudflare_api_token` | stored as `CLOUDFLARE_API_TOKEN` so the agent's domain tools can publish apps. |
| `cli_version` | bordo CLI release to install, e.g. `v0.4.1`. Empty installs the latest. |

String escaping is standard JSON: `"` becomes `\"` and `\` becomes `\\`; nothing else is escaped.
In particular `<`, `>` and `&` stay literal (in Go: `SetEscapeHTML(false)`; in Swift, do not let the
encoder escape them, or build the string by hand). Slashes are not escaped either (`.withoutEscapingSlashes`).

Values are validated, on both sides, so escaping rarely matters: `hostname` is lowercase labels of
`[a-z0-9-]` joined by dots; `pair_hash` is 64 lowercase hex characters; `cli_version` matches
`^v?[0-9]+\.[0-9]+\.[0-9]+([-+.][0-9A-Za-z.-]+)?$`; the three secrets are 8 to 1000 printable ASCII
characters (0x21 to 0x7e, so no spaces, controls or non-ASCII). `bordo boot` rejects a file that breaks
a rule, and the error never repeats the value. Unknown extra keys are ignored by `bordo boot`, so a
newer creator can add fields without breaking an older CLI, but the creators must keep the order above for
the keys they share.

## 4. Fixtures

`deploy/boot/testdata/`:

- `input.json`: all fields set, fake values (`llm_key` contains `<`, `&`, `>`, `"` and `\` on purpose).
  It is the input, in the same key order; read it as data, not as bytes to copy.
- `boot.json`: the expected canonical bytes (no trailing newline).
- `user-data.golden`: the expected full user data.

The Go test (`cli/internal/boot`) regenerates both outputs from `input.json` and compares byte for
byte. `UPDATE_GOLDEN=1 go test ./internal/boot` rewrites them. The Swift test must do the same
comparison against the same files, and must read `first-boot.sh` from the same path (or a copy that a test
proves identical).

## 5. Pairing seed

`pair_hash = hex(sha256(normalize(code)))`, where `normalize` uppercases the code and removes spaces and
dashes (`agent/internal/pairing`, `HashCode`). The phone generates a 16-character code (80 bits) from the
alphabet `ABCDEFGHJKMNPQRSTUVWXYZ23456789` (A to Z without I, L, O; 2 to 9). The server keeps only the
hash, for up to 24 hours. The agent accepts a seeded code of 8 or 16 characters at `/pair/complete`;
codes it issues itself (`/pair/start`) stay 8 characters. A code works once and is gone after a
successful pairing, also across an agent restart (the hash is only seeded while no device is paired).
Guessing is rate limited and, after enough wrong guesses, burns every outstanding code.

## 6. What `bordo boot` does

All idempotent, so a failed run is fixed by running it again:

1. Refuse the file when group or others can read it, or when `version` is not 1.
2. Initialise the local secrets backend (`bordo secrets init --local`, which keeps existing values).
2a. Install `bordo-metadata-guard.service` (best effort): one `iptables` rule in `DOCKER-USER` dropping
   traffic to 169.254.169.254, so no container can read the user data from the metadata service. Done
   before any container starts.
3. Set `COMPOSE_PROFILES=supervisor` (`cloudflare,supervisor` when `tunnel_token`; the supervisor is what lets
   the phone update the stack); store `CLOUDFLARE_TUNNEL_TOKEN`; store
   `CLOUDFLARE_API_TOKEN`; store `ANTHROPIC_API_KEY` (when the provider is `anthropic`); write
   `BORDO_PAIR_BOOTSTRAP_HASH` to `bordo.conf`.
4. `bordo platform install` and `bordo platform up`.
5. First-run setup with the LLM key (`bordo setup --skip-github`). Without `llm_key` this step is
   skipped and the phone finishes setup. With `anthropic`, the setup call carries an inert placeholder
   in the DeepSeek field, because the control plane requires one; the agent prefers `ANTHROPIC_API_KEY`.
6. Overwrite and remove boot.json; then (best effort, only now) overwrite and remove cloud-init's copies of
   the user data under `/var/lib/cloud/instances/*/` (`user-data.txt`, `user-data.txt.i`,
   `cloud-config.txt`, vendor data, `obj.pkl`, `scripts/*`) and `/run/cloud-init/instance-data-sensitive.json`,
   and replace every secret and the base64 of boot.json with asterisks in `/var/log/cloud-init.log`,
   `/var/log/cloud-init-output.log` and `/var/log/bordo-bootstrap.log` (in place, same length, because
   cloud-init may still hold them open). Links are never followed. Then create `/var/lib/bordo/provisioned`.
   A failure in 2a or 6 is logged as a `warning:` and does not fail boot. The scrub also runs, without
   knowing the secrets, when boot finds the marker already present.

Progress goes to `/var/log/bordo-bootstrap.log`. A failure ends with a `bordo boot: FAILED` line, never
contains a secret, and leaves boot.json in place so the run can be repeated.

Note: the instance metadata service keeps serving the original user data after boot.json is deleted and
cannot be changed. Containers are blocked from it (2a); host processes and root are not. That is why the
app and CLI send only a hash of the pairing code, and why `llm_key` and the tokens should be treated as
exposed to anything that runs on the host outside a container.
