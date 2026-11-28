#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

runtime_root=$(mktemp -d -- "${FSS_SMOKE_PARENT:-/tmp}/fss-smoke.XXXXXX")
export FSS_SECRETS_DIR=$runtime_root/secrets
export FSS_UPLOADS_HOST_PATH=$runtime_root/uploads
export FSS_POSTGRES_HOST_PATH=$runtime_root/postgres
export FSS_BIND_IP=${FSS_SMOKE_BIND_IP:-127.0.0.1}
export FSS_HTTPS_PORT=${FSS_SMOKE_PORT:-18443}
export FSS_PUBLIC_ORIGIN=https://localhost:$FSS_HTTPS_PORT
export POSTGRES_DB=fss
export COMPOSE_PROJECT_NAME=fss-smoke-${runtime_root##*.}
export COMPOSE_PROJECT_NAME=${COMPOSE_PROJECT_NAME,,}
compose=(docker compose --env-file .env.example -f compose.yaml)

cleanup() {
    local exit_code=$?
    if (( exit_code != 0 )); then
        "${compose[@]}" logs --tail=100 >&2
    fi
    "${compose[@]}" down
    rm -r -- "$runtime_root"
}
trap cleanup EXIT
(
    bootstrap=(docker compose --env-file .env.example -p "${COMPOSE_PROJECT_NAME}-bootstrap" -f compose.yaml -f compose.override.yaml)
    trap '"${bootstrap[@]}" down --volumes' EXIT
    "${bootstrap[@]}" run --build --rm --no-deps local-init
    "${bootstrap[@]}" run --no-deps --rm local-init
)
bash scripts/prepare-local.sh
"${compose[@]}" up -d --build --wait --wait-timeout 180

request() {
    local connect=()
    if [[ -n ${FSS_SMOKE_CONNECT:-} ]]; then
        connect=(--connect-to "$FSS_SMOKE_CONNECT")
    fi
    curl --silent --show-error --max-time 15 --cacert "$FSS_SECRETS_DIR/browser-ca.crt" "${connect[@]}" "$@"
}
request --fail --dump-header "$runtime_root/headers" "$FSS_PUBLIC_ORIGIN/" >"$runtime_root/index"
grep -q "frame-ancestors 'none'" "$runtime_root/headers"
grep -q "object-src 'none'" "$runtime_root/headers"
nonce=$(sed -n "s/.*style-src 'self' 'nonce-\([a-f0-9]\{32\}\)'.*/\1/p" "$runtime_root/headers")
[[ "$nonce" =~ ^[a-f0-9]{32}$ ]]
grep -Eq "<meta [^>]*content=\"$nonce\"" "$runtime_root/index"
status=$(request --output "$runtime_root/session" --write-out '%{http_code}' "$FSS_PUBLIC_ORIGIN/api/session")
[[ $status == 204 && ! -s $runtime_root/session ]]
[[ $(request --output /dev/null --write-out '%{http_code}' "$FSS_PUBLIC_ORIGIN/readyz") == 404 ]]

nginx_config=$("${compose[@]}" run --rm --no-deps \
    -e FSS_UPLOAD_CHUNK_BYTES=3145728 -e FSS_REQUEST_TIMEOUT_SECONDS=45 \
    -e FSS_DOWNLOAD_TIMEOUT_SECONDS=120 -e FSS_UPLOAD_TIMEOUT_SECONDS=150 \
    -e FSS_UPLOAD_READ_TIMEOUT_SECONDS=25 -e FSS_PROXY_LOGIN_RATE_PER_MINUTE=40 \
    -e FSS_MAX_PASSWORD_CHARACTERS=4096 frontend -T 2>/dev/null)
grep -Fq 'client_max_body_size 3145728;' <<<"$nginx_config"
grep -Fq 'client_max_body_size 72576;' <<<"$nginx_config"
grep -Fq 'proxy_read_timeout 165s;' <<<"$nginx_config"
grep -Fq 'proxy_send_timeout 25s;' <<<"$nginx_config"
grep -Fq 'rate=40r/m;' <<<"$nginx_config"
grep -Fq 'sub_filter "__FSS_REQUEST_TIMEOUT_SECONDS__" "45";' <<<"$nginx_config"
if "${compose[@]}" run --rm --no-deps -e 'FSS_UPLOAD_CHUNK_BYTES=1; return 200;' frontend -t; then
    printf '%s\n' 'Nginx accepted a malformed environment limit.' >&2
    exit 1
fi

db_sql=("${compose[@]}" exec -T db psql -X -qAt -v ON_ERROR_STOP=1 -U postgres -d "$POSTGRES_DB")
if "${db_sql[@]}" -c 'SET ROLE fss_app; CREATE TABLE fss.denied_ddl (id integer);'; then
    printf '%s\n' 'The application role unexpectedly has DDL rights.' >&2
    exit 1
fi
if "${compose[@]}" run --rm --no-deps -v "$FSS_SECRETS_DIR/app-db:/wrong-certificate:ro" \
    -e FSS_POSTGRES_CERT_FILE=/wrong-certificate/client.crt -e FSS_POSTGRES_KEY_FILE=/wrong-certificate/client.key migrate; then
    printf '%s\n' 'PostgreSQL unexpectedly accepted a certificate for another role.' >&2
    exit 1
fi
if "${compose[@]}" run --rm --no-deps -e "FSS_POSTGRES_HOST=${COMPOSE_PROJECT_NAME}-db-1" migrate; then
    printf '%s\n' 'PostgreSQL server certificate was accepted for the wrong DNS identity.' >&2
    exit 1
fi
if "${compose[@]}" run --rm --no-deps -e FSS_POSTGRES_KEY_FILE=/not-mounted/key migrate; then
    printf '%s\n' 'Missing private key was accepted.' >&2
    exit 1
fi

"${compose[@]}" run --rm --no-deps migrate &
first=$!
"${compose[@]}" run --rm --no-deps migrate &
second=$!
wait "$first"
wait "$second"

"${db_sql[@]}" <<'SQL'
INSERT INTO fss.login_attempts (scope, key, started_at, expires_at, attempts) VALUES
    (1, 'smoke-expired', now()-interval '2 hours', now()-interval '1 hour', 1),
    (1, 'smoke-current', now(), now()+interval '1 hour', 1);
INSERT INTO fss.audit_events (created_at, request_id, operation, result)
    SELECT now()-interval '91 days', 'smoke-old', 'maintenance_fixture', 'ok' FROM generate_series(1,1001);
INSERT INTO fss.audit_events (created_at, request_id, operation, result)
    VALUES (now()-interval '89 days', 'smoke-current', 'maintenance_fixture', 'ok');
SQL
"${db_sql[@]}" -f - <deploy/postgres/maintenance.sql
maintenance_ok=$("${db_sql[@]}" -c "SELECT
    (SELECT count(*) FROM fss.login_attempts WHERE key = 'smoke-expired') = 0
    AND (SELECT count(*) FROM fss.login_attempts WHERE key = 'smoke-current') = 1
    AND (SELECT count(*) FROM fss.audit_events WHERE request_id = 'smoke-old') = 1
    AND (SELECT count(*) FROM fss.audit_events WHERE request_id = 'smoke-current') = 1;")
[[ $maintenance_ok == t ]]

if [[ ${FSS_SMOKE_RUN_BROWSER_INTEGRATION:-false} == true ]]; then
    docker build --target browser-integration --iidfile "$runtime_root/browser-image" frontend
    (umask 077; openssl rand -hex 32 >"$runtime_root/browser-password")
    chown 10001:10001 "$runtime_root/browser-password"
    "${compose[@]}" run --rm --build --no-deps \
        -v "$runtime_root/browser-password:/run/fss/test-password:ro" \
        -e FSS_LOCAL_PASSWORD_FILE=/run/fss/test-password operator bootstrap-local
    docker run --rm --network "container:$("${compose[@]}" ps -q frontend)" --read-only --cap-drop ALL --security-opt no-new-privileges \
        --user 10001:10001 --tmpfs /tmp:rw,nosuid,nodev,mode=1777 \
        --tmpfs /artifacts:rw,nosuid,nodev,noexec,mode=1777 --shm-size=256m \
        -v "$runtime_root/browser-password:/run/test-password:ro" \
        -v "$FSS_SECRETS_DIR/browser-ca.crt:/run/test-ca.crt:ro" \
        -e HOME=/tmp -e FSS_TEST_OUTPUT_DIR=/artifacts -e FSS_E2E_CA_FILE=/run/test-ca.crt -e FSS_E2E_LOGIN=local -e FSS_E2E_CONNECT_PORT=8443 \
        -e "FSS_E2E_ORIGIN=$FSS_PUBLIC_ORIGIN" "$(cat "$runtime_root/browser-image")" \
        sh -ec 'export FSS_E2E_PASSWORD="$(cat /run/test-password)"; exec npm run test:e2e:integration'
fi

if [[ ${FSS_SMOKE_RUN_BACKEND_INTEGRATION:-false} == true ]]; then
    FSS_TEST_DB_CERT_DIR="$FSS_SECRETS_DIR" \
        FSS_TEST_NETWORK="${COMPOSE_PROJECT_NAME}_database" \
        FSS_TEST_DB_CONTAINER="$("${compose[@]}" ps -q db)" \
        bash backend/tests/run-integration.sh
fi
if [[ -n ${FSS_SMOKE_IMAGE_LIST:-} ]]; then "${compose[@]}" config --images >>"$FSS_SMOKE_IMAGE_LIST"; fi
printf '%s\n' 'Clean PostgreSQL and HTTPS/mTLS startup, concurrent migrations and failure cases passed.'
