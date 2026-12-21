#!/bin/sh
# Bordo first boot. Static: it has no template and no secret. Everything that varies is in
# /etc/bordo/boot.json (mode 0600), which `bordo boot` reads. Safe to re-run: it stops early once the
# server has been provisioned, and `bordo boot` itself is idempotent after a partial failure.
set -eu
mkdir -p /var/log
exec >>/var/log/bordo-bootstrap.log 2>&1
echo "bordo first-boot: started $(date -u +%Y-%m-%dT%H:%M:%SZ)"

export HOME=/root
if [ -f /var/lib/bordo/provisioned ]; then
  echo "bordo first-boot: already provisioned"
  exit 0
fi

# 1. Docker
if ! command -v docker >/dev/null 2>&1; then
  curl -fsSL https://get.docker.com | sh
fi
systemctl enable --now docker

# 2. The bordo CLI, at the version boot.json pins (if any). A plain sed on the 0600 file: no jq needed.
cli_version=$(sed -n 's/.*"cli_version":"\([^"]*\)".*/\1/p' /etc/bordo/boot.json | head -n 1)
export BORDO_INSTALL_DIR=/usr/local/bin
if [ -n "$cli_version" ]; then
  export BORDO_VERSION="$cli_version"
fi
curl -fsSL https://raw.githubusercontent.com/hasangenc0/bordo/master/install-cli.sh | sh

# 3. Everything else is the CLI's job. It reads the config itself, so no secret is on a command line.
exec /usr/local/bin/bordo boot --config /etc/bordo/boot.json
