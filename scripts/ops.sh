#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
umask 077

fail() { printf '%s\n' "$*" >&2; exit 1; }

action=${1:-}
if [[ $# -gt 0 ]]; then shift; fi
case $action in
    deploy|backup|restore-test|monitor|maintenance|account) ;;
    *) fail 'Usage: bash scripts/ops.sh deploy|backup|restore-test|monitor|maintenance|account [arguments]' ;;
esac

manifest=${FSS_RELEASE_MANIFEST:-release/manifest.json}
project=${COMPOSE_PROJECT_NAME:-fss}
state=${FSS_OPS_STATE_DIR:-/var/lib/fss-operations}
paused_app="$state/backup-paused-app"
uploads=${FSS_UPLOADS_HOST_PATH:-/srv/fss/uploads}
database=${POSTGRES_DB:-fss}
install -d -m 0700 -- "$state"
exec 9>"$state/maintenance.lock"
flock -w 300 9

resume_app() {
    local app_id=$1 health attempt
    docker start "$app_id" || return 1
    for ((attempt = 0; attempt < 40; attempt++)); do
        health=$(docker inspect --format '{{.State.Health.Status}}' "$app_id") || return 1
        if [[ $health == healthy ]]; then return 0; fi
        sleep 2
    done
    printf '%s\n' 'Application did not become healthy after the backup window.' >&2
    return 1
}

recover_backup() {
    [[ -e $paused_app ]] || return 0
    local paused_project app_id current
    if ! read -r paused_project app_id <"$paused_app" ||
        [[ $paused_project != "$project" || ! $app_id =~ ^[a-f0-9]{64}$ ]]; then
        printf '%s\n' 'Invalid backup recovery marker or unexpected Compose project.' >&2
        return 1
    fi
    current=$(docker ps --all --no-trunc --quiet \
        --filter "label=com.docker.compose.project=$project" \
        --filter label=com.docker.compose.service=app \
        --filter label=com.docker.compose.oneoff=False) || return 1
    if [[ $current == "$app_id" ]]; then
        resume_app "$app_id" || return 1
    elif [[ $current == *$'\n'* ]]; then
        printf '%s\n' 'Multiple application containers found during backup recovery.' >&2
        return 1
    else
        printf '%s\n' 'Discarding a backup marker for a removed application container.' >&2
    fi
    rm -- "$paused_app" && sync -f -- "$state"
}

recover_backup
: "${FSS_SECRETS_DIR:?set the provisioned TLS and bootstrap directory}"
: "${FSS_PUBLIC_ORIGIN:?set the canonical public HTTPS origin}"
version=$(jq -er '.version | strings | select(test("^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$"))' "$manifest")
export FSS_RELEASE_VERSION=$version
image_pattern='^[A-Za-z0-9][A-Za-z0-9._:/-]+@sha256:[a-f0-9]{64}$'
FSS_APP_IMAGE=$(jq -er --arg regex "$image_pattern" '.appImage | strings | select(test($regex))' "$manifest")
FSS_FRONTEND_IMAGE=$(jq -er --arg regex "$image_pattern" '.frontendImage | strings | select(test($regex))' "$manifest")
FSS_DB_IMAGE=$(jq -er --arg regex "$image_pattern" '.dbImage | strings | select(test($regex))' "$manifest")
export FSS_APP_IMAGE FSS_FRONTEND_IMAGE FSS_DB_IMAGE

compose=(docker compose -p "$project" -f compose.yaml -f compose.production.yaml)

sql() {
    "${compose[@]}" exec -T db psql -X -qAt -v ON_ERROR_STOP=1 -U postgres -d "$database" "$@"
}

validate_volume() {
    local expected_device=${FSS_UPLOADS_FS_UUID:?set the uploads filesystem UUID}
    [[ -d $uploads && ! -L $uploads && $uploads = /* ]] || fail 'Missing uploads directory.'
    [[ $(findmnt -T "$uploads" -nro UUID) == "$expected_device" ]] || fail 'Unexpected filesystem for uploads.'
    [[ $(stat -c '%u:%g:%a' "$uploads") == 10001:10001:700 ]] || fail 'Unexpected uploads owner or mode.'
}

backup() (
    validate_volume
    : "${RESTIC_REPOSITORY:?set the encrypted backup destination}"
    local work volume_id schema app_id frontend_id db_id app_image frontend_image db_image running_app
    work=$(mktemp -d -- "${FSS_BACKUP_STAGING_DIR:-$state}/backup.XXXXXX")
    finish_backup() {
        local result=$1 cleanup_status=0 resume_status=0
        if [[ $action == backup ]]; then recover_backup || resume_status=$?; fi
        rm -r -- "$work" || cleanup_status=$?
        if (( result == 0 )); then result=$cleanup_status; fi
        if (( result == 0 )); then result=$resume_status; fi
        exit "$result"
    }

    trap 'finish_backup "$?"' EXIT
    if [[ $action == backup ]]; then
        running_app=$("${compose[@]}" ps --status running --no-trunc -q app)
        if [[ -n $running_app ]]; then
            [[ $running_app =~ ^[a-f0-9]{64}$ ]] || fail 'Unexpected ID of the running application.'
            printf '%s %s\n' "$project" "$running_app" >"$paused_app.pending"
            mv -f -- "$paused_app.pending" "$paused_app"
            sync -f -- "$state"
            docker stop "$running_app"
        fi
    fi
    volume_id=$(sql -c 'SELECT volume_id FROM fss.storage_identity WHERE singleton')
    [[ -n $volume_id && $(cat -- "$uploads/.volume-id") == "$volume_id" ]] || fail 'The database and upload volume do not match.'
    schema=$(sql -c 'SELECT max(version_id) FROM fss.goose_db_version WHERE is_applied')
    [[ $schema =~ ^[0-9]+$ ]] || fail 'Could not determine migration version.'
    app_id=$("${compose[@]}" ps --all -q app)
    frontend_id=$("${compose[@]}" ps --all -q frontend)
    db_id=$("${compose[@]}" ps --all -q db)
    app_image=$(docker inspect --format '{{.Config.Image}}' "$app_id")
    frontend_image=$(docker inspect --format '{{.Config.Image}}' "$frontend_id")
    db_image=$(docker inspect --format '{{.Config.Image}}' "$db_id")
    version=$(docker inspect --format '{{index .Config.Labels "org.opencontainers.image.version"}}' "$app_id")
    "${compose[@]}" exec -T db pg_dump -U postgres --format=custom "$database" >"$work/database.dump"
    tar -C "$uploads" -cf "$work/uploads.tar" .
    (
        cd "$work"
        jq -n --arg volume "$volume_id" --arg version "$version" --arg schema "$schema" \
            --arg app "$app_image" --arg frontend "$frontend_image" --arg db "$db_image" \
            '{volumeId: $volume, version: $version, schemaVersion: $schema, appImage: $app, frontendImage: $frontend, dbImage: $db}' >manifest.json
        sha256sum database.dump uploads.tar manifest.json >SHA256SUMS
    )
    if [[ $action == backup ]]; then recover_backup; fi
    (
        cd "$work"
        restic backup --tag fss -- database.dump uploads.tar SHA256SUMS manifest.json
    )
    date +%s >"$state/last-backup"
    trap - EXIT
    finish_backup 0
)

check_release_config() {
    "${compose[@]}" config --format json | jq -e '[.services[] | has("build")] | any | not' >/dev/null
}

verify_leaf() {
    local cert=$1 uid=$2 public_from_cert public_from_key
    [[ ! -L $cert.key && $(stat -c '%u:%a' -- "$cert.key") == "$uid:400" ]] || fail "Unexpected private key permissions for $cert."
    openssl x509 -in "$cert.crt" -noout -checkend 0 >/dev/null
    public_from_cert=$(openssl x509 -in "$cert.crt" -noout -pubkey)
    public_from_key=$(openssl pkey -in "$cert.key" -pubout)
    [[ $public_from_cert == "$public_from_key" ]] || fail "Private key does not match $cert."
}

probe_public_api() {
    local response
    local -a request=(curl --disable --silent --show-error --proto '=https' --max-time 15)
    if ! "${request[@]}" --fail "$FSS_PUBLIC_ORIGIN/" >/dev/null; then
        printf '%s\n' 'Public HTTPS unavailable.' >&2
        return 1
    fi
    if ! response=$("${request[@]}" --max-filesize 16384 --write-out $'\n%{http_code}' \
        "$FSS_PUBLIC_ORIGIN/api/session"); then
        printf '%s\n' 'Public API HTTPS request failed.' >&2
        return 1
    fi
    if [[ ${response##*$'\n'} != 401 ]] ||
        ! jq -es 'length == 1 and (.[0] | type == "object" and .code == "authentication_required")' \
            >/dev/null <<<"${response%$'\n'*}"; then
        printf '%s\n' 'Public API did not return 401 authentication_required.' >&2
        return 1
    fi
}

deploy() (
    local hostname origin_check expected_port client chain app_id frontend_id deploy_status edge_bridge=${FSS_EDGE_BRIDGE:-fss-edge}
    local db_id has_storage_identity identity_count=0 existing_upload
    local -a running=()
    validate_volume
    check_release_config
    [[ $edge_bridge =~ ^[a-zA-Z0-9_-]{1,15}$ ]] || fail 'Invalid frontend bridge interface name.'
    for chain in DOCKER-USER INPUT; do
        iptables -C "$chain" -i "$edge_bridge" -m conntrack --ctstate NEW -j REJECT ||
            fail "Install the documented frontend egress rule in $chain before opening traffic."
    done
    origin_check='^https://([a-z0-9][a-z0-9.-]+)(:([1-9][0-9]{0,4}))?$'
    [[ $FSS_PUBLIC_ORIGIN =~ $origin_check ]] || fail 'A canonical HTTPS DNS origin is required.'
    hostname=${BASH_REMATCH[1]}
    expected_port=${BASH_REMATCH[3]:-443}
    [[ $expected_port == "${FSS_PUBLIC_HTTPS_PORT:-443}" ]] || fail 'Public HTTPS port does not match the configured origin.'
    [[ $(cat -- "$FSS_SECRETS_DIR/frontend/hostname.conf") == "server_name $hostname;" ]] ||
        fail 'Nginx host configuration does not match the public origin.'
    verify_leaf "$FSS_SECRETS_DIR/frontend/public" 101
    verify_leaf "$FSS_SECRETS_DIR/frontend/client" 101
    verify_leaf "$FSS_SECRETS_DIR/app/server" 10001
    verify_leaf "$FSS_SECRETS_DIR/postgres/server" 999
    verify_leaf "$FSS_SECRETS_DIR/app-db/client" 10001
    verify_leaf "$FSS_SECRETS_DIR/migrator/client" 10001
    verify_leaf "$FSS_SECRETS_DIR/operator/client" 10001
    [[ ! -L $FSS_SECRETS_DIR/postgres/bootstrap-password &&
        $(stat -c '%u:%a' -- "$FSS_SECRETS_DIR/postgres/bootstrap-password") == 999:400 &&
        -s $FSS_SECRETS_DIR/postgres/bootstrap-password ]] || fail 'Missing PostgreSQL bootstrap secret or unexpected permissions.'
    [[ -s $FSS_SECRETS_DIR/operator/password-blocklist.txt ]] || fail 'Missing operator password blocklist.'
    if cmp -s deploy/password-blocklist.dev.txt "$FSS_SECRETS_DIR/operator/password-blocklist.txt"; then
        fail 'Replace the development password fixture with the provisioned production blocklist.'
    fi
    [[ $(openssl x509 -in "$FSS_SECRETS_DIR/frontend/public.crt" -noout -checkhost "$hostname") == "Hostname $hostname does match certificate" ]] ||
        fail 'Public certificate does not match the hostname.'
    openssl verify -CAfile "$FSS_SECRETS_DIR/frontend/ca.crt" -purpose sslserver -verify_hostname app \
        "$FSS_SECRETS_DIR/app/server.crt"
    openssl verify -CAfile "$FSS_SECRETS_DIR/app/ca.crt" -purpose sslclient -verify_hostname frontend \
        "$FSS_SECRETS_DIR/frontend/client.crt"
    for client in app-db migrator operator; do
        openssl verify -CAfile "$FSS_SECRETS_DIR/$client/ca.crt" -purpose sslserver -verify_hostname db \
            "$FSS_SECRETS_DIR/postgres/server.crt"
        openssl verify -CAfile "$FSS_SECRETS_DIR/postgres/ca.crt" -purpose sslclient "$FSS_SECRETS_DIR/$client/client.crt"
    done
    "${compose[@]}" pull app frontend migrate db

    app_id=$("${compose[@]}" ps --status running -q app)
    frontend_id=$("${compose[@]}" ps --status running -q frontend)
    [[ -z $app_id ]] || running+=("$app_id")
    [[ -z $frontend_id ]] || running+=("$frontend_id")
    trap '
        deploy_status=$?
        if (( ${#running[@]} > 0 )); then
            docker start "${running[@]}" || printf "%s\n" "Could not restart all previously running containers." >&2
        fi
        exit "$deploy_status"
    ' EXIT
    "${compose[@]}" stop frontend app
    db_id=$("${compose[@]}" ps --status running -q db)
    if [[ -n $db_id ]]; then
        has_storage_identity=$(sql -c "SELECT to_regclass('fss.storage_identity') IS NOT NULL")
        case $has_storage_identity in
            t) identity_count=$(sql -c 'SELECT count(*) FROM fss.storage_identity') ;;
            f) ;;
            *) fail 'Could not determine whether the storage identity table exists.' ;;
        esac
        [[ $identity_count =~ ^[0-9]+$ ]] || fail 'Could not determine the number of storage identities.'
    fi
    if [[ $identity_count == 1 ]]; then
        backup
    else
        existing_upload=$(find "$uploads" -mindepth 1 -print -quit)
        [[ -z $existing_upload ]] || fail 'Existing uploads require a matching SQL backup.'
    fi
    trap - EXIT
    "${compose[@]}" up -d --no-build --wait --wait-timeout 100 db
    "${compose[@]}" run --rm --no-deps migrate
    "${compose[@]}" up -d --no-build --wait --wait-timeout 100 app frontend
    probe_public_api
)

restore_test() {
    local snapshot=${1:-} target=${2:-} restore_secrets live_secrets
    [[ $# == 2 && $snapshot =~ ^[a-f0-9]{8,64}$ && $target = /* && ! -e $target && ! -L $target ]] ||
        fail 'Use restore-test <snapshot ID> <new absolute test directory>.'
    : "${FSS_RESTORE_SECRETS_DIR:?set separate development database credentials}"
    restore_secrets=$(realpath -e -- "$FSS_RESTORE_SECRETS_DIR")
    live_secrets=$(realpath -e -- "$FSS_SECRETS_DIR")
    [[ $restore_secrets != "$live_secrets" ]] ||
        fail 'Restore testing needs separate credentials.'
    export FSS_SECRETS_DIR=$restore_secrets
    export FSS_UPLOADS_HOST_PATH=$target/uploads
    export FSS_POSTGRES_HOST_PATH=$target/postgres
    uploads=$FSS_UPLOADS_HOST_PATH
    mkdir -m 0700 -- "$target"
    install -d -m 0700 -o 999 -g 999 -- "$FSS_POSTGRES_HOST_PATH"
    install -d -m 0700 -o 10001 -g 10001 -- "$uploads"
    compose=(docker compose -p "fss-restore-${snapshot:0:8}" -f compose.yaml -f compose.production.yaml)
    [[ -z $("${compose[@]}" ps --all -q) ]] || fail 'A restore with this snapshot ID already exists.'
    restic restore "$snapshot" --verify --target "$target/restic"
    local recovered="$target/restic" expected_id actual_id restored
    ( cd "$recovered"; sha256sum --strict -c SHA256SUMS )
    tar -xf "$recovered/uploads.tar" --no-same-owner --no-same-permissions -C "$uploads"
    [[ -z $(find "$uploads" ! -type d ! -type f -print -quit) ]] || fail 'Unexpected file type in restored volume.'
    expected_id=$(jq -er '.volumeId | strings' "$recovered/manifest.json")
    [[ $(cat "$uploads/.volume-id") == "$expected_id" ]] || fail 'Restored upload archive has a different volume ID.'
    chown -R 10001:10001 -- "$uploads"
    "${compose[@]}" up -d --no-build --wait --wait-timeout 100 db
    sql -c 'DROP SCHEMA fss CASCADE'
    "${compose[@]}" exec -T db pg_restore -U postgres --exit-on-error --single-transaction --dbname="$database" \
        <"$recovered/database.dump"
    actual_id=$(sql -c 'SELECT volume_id FROM fss.storage_identity WHERE singleton')
    [[ $actual_id == "$expected_id" ]] || fail 'The restored database and volume do not match.'
    sql -c "BEGIN; UPDATE fss.users SET enabled = false, credential_version = credential_version + 1;
        UPDATE fss.sessions SET revoked_at = clock_timestamp() WHERE revoked_at IS NULL; COMMIT;"
    restored=$(sql -F $'\t' -c "SELECT stored_file_name, ownership_token, encode(sha256, 'hex')
        FROM fss.file_metadata WHERE state = 'ready'")
    while IFS=$'\t' read -r key owner digest; do
        [[ -n $key ]] || continue
        [[ $key =~ ^[a-f0-9]{32}$ && $owner =~ ^[a-f0-9]{32}$ && $digest =~ ^[a-f0-9]{64}$ ]] ||
            fail 'Invalid restored metadata.'
        [[ -f $uploads/$key/.owner-$owner && ! -s $uploads/$key/.owner-$owner ]] ||
            fail 'Ownership marker mismatch.'
        ( cd "$uploads/$key"; printf '%s  data\n' "$digest" | sha256sum --strict -c - )
    done <<<"$restored"
    printf 'Isolated database and uploads verified at %s. All restored accounts are disabled.\n' "$target"
}

monitor() {
    local now age percent certificate deletes app_id alert=0
    now=$(date +%s)
    probe_public_api || alert=1
    app_id=$("${compose[@]}" ps --status running -q app) || app_id=
    if [[ -z $app_id || $(docker inspect --format '{{.State.Health.Status}}' "$app_id") != healthy ]]; then
        printf '%s\n' 'App health check has failed.' >&2; alert=1
    fi
    for metric in pcent ipcent; do
        percent=$(df --output="$metric" -- "$uploads" | awk 'NR == 2 {gsub(/%/,""); print $1}')
        if (( percent >= 80 )); then
            printf 'Uploads filesystem %s is %s%% used.\n' "$metric" "$percent" >&2; alert=1
        fi
    done
    age=$(cat "$state/last-backup" 2>/dev/null || printf 0)
    if (( now - age > 26 * 3600 )); then
        printf '%s\n' 'No successful backup in the last 26 hours.' >&2; alert=1
    fi
    deletes=$(sql -c "SELECT COALESCE(max(n), 0) FROM (
        SELECT count(*) n FROM fss.audit_events WHERE operation = 'delete' AND result = 'hidden'
        AND created_at >= clock_timestamp() - interval '5 minutes' GROUP BY user_id
    ) events") || deletes=-1
    if (( deletes < 0 || deletes >= 100 )); then
        printf '%s\n' 'Deletion audit exceeded the alert threshold or is unavailable.' >&2; alert=1
    fi
    for certificate in frontend/public frontend/client app/server postgres/server app-db/client migrator/client operator/client; do
        if ! openssl x509 -in "$FSS_SECRETS_DIR/$certificate.crt" -noout -checkend 2592000 >/dev/null; then
            printf 'Certificate %s expires within 30 days or is unavailable.\n' "$certificate" >&2; alert=1
        fi
    done
    return "$alert"
}

case $action in
    deploy) deploy ;;
    backup) backup ;;
    restore-test) restore_test "$@" ;;
    monitor) monitor ;;
    maintenance) sql -f - <deploy/postgres/maintenance.sql ;;
    account) "${compose[@]}" run --rm --no-deps operator account "$@" ;;
esac
