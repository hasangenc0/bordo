#!/usr/bin/env bash
# Bordo installer — run on your VPS:
#   curl -fsSL https://raw.githubusercontent.com/hasangenc0/bordo/master/install.sh | bash
# Or from a local clone:
#   ./install.sh

set -euo pipefail

BORDO_REPO="https://github.com/hasangenc0/bordo.git"
BORDO_DIR="${BORDO_DIR:-/opt/bordo}"

# ── colours ──────────────────────────────────────────────────────────────────
RED='\033[0;31m'; GREEN='\033[0;32m'; YELLOW='\033[1;33m'
BLUE='\033[0;34m'; BOLD='\033[1m'; NC='\033[0m'
info()    { echo -e "${BLUE}▸${NC} $*"; }
success() { echo -e "${GREEN}✓${NC} $*"; }
warn()    { echo -e "${YELLOW}!${NC} $*"; }
die()     { echo -e "${RED}✗ ERROR:${NC} $*" >&2; exit 1; }
ask()     { echo -en "${BOLD}$*${NC}"; }  # prompt without newline

# ── banner ───────────────────────────────────────────────────────────────────
banner() {
  echo ""
  echo -e "${BLUE}${BOLD}  ╔══════════════════════════════════════╗${NC}"
  echo -e "${BLUE}${BOLD}  ║           B O R D O                  ║${NC}"
  echo -e "${BLUE}${BOLD}  ║   Open-source software factory        ║${NC}"
  echo -e "${BLUE}${BOLD}  ╚══════════════════════════════════════╝${NC}"
  echo ""
}

# ── os check ─────────────────────────────────────────────────────────────────
check_os() {
  [[ "$(uname)" == "Linux" ]] || die "This installer only supports Linux. On macOS, run: cd deploy/bordo && docker compose up --build"
  command -v apt-get &>/dev/null || command -v yum &>/dev/null || \
    die "Unsupported Linux distro. Tested on Ubuntu 22.04 / Debian 12 / RHEL 9."
}

# ── docker ───────────────────────────────────────────────────────────────────
install_docker() {
  if command -v docker &>/dev/null; then
    success "Docker $(docker --version | awk '{print $3}' | tr -d ,) already installed"
    return
  fi
  info "Installing Docker..."
  curl -fsSL https://get.docker.com | sh
  if [[ "${EUID:-$(id -u)}" -ne 0 ]]; then
    sudo usermod -aG docker "$USER"
    warn "Added $USER to the docker group — run 'newgrp docker' or re-login if compose fails"
  fi
  success "Docker installed"
}

# Resolve docker compose command (plugin or standalone)
compose_cmd() {
  if docker compose version &>/dev/null 2>&1; then
    echo "docker compose"
  elif command -v docker-compose &>/dev/null; then
    echo "docker-compose"
  else
    die "docker compose not found — install the Docker Compose plugin: https://docs.docker.com/compose/install/"
  fi
}

# ── repo ─────────────────────────────────────────────────────────────────────
setup_repo() {
  # If the script is running from inside a bordo clone, use that.
  local script_dir
  script_dir="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" 2>/dev/null && pwd || echo "")"
  if [[ -f "${script_dir}/deploy/bordo/docker-compose.yml" ]]; then
    BORDO_DIR="$script_dir"
    success "Using existing repo at $BORDO_DIR"
    return
  fi

  if [[ -f "$BORDO_DIR/deploy/bordo/docker-compose.yml" ]]; then
    info "Updating existing install at $BORDO_DIR..."
    git -C "$BORDO_DIR" pull --ff-only || warn "git pull failed — continuing with current version"
  else
    info "Cloning Bordo to $BORDO_DIR..."
    git clone "$BORDO_REPO" "$BORDO_DIR"
  fi
  success "Repo ready at $BORDO_DIR"
}

# ── secrets ──────────────────────────────────────────────────────────────────
# Bordo keeps no .env file. Its secrets (service tokens, console password, API keys) live in an
# Infisical project and each container fetches only its own at start (see docs/guides/secrets.md).
# What stays on this machine: bordo.conf (settings, no secrets) and one file holding the Infisical
# machine-identity client secret, mode 0400.

# Find the bordo CLI, installing it if needed. Prints its path.
ensure_cli() {
  if command -v bordo &>/dev/null; then command -v bordo; return; fi
  [[ -x "$HOME/.local/bin/bordo" ]] && { echo "$HOME/.local/bin/bordo"; return; }
  info "Installing the bordo CLI (needed once, to seed the secret store)..." >&2
  curl -fsSL https://raw.githubusercontent.com/hasangenc0/bordo/master/install-cli.sh | sh >&2 \
    || die "Could not install the bordo CLI. Install it (see install-cli.sh) and re-run."
  command -v bordo 2>/dev/null || { [[ -x "$HOME/.local/bin/bordo" ]] && echo "$HOME/.local/bin/bordo"; } \
    || die "bordo CLI was installed but is not on PATH; add ~/.local/bin to PATH and re-run."
}

# Value from the environment, else a prompt on the terminal. $3 = "secret" hides what is typed.
ask_value() {
  local var="$1" prompt="$2" mode="${3:-}" val="${!1:-}"
  if [[ -z "$val" ]]; then
    [[ -r /dev/tty ]] || die "$var is required (no terminal to ask on). Export it and re-run."
    ask "$prompt: " > /dev/tty
    if [[ "$mode" == "secret" ]]; then read -rs val < /dev/tty; echo > /dev/tty; else read -r val < /dev/tty; fi
  fi
  [[ -n "$val" ]] || die "$var must not be empty"
  printf '%s' "$val"
}

setup_secrets() {
  local compose_dir="$BORDO_DIR/deploy/bordo"
  local conf="$compose_dir/bordo.conf" secret_file="$compose_dir/secrets/infisical_client_secret"
  local legacy="$compose_dir/.env"

  if [[ -f "$conf" && -s "$secret_file" ]]; then
    success "Using existing secret-store configuration ($conf)"
    return
  fi

  echo ""
  info "Bordo stores its secrets in Infisical (https://infisical.com, free tier or self-hosted)."
  info "You need a project and a machine identity (Universal Auth) with access to it:"
  info "  docs/guides/secrets.md walks through it in about five minutes."
  echo ""

  local project_id client_id client_secret site_url environment
  site_url="${INFISICAL_SITE_URL:-https://app.infisical.com}"
  environment="${INFISICAL_ENVIRONMENT:-prod}"
  project_id=$(ask_value INFISICAL_PROJECT_ID "Infisical project ID")
  info "First the SEEDING identity: it creates the secrets once and is not stored."
  client_id=$(ask_value INFISICAL_CLIENT_ID "Seeding identity client ID")
  client_secret=$(ask_value INFISICAL_CLIENT_SECRET "Seeding identity client secret (hidden)" secret)

  # The VPS should hold a READ-ONLY identity. Leave both blank to reuse the seeding identity (weaker).
  local rt_id="${INFISICAL_RUNTIME_CLIENT_ID:-}" rt_secret="${INFISICAL_RUNTIME_CLIENT_SECRET:-}"
  if [[ -z "$rt_id" && -r /dev/tty ]]; then
    info "Now the RUNTIME identity (read-only) that stays on this server. Press Enter to reuse the seeding one (not recommended)."
    ask "Runtime identity client ID: " > /dev/tty; read -r rt_id < /dev/tty
    if [[ -n "$rt_id" ]]; then ask "Runtime identity client secret (hidden): " > /dev/tty; read -rs rt_secret < /dev/tty; echo > /dev/tty; fi
  fi

  local bordo; bordo=$(ensure_cli)
  # An install from before this change kept its secrets in .env: init moves them into Infisical
  # (keeping the existing tokens and console password) in the same run.
  local legacy_args=()
  [[ -f "$legacy" ]] && legacy_args=(--from-env "$legacy")
  local rt_args=() rt_file=""
  if [[ -n "$rt_id" ]]; then
    [[ -n "$rt_secret" ]] || die "a runtime client ID was given without its secret"
    rt_file=$(umask 077 && mktemp)
    trap 'rm -f "$rt_file"' EXIT
    printf '%s' "$rt_secret" > "$rt_file"
    rt_args=(--runtime-client-id "$rt_id" --runtime-client-secret-file "$rt_file")
  else
    warn "No runtime identity: this server will hold a credential that can WRITE to your secret store."
  fi
  # The seeding secret goes in over stdin, never on a command line.
  printf '%s' "$client_secret" | "$bordo" secrets init \
      --dir "$compose_dir" --site-url "$site_url" --project-id "$project_id" \
      --environment "$environment" --client-id "$client_id" --client-secret-file - \
      ${rt_args[@]+"${rt_args[@]}"} \
      ${legacy_args[@]+"${legacy_args[@]}"} \
    || die "Could not initialise the secret store (check the project ID, identities and their access)."
  client_secret=""; rt_secret=""
  [[ -n "$rt_file" ]] && rm -f "$rt_file"

  # Remove the legacy .env once the new setup checks out, unless it still holds something that was
  # not moved (the control plane's database key): deleting that would make stored data unreadable.
  if [[ -f "$legacy" ]]; then
    if grep -qE '^(export )?BORDO_SECRET_KEY=.+' "$legacy"; then
      warn "$legacy still holds BORDO_SECRET_KEY, which is not moved to Infisical: keeping the file. Back it up, then remove it yourself."
    elif "$bordo" secrets status --dir "$compose_dir" &>/dev/null; then
      if command -v shred &>/dev/null; then shred -u "$legacy"; else rm -f "$legacy"; fi
      success "Legacy .env moved into Infisical and deleted"
    else
      warn "'bordo secrets status' did not confirm everything; $legacy kept. Remove it yourself once it does."
    fi
  fi
  success "Secret store ready"
}

# ── firewall ─────────────────────────────────────────────────────────────────
# Only SSH needs to stay reachable. The Bordo ports are published on 127.0.0.1 by the compose file;
# opening them in ufw would not matter either way, because Docker publishes ports with its own
# iptables rules that ufw never sees.
configure_firewall() {
  command -v ufw &>/dev/null || return
  local ufw_active
  ufw_active=$(sudo ufw status 2>/dev/null | head -1 || echo "inactive")
  if [[ "$ufw_active" != *"active"* ]]; then
    warn "ufw is not active; consider: sudo ufw default deny incoming && sudo ufw allow 22/tcp && sudo ufw enable"
    return
  fi
  sudo ufw allow 22/tcp comment 'SSH' &>/dev/null
  success "Firewall: SSH allowed. Bordo ports stay on 127.0.0.1 (reach them via an SSH tunnel, Tailscale or the TLS profile)"
}

# ── start services ───────────────────────────────────────────────────────────
start_services() {
  local compose_dir="$BORDO_DIR/deploy/bordo"
  local cmd; cmd=$(compose_cmd)

  info "Building and starting Bordo services..."
  info "(First build takes ~5 minutes — grab a coffee)"
  echo ""

  $cmd --env-file "$compose_dir/bordo.conf" -f "$compose_dir/docker-compose.yml" up -d --build

  echo ""
  info "Waiting for services to become healthy..."
  local retries=30
  while [[ $retries -gt 0 ]]; do
    local healthy
    healthy=$($cmd --env-file "$compose_dir/bordo.conf" -f "$compose_dir/docker-compose.yml" ps --format json 2>/dev/null \
      | grep -c '"Health":"healthy"' 2>/dev/null || echo 0)
    [[ "$healthy" -ge 1 ]] && break
    sleep 4
    (( retries-- ))
  done
  success "Services started"
}

# ── summary ──────────────────────────────────────────────────────────────────
print_summary() {
  local server_ip
  server_ip=$(hostname -I 2>/dev/null | awk '{print $1}' || echo "localhost")
  local compose; compose="$(compose_cmd) --env-file $BORDO_DIR/deploy/bordo/bordo.conf -f $BORDO_DIR/deploy/bordo/docker-compose.yml"
  local user_host="${USER:-root}@$server_ip"

  echo ""
  echo -e "${GREEN}${BOLD}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}"
  echo -e "${GREEN}${BOLD}  Bordo is running!${NC}"
  echo -e "${GREEN}${BOLD}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}"
  echo ""
  echo -e "  Bordo listens on 127.0.0.1 only. From your own machine, open a tunnel:"
  echo -e "     ${GREEN}ssh -L 3000:localhost:3000 -L 7401:localhost:7401 $user_host${NC}"
  echo -e "  then use the console at ${BLUE}http://localhost:3000${NC} (user: bordo)."
  echo -e "  Console password: ${GREEN}bordo secrets get BORDO_CONSOLE_PASSWORD --dir $BORDO_DIR/deploy/bordo${NC}"
  echo ""
  echo -e "${YELLOW}${BOLD}  Next: complete setup from your local machine (with the tunnel open)${NC}"
  echo ""
  echo -e "  1. Install the Bordo CLI (no Go toolchain needed):"
  echo -e "     ${GREEN}curl -fsSL https://raw.githubusercontent.com/hasangenc0/bordo/master/install-cli.sh | sh${NC}"
  echo -e "     Or with Go: go install github.com/hasangenc0/bordo/cli/bordo@latest"
  echo ""
  echo -e "  2. Get the one-time setup token from the server logs:"
  echo -e "     ${GREEN}$compose logs bordod | grep setup_token${NC}"
  echo ""
  echo -e "  3. Run the setup wizard (enters API key, base URL, admin token):"
  echo -e "     ${GREEN}bordo setup --server http://localhost:7401${NC}"
  echo ""
  echo -e "  To serve the console over HTTPS on your own domain instead, see"
  echo -e "  docs/guides/securing-a-vps.md (Caddy profile: $compose --profile tls up -d)."
  echo ""
  echo -e "  Logs:    $compose logs -f"
  echo -e "  Status:  $compose ps"
  echo -e "  Stop:    $compose down"
  echo ""
}

# ── main ─────────────────────────────────────────────────────────────────────
main() {
  banner
  check_os
  install_docker
  setup_repo
  setup_secrets
  configure_firewall
  start_services
  print_summary
}

main "$@"
