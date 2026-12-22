#!/usr/bin/env bash
# Prints bordo-release.json (schema 1) for a release to stdout.
#   usage: release-manifest.sh <tag> <commit-sha>
# Each image must already exist as <repo>:<commit-sha> (Build & Push tags every master build with the
# commit); its digest is read from the registry so the supervisor pulls exactly that build.
# Waits up to WAIT_SECONDS (default 1200) for the images, since Build & Push runs on the same push.
set -euo pipefail
TAG="${1:?tag}"; SHA="${2:?commit sha}"
WAIT="${WAIT_SECONDS:-1200}"; SLEEP="${POLL_SECONDS:-30}"
# manifest key -> repository (must match agent/internal/release/manifest.go)
KEYS=(bordod sandbox agent console cloudflared)
REPOS=(bordod bordo-sandbox bordo-agent bordo-console bordo-cloudflared)

digest_of() {
  docker buildx imagetools inspect "ghcr.io/hasangenc0/$1:$SHA" --format '{{.Manifest.Digest}}' 2>/dev/null
}

images='{}'
for i in "${!KEYS[@]}"; do
  repo="${REPOS[$i]}"; deadline=$((SECONDS + WAIT)); d=""
  while :; do
    d="$(digest_of "$repo" || true)"
    [[ "$d" =~ ^sha256:[0-9a-f]{64}$ ]] && break
    if (( SECONDS >= deadline )); then
      echo "image ghcr.io/hasangenc0/$repo:$SHA did not appear in time" >&2; exit 1
    fi
    sleep "$SLEEP"
  done
  images="$(jq -c --arg k "${KEYS[$i]}" --arg img "ghcr.io/hasangenc0/$repo" --arg tag "$SHA" --arg d "$d" \
    '. + {($k): {image: $img, tag: $tag, digest: $d}}' <<<"$images")"
done
jq -n --arg v "$TAG" --argjson images "$images" \
  '{schema: 1, version: $v, min_supervisor: "v0.0.0", images: $images}'
