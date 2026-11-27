#!/usr/bin/env bash
set -euo pipefail

root=$(mktemp -d)
trap 'rm -r -- "$root"' EXIT
mkdir -p "$root/scripts" "$root/bin" "$root/uploads" "$root/state" \
    "$root/secrets/frontend" "$root/secrets/postgres" "$root/secrets/operator"
cp "$(dirname "$0")/ops.sh" "$root/scripts/"
REAL_DATE=$(command -v date)
REAL_FIND=$(command -v find)
REAL_RM=$(command -v rm)
REAL_STAT=$(command -v stat)
export REAL_DATE REAL_FIND REAL_RM REAL_STAT CLEANUP_FAILURE=no
export PATH="$root/bin:$PATH" CALLS="$root/calls"
export FSS_RELEASE_MANIFEST="$root/release.json" FSS_SECRETS_DIR="$root/secrets"
export FSS_PUBLIC_ORIGIN=https://fss.test FSS_PUBLIC_HTTPS_PORT=443
export FSS_OPS_STATE_DIR="$root/state" FSS_UPLOADS_HOST_PATH="$root/uploads" FSS_UPLOADS_FS_UUID=test-fs
export RESTIC_REPOSITORY="$root/repository" FSS_BACKUP_STAGING_DIR="$root/state"
export NOW=1800000000 APP_RUNNING FRONTEND_RUNNING FAILURE
printf -v OLD_APP_ID '%064d' 1
printf -v NEW_APP_ID '%064d' 2
export OLD_APP_ID NEW_APP_ID CURRENT_APP_ID=$OLD_APP_ID API_STATUS=401
export COMPOSE_PROJECT_NAME=fss
export PAUSED_APP="$root/state/backup-paused-app"
export MARKER_SYNCED="$root/state-sync"
export API_BODY='{"code":"authentication_required"}'
printf '%s\n' "$NOW" >"$root/state/last-backup"
printf '%s\n' 'volume-1' >"$root/uploads/.volume-id"
printf '%s\n' 'server_name fss.test;' >"$root/secrets/frontend/hostname.conf"
printf '%s\n' fixture >"$root/secrets/postgres/bootstrap-password"
printf '%s\n' fixture >"$root/secrets/operator/password-blocklist.txt"

cat >"$root/bin/stub" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
case ${0##*/} in
    curl)
        printf 'curl %s\n' "$*" >>"$CALLS"
        if [[ ${!#} == "$FSS_PUBLIC_ORIGIN/" ]]; then
            printf '%s\n' '<html></html>'
        elif [[ ${!#} == "$FSS_PUBLIC_ORIGIN/api/session" ]]; then
            [[ $1 == --disable && " $* " != *' --fail '* && " $* " == *' --proto =https '* ]] || exit 99
            printf '%s\n%s' "$API_BODY" "$API_STATUS"
            [[ $FAILURE != curl ]] || exit 60
        else
            exit 99
        fi ;;
    iptables) exit 0 ;;
    sync)
        printf 'sync %s\n' "$*" >>"$CALLS"
        [[ $* == "-f -- $FSS_OPS_STATE_DIR" ]] || exit 99
        if [[ -e $PAUSED_APP ]]; then cp "$PAUSED_APP" "$MARKER_SYNCED"; fi ;;
    findmnt) printf '%s\n' test-fs ;;
    find)
        [[ ${FAILURE:-} != find-uploads || $1 != "$FSS_UPLOADS_HOST_PATH" ]] || exit 23
        exec "$REAL_FIND" "$@" ;;
    rm)
        [[ $CLEANUP_FAILURE != yes || ${!#} != "$FSS_BACKUP_STAGING_DIR"/backup.* ]] || exit 24
        exec "$REAL_RM" "$@" ;;
    stat)
        case ${!#} in
            */uploads) printf '%s\n' 10001:10001:700 ;;
            */secrets/frontend/*) printf '%s\n' 101:400 ;;
            */secrets/postgres/*) printf '%s\n' 999:400 ;;
            *) printf '%s\n' 10001:400 ;;
        esac ;;
    openssl)
        case " $* " in
            *' -checkhost '*) printf 'Hostname %s does match certificate\n' "${!#}" ;;
            *' -pubkey '*|*' -pubout '*) printf '%s\n' public-key ;;
        esac ;;
    date)
        if [[ $# == 1 && $1 == +%s ]]; then printf '%s\n' "$NOW"; else exec "$REAL_DATE" "$@"; fi ;;
    df) printf 'head\n10%%\n' ;;
    restic)
        printf 'restic %s\n' "$*" >>"$CALLS"
        [[ ! -e $PAUSED_APP ]] || exit 98
        [[ $("$REAL_STAT" -c '%a' .) == 700 ]] || exit 98
        sha256sum --strict -c SHA256SUMS >/dev/null
        [[ $FAILURE != restic ]] || exit 17 ;;
    docker)
        printf 'docker %s\n' "$*" >>"$CALLS"
        case $1 in
            start) [[ $FAILURE != start ]] || exit 25; exit 0 ;;
            stop)
                [[ $2 == "$OLD_APP_ID" ]] || exit 99
                cmp "$PAUSED_APP" "$MARKER_SYNCED"
                exit 0 ;;
            ps)
                case "$*" in
                    'ps --all --no-trunc --quiet --filter label=com.docker.compose.project=fss --filter label=com.docker.compose.service=app --filter label=com.docker.compose.oneoff=False')
                        printf '%s\n' "$CURRENT_APP_ID" ;;
                    *) exit 99 ;;
                esac
                exit 0 ;;
            inspect)
                case $3 in
                    '{{.Config.Image}}') printf '%s\n' registry.test/fss:previous ;;
                    '{{.State.Health.Status}}') printf '%s\n' healthy ;;
                    *org.opencontainers.image.version*) printf '%s\n' previous ;;
                    *) exit 99 ;;
                esac
                exit 0 ;;
            compose) shift ;;
            *) exit 99 ;;
        esac
        [[ $1 == -p && $2 == fss && $3 == -f && $4 == compose.yaml && $5 == -f && $6 == compose.production.yaml ]] || exit 99
        shift 6
        case "$*" in
            'config --format json')
                printf '%s\n' '{"services":{"app":{"volumes":[{"target":"/app/uploads"}]}}}' ;;
            'pull app frontend migrate db'|'stop app'|'stop frontend app') ;;
            'ps --status running -q app') if [[ $APP_RUNNING == yes ]]; then printf '%s\n' old-app; fi ;;
            'ps --status running --no-trunc -q app') if [[ $APP_RUNNING == yes ]]; then printf '%s\n' "$OLD_APP_ID"; fi ;;
            'ps --status running -q frontend') if [[ $FRONTEND_RUNNING == yes ]]; then printf '%s\n' old-frontend; fi ;;
            'ps --status running -q db')
                [[ $FAILURE != ps-db ]] || exit 20
                if [[ $FAILURE != find-uploads ]]; then printf '%s\n' old-db; fi ;;
            'ps --all -q db') printf '%s\n' old-db ;;
            'ps --all -q app') printf '%s\n' old-app ;;
            'ps --all -q frontend') printf '%s\n' old-frontend ;;
            'exec -T db psql '*"to_regclass("*)
                [[ $FAILURE != check-storage-table ]] || exit 21
                printf '%s\n' t ;;
            'exec -T db psql '*"SELECT count(*) FROM fss.storage_identity")
                [[ $FAILURE != check-storage-count ]] || exit 22
                printf '%s\n' 1 ;;
            'exec -T db psql '*"SELECT volume_id FROM fss.storage_identity WHERE singleton") printf '%s\n' volume-1 ;;
            'exec -T db psql '*"SELECT max(version_id) FROM fss.goose_db_version WHERE is_applied") printf '%s\n' 1 ;;
            'exec -T db psql '*"fss.audit_events"*) printf '%s\n' 0 ;;
            'exec -T db pg_dump '*)
                [[ $FAILURE != dump ]] || exit 26
                if [[ $FAILURE == power-loss ]]; then kill -KILL "$PPID"; exit 137; fi
                printf '%s\n' dump ;;
            'up -d --no-build --wait --wait-timeout 100 db'|'up -d --no-build --wait --wait-timeout 100 app frontend') ;;
            'run --rm --no-deps migrate')
                [[ $FAILURE != migrate ]] || exit 18
                if [[ $FAILURE == migration-power-loss ]]; then kill -KILL "$PPID"; exit 137; fi ;;
            *) printf 'Unexpected Docker invocation: %s\n' "$*" >&2; exit 99 ;;
        esac ;;
    *) exit 99 ;;
esac
SH
for command in curl sync iptables findmnt find rm stat openssl date df restic docker; do
    cp "$root/bin/stub" "$root/bin/$command"
    chmod +x "$root/bin/$command"
done

release() {
    local digest
    printf -v digest '%064d' 0
    jq -n --arg digest "$digest" '
        def image($name): "registry.test/fss/" + $name + "@sha256:" + $digest;
        {version:"current", appImage:image("app"), frontendImage:image("frontend"), dbImage:image("db")}
    ' >"$FSS_RELEASE_MANIFEST"
}

run_ops() {
    local action=$1 expected_status=$2 actual_status=0
    : >"$CALLS"
    bash "$root/scripts/ops.sh" "$action" >"$root/output" 2>&1 || actual_status=$?
    if [[ $actual_status != "$expected_status" ]]; then
        printf 'Expected %s to return %s, got %s\n' "$action" "$expected_status" "$actual_status" >&2
        cat "$root/output" "$CALLS" >&2
        exit 1
    fi
}

expect_no_call() {
    if grep -E -- "$1" "$CALLS" >&2; then
        printf 'Unexpected operation matching %s\n' "$1" >&2
        exit 1
    fi
}

release
FAILURE=restic APP_RUNNING=yes FRONTEND_RUNNING=yes
run_ops deploy 17
[[ $(grep '^docker start ' "$CALLS") == 'docker start old-app old-frontend' ]]
expect_no_call 'up -d|run --rm --no-deps migrate'
[[ -z $(find "$root/state" -maxdepth 1 -type d -name 'backup.*' -print -quit) ]]

APP_RUNNING=no
run_ops deploy 17
[[ $(grep '^docker start ' "$CALLS") == 'docker start old-frontend' ]]

APP_RUNNING=yes FRONTEND_RUNNING=no
run_ops deploy 17
[[ $(grep '^docker start ' "$CALLS") == 'docker start old-app' ]]

APP_RUNNING=no
run_ops deploy 17
expect_no_call '^docker start '

FAILURE=migrate APP_RUNNING=yes FRONTEND_RUNNING=yes
run_ops deploy 18
grep -q 'run --rm --no-deps migrate' "$CALLS"
expect_no_call '^docker start |up .* app frontend'
[[ ! -e $PAUSED_APP ]]

FAILURE=
run_ops deploy 0
expected=$(printf '%s\n' 'run --rm --no-deps migrate' 'up -d --no-build --wait --wait-timeout 100 app frontend')
actual=$(sed -nE 's/.* (run .* migrate|up .* app frontend)$/\1/p' "$CALLS")
[[ $actual == "$expected" ]]
expect_no_call '^docker start |--remove-orphans|--volumes'
run_ops monitor 0
expect_no_call '\.Config.Env|^docker start '

for failure in ps-db:20 check-storage-table:21 check-storage-count:22 find-uploads:23; do
    FAILURE=${failure%:*}
    run_ops deploy "${failure#*:}"
    [[ $(grep '^docker start ' "$CALLS") == 'docker start old-app old-frontend' ]]
    expect_no_call 'restic backup|up -d|run --rm --no-deps migrate'
done

CLEANUP_FAILURE=yes FAILURE=
run_ops backup 24
[[ $(grep -E '^docker (stop|start) |^restic backup' "$CALLS") == \
    "$(printf 'docker stop %s\ndocker start %s\nrestic backup --tag fss -- database.dump uploads.tar SHA256SUMS manifest.json' "$OLD_APP_ID" "$OLD_APP_ID")" ]]
grep -q "docker inspect --format {{.State.Health.Status}} $OLD_APP_ID$" "$CALLS"
[[ ! -e $PAUSED_APP ]]

FAILURE=restic
run_ops backup 17
[[ $(grep '^docker start ' "$CALLS") == "docker start $OLD_APP_ID" ]]
[[ ! -e $PAUSED_APP ]]

APP_RUNNING=no FAILURE=
run_ops backup 24
expect_no_call '^docker (start|stop) '
[[ ! -e $PAUSED_APP ]]

CLEANUP_FAILURE=no APP_RUNNING=yes
FAILURE=dump
run_ops backup 26
[[ $(grep '^docker start ' "$CALLS") == "docker start $OLD_APP_ID" && ! -e $PAUSED_APP ]]
expect_no_call '^restic backup'

FAILURE=power-loss
run_ops backup 137
[[ $(cat "$PAUSED_APP") == "fss $OLD_APP_ID" ]]
expect_no_call '^docker start |^restic backup'

FAILURE=start
run_ops monitor 1
[[ -e $PAUSED_APP ]]
expect_no_call '^curl '

FAILURE=
FSS_RELEASE_MANIFEST="$root/missing.json" run_ops monitor 2
[[ $(grep '^docker start ' "$CALLS") == "docker start $OLD_APP_ID" && ! -e $PAUSED_APP ]]
expect_no_call '^curl '

FAILURE=migration-power-loss
run_ops deploy 137
[[ ! -e $PAUSED_APP ]]
expect_no_call '^docker start '
FAILURE=
APP_RUNNING=no
run_ops monitor 1
expect_no_call '^docker start '
APP_RUNNING=yes

printf 'fss %s\n' "$OLD_APP_ID" >"$PAUSED_APP"
CURRENT_APP_ID=$(printf '%s\n%s' "$OLD_APP_ID" "$NEW_APP_ID")
run_ops monitor 1
[[ -e $PAUSED_APP ]]
expect_no_call '^docker start |^curl '

CURRENT_APP_ID=$NEW_APP_ID
run_ops monitor 0
[[ ! -e $PAUSED_APP ]]
expect_no_call '^docker start '
CURRENT_APP_ID=$OLD_APP_ID

for action in deploy monitor; do
    grep_error='Public API did not return 401 authentication_required.'
    API_STATUS=502 run_ops "$action" 1
    grep -Fq "$grep_error" "$root/output"
    API_STATUS=302 run_ops "$action" 1
    grep -Fq "$grep_error" "$root/output"
    API_BODY='{"code":"unavailable"}' run_ops "$action" 1
    grep -Fq "$grep_error" "$root/output"
    API_BODY='<html>not JSON</html>' run_ops "$action" 1
    grep -Fq "$grep_error" "$root/output"
    FAILURE=curl run_ops "$action" 1
    grep -Fq 'Public API HTTPS request failed.' "$root/output"
done

printf '%s\n' 'Operations regression tests passed.'
