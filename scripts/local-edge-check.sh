#!/usr/bin/env bash
set -euo pipefail

: "${FSS_EDGE_TEST_PROJECT:?Set the disposable local Compose project name}"
: "${FSS_EDGE_TEST_PORT:?Set its loopback HTTPS port}"
: "${FSS_EDGE_TEST_CA:?Set its browser CA certificate path}"
[[ $FSS_EDGE_TEST_PROJECT =~ ^fss-[a-z0-9-]+$ && $FSS_EDGE_TEST_PORT =~ ^[0-9]{1,5}$ ]]
frontend=$FSS_EDGE_TEST_PROJECT-frontend-1
app=$FSS_EDGE_TEST_PROJECT-app-1
db=$FSS_EDGE_TEST_PROJECT-db-1
origin=https://localhost:$FSS_EDGE_TEST_PORT

check() {
    local description=$1
    shift
    if ! "$@"; then
        printf 'FAIL %s\n' "$description" >&2
        exit 1
    fi
    printf 'PASS %s\n' "$description"
}

check 'edge bound to the declared loopback port' test "$(docker port "$frontend" 8443/tcp)" = "127.0.0.1:$FSS_EDGE_TEST_PORT"
for internal in "$app" "$db"; do
    private_ports=$(docker port "$internal")
    check 'internal service has no published ports' test -z "$private_ports"
done

reject_framing() {
    local headers=$1 response
    response=$(
        printf 'POST /api/session HTTP/1.1\r\nHost: localhost:%s\r\nConnection: close\r\n%b\r\n' "$FSS_EDGE_TEST_PORT" "$headers" |
            timeout 8 openssl s_client -quiet -verify_return_error -CAfile "$FSS_EDGE_TEST_CA" \
                -verify_hostname localhost -servername localhost -connect "127.0.0.1:$FSS_EDGE_TEST_PORT" 2>/dev/null
    ) || return 1
    [[ $response == 'HTTP/1.1 400 '* ]]
}

check 'Nginx rejects simultaneous Content-Length and Transfer-Encoding' reject_framing $'Content-Length: 0\r\nTransfer-Encoding: chunked\r\n'
check 'Nginx rejects duplicate Content-Length' reject_framing $'Content-Length: 0\r\nContent-Length: 0\r\n'

plain=$(docker exec "$frontend" sh -c "printf 'GET /api/session HTTP/1.1\r\nHost: app\r\nConnection: close\r\n\r\n' | nc -w 3 app 8443")
check 'direct plaintext request refused by the API listener' grep -Fxq 'Client sent an HTTP request to an HTTPS server.' <<<"$plain"

config=$(docker exec "$frontend" nginx -T 2>/dev/null)
check 'active Nginx config requires upstream certificate verification' grep -Fq 'proxy_ssl_verify on;' <<<"$config"
check 'active Nginx config checks upstream DNS identity app' grep -Fq 'proxy_ssl_name app;' <<<"$config"
for header in Forwarded X-Forwarded-For X-Forwarded-Host X-Forwarded-Proto; do
    check "active Nginx config removes $header" grep -Fq "proxy_set_header $header \"\";" <<<"$config"
done

sql() {
    docker exec "$db" psql -X -qAt -v ON_ERROR_STOP=1 -U postgres -d fss -c "$1"
}
db_tls=$(sql "SELECT count(*) > 0 AND COALESCE(bool_and(s.ssl AND s.version IN ('TLSv1.2','TLSv1.3') AND s.client_dn = '/CN=fss_app'), false)
              FROM pg_stat_activity a JOIN pg_stat_ssl s USING (pid) WHERE a.usename = 'fss_app';")
check 'live PostgreSQL app connections use TLS and the fss_app certificate' test "$db_tls" = t

output=$(mktemp -d -- "${TMPDIR:-/tmp}/fss-edge-check.XXXXXX")
trap 'rm -r -- "$output"' EXIT
marker=edge-check-$(openssl rand -hex 16)
forged_id=$(openssl rand -hex 16)
spoofed_ip=198.51.100.72
login_payload=$(jq -nc --arg login "$marker" --arg password "password-$marker" '{login:$login,password:$password}')
status=$(curl --silent --show-error --max-time 10 --cacert "$FSS_EDGE_TEST_CA" --noproxy '*' \
    --resolve "localhost:$FSS_EDGE_TEST_PORT:127.0.0.1" --output "$output/body" --dump-header "$output/headers" \
    --write-out '%{http_code}' -H 'Content-Type: application/json' -H "Origin: $origin" -H 'X-FSS-CSRF: 1' \
    -H "X-Request-ID: $forged_id" -H "X-FSS-Client-IP: $spoofed_ip" -H "X-Forwarded-For: $spoofed_ip" \
    -H "Forwarded: for=$spoofed_ip;proto=http" -H 'X-Forwarded-Proto: http' -H 'X-Forwarded-Host: outside.test' \
    -H "Cookie: __Host-fss_session=cookie-$marker" -H "Authorization: Bearer auth-$marker" \
    --data "$login_payload" "$origin/api/session?probe=$marker")
check 'HTTPS API reached normal authentication with injected forwarding headers' test "$status" = 401
request_id=$(awk 'tolower($1) == "x-request-id:" { sub(/\r$/, "", $2); print $2 }' "$output/headers")
api_id=$(jq -er 'select(.code == "invalid_credentials").requestId | select(test("^[0-9a-f]{32}$"))' "$output/body")
check 'client request ID replaced by Nginx' test "$request_id" != "$forged_id"
check 'edge request ID matches the API response body' test "$request_id" = "$api_id"
check 'private API response marked no-store' grep -Eiq '^Cache-Control: no-store[[:space:]]*$' "$output/headers"

rate_limit=$(sql "SELECT EXISTS(SELECT FROM fss.login_attempts WHERE scope=2 AND key='$marker' AND attempts=1)
                 AND NOT EXISTS(SELECT FROM fss.login_attempts WHERE scope=1 AND key='$spoofed_ip');")
check 'authentication used rate limiting without accepting the forged source IP' test "$rate_limit" = t

for service in "$frontend" "$app"; do
    docker logs --since 2m "$service" >"$output/log" 2>&1
    check 'response request ID appears in service logs' grep -Fq "$request_id" "$output/log"
    if grep -Fq -e "$marker" -e "$forged_id" "$output/log"; then
        printf '%s\n' 'FAIL sensitive probe markers appear in service logs' >&2
        exit 1
    fi
    printf '%s\n' 'PASS probe query, password and cookie markers absent from service logs'
done
