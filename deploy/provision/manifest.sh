# Shared provisioning manifest — the single source of truth for the repo name,
# the encrypted dotenv bundles and the secret set used by the GitHub and Gitea
# provisioning scripts.
#
# This file is *sourced* (no shebang, not executable). Consumers:
#   deploy/provision/gitea/setup-gitea.sh          (ROOT_REPO)
#   deploy/provision/gitea/teardown.sh             (ROOT_REPO)
#   deploy/provision/secrets/setup-gitea-secrets.sh  (dotenv bundles + secret set)
#   deploy/provision/secrets/setup-github-secrets.sh (dotenv bundles + secret set)
#   .gitea/workflows/ci.yml                        (ROOT_REPO, for Renovate)
#
# Edit THIS file to add/remove a bundle or a secret — nothing else hardcodes them.

# The repo (a monorepo since 2026-12; the services are folders in it). Owns the
# Actions secrets + runner registration, and is the default-branch /
# workflow_dispatch target.
ROOT_REPO="dexPendulum"

# One entry per encrypted dotenv bundle. Fields: dir|dotenv_secret
#   dir           folder from the repo root ("." = root)
#   dotenv_secret name of the DOTENV_PRIVATE_KEY_* Actions secret built from
#                 <dir>/.env.keys
ENV_BUNDLES=(
  ".|DOTENV_PRIVATE_KEY_ROOT"
  "dexUnifiedApi|DOTENV_PRIVATE_KEY_UNIFIED_API"
  "dexTakerController|DOTENV_PRIVATE_KEY_TAKER_CONTROLLER"
  "dexMonitor|DOTENV_PRIVATE_KEY_MONITOR"
  "dexFiatController|DOTENV_PRIVATE_KEY_FIAT_CONTROLLER"
)

# Plain secrets read from the root .env by name (grep '^NAME=' .env | cut -d= -f2-).
ENV_SECRETS=( "GH_PAT" )

# Secrets read from deploy/provision/.env.vps by indirect expansion (preserves
# multi-line quoted values like the SSH key and known_hosts).
VPS_SECRETS=(
  "VPS_SSH_PRIVATE_KEY"
  "VPS_SSH_KNOWN_HOSTS"
  "VPS_SSH_HOST"
  "VPS_SSH_USER"
  "VPS_REPO_DIR"
)

# --- helpers: split a "dir|dotenv_secret" ENV_BUNDLES entry on '|' ------------
bundle_dir()    { printf '%s' "${1%%|*}"; }
bundle_secret() { printf '%s' "${1##*|}"; }

# .env.keys path for a repo dir: "." -> ".env.keys", else "<dir>/.env.keys".
keys_file_for_dir() {
  if [[ "$1" == "." ]]; then printf '.env.keys'; else printf '%s/.env.keys' "$1"; fi
}
