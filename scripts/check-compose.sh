#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

export FSS_APP_IMAGE=registry.example.invalid/fss/app@sha256:0000000000000000000000000000000000000000000000000000000000000000
export FSS_FRONTEND_IMAGE=registry.example.invalid/fss/frontend@sha256:0000000000000000000000000000000000000000000000000000000000000000
export FSS_DB_IMAGE=registry.example.invalid/fss/db@sha256:0000000000000000000000000000000000000000000000000000000000000000

production=$(cat <<'JQ'
  .services as $s |
  ([$s[] | has("build")] | any | not) and
  ($s | has("local-init") or has("local-account") or has("local-access") | not) and
  ([$s.frontend.image, $s.app.image, $s.db.image] | map(contains("@sha256:")) | all) and
  ($s.app.image == $s.migrate.image) and
  ($s.frontend.ports | length) == 1 and ($s.frontend.ports[0].target == 8443) and
  ([$s.app.volumes[] | select(.target == "/app/uploads" and .type == "bind" and (.bind.create_host_path | not))] | length) == 1 and
  ([$s.app, $s.db, $s.migrate] | map(has("ports")) | any | not)
JQ
)

local_services=$(cat <<'JQ'
  .services as $s |
  ($s["local-init"].network_mode == "none") and
  ($s["local-init"].read_only and $s["local-init"].user == "0:0") and
  ($s["local-account"].depends_on.migrate.condition == "service_completed_successfully") and
  ($s.app.depends_on["local-account"].condition == "service_completed_successfully") and
  ($s.db.depends_on["local-init"].condition == "service_completed_successfully") and
  ($s.frontend.ports[0].host_ip == "127.0.0.1") and
  ([$s.app, $s.db, $s.migrate, $s.frontend] | all(.volumes | all(
    if (.target | startswith("/run/fss/") or . == "/app/uploads" or . == "/var/lib/postgresql/data")
    then .type == "volume" else true end))) and
  ($s.app.environment.FSS_UPLOAD_CHUNK_BYTES == $s.frontend.environment.FSS_UPLOAD_CHUNK_BYTES)
JQ
)

unset COMPOSE_FILE COMPOSE_PROFILES
compose=(docker compose --env-file .env.example --profile '*')

check_config() {
    local rules=$1
    shift
    "${compose[@]}" "$@" config --format json | jq -e "$rules" >/dev/null
}

check_config "$local_services"
check_config "$production" -f compose.yaml -f compose.production.yaml
check_config true -f compose.yaml
printf '%s\n' 'Compose configurations are valid.'
