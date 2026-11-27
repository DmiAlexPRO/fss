#!/bin/sh
set -eu

positive_integer() {
    name=$1 value=$2 max=$3
    case "$value" in
        ''|*[!0-9]*) printf '%s must be a positive integer\n' "$name" >&2; return 1 ;;
    esac
    value=${value#"${value%%[!0]*}"}
    if [ -z "$value" ] || [ "${#value}" -gt "${#max}" ] || [ "$value" -gt "$max" ]; then
        printf '%s must be between 1 and %s\n' "$name" "$max" >&2
        return 1
    fi
    printf '%s\n' "$value"
}

batch=$(positive_integer FSS_MAX_BATCH_BYTES "${FSS_MAX_BATCH_BYTES-104857600}" 1099511627776)
upload_idle=$(positive_integer FSS_UPLOAD_READ_TIMEOUT_SECONDS "${FSS_UPLOAD_READ_TIMEOUT_SECONDS-30}" 86400)
upload_timeout=$(positive_integer FSS_UPLOAD_TIMEOUT_SECONDS "${FSS_UPLOAD_TIMEOUT_SECONDS-300}" 86400)
download_idle=$(positive_integer FSS_PROXY_DOWNLOAD_IDLE_TIMEOUT_SECONDS "${FSS_PROXY_DOWNLOAD_IDLE_TIMEOUT_SECONDS-30}" 86400)
download_timeout=$(positive_integer FSS_DOWNLOAD_TIMEOUT_SECONDS "${FSS_DOWNLOAD_TIMEOUT_SECONDS-600}" 86400)
request_timeout=$(positive_integer FSS_REQUEST_TIMEOUT_SECONDS "${FSS_REQUEST_TIMEOUT_SECONDS-15}" 86400)
password_chars=$(positive_integer FSS_MAX_PASSWORD_CHARACTERS "${FSS_MAX_PASSWORD_CHARACTERS-1024}" 4096)
login_rate=$(positive_integer FSS_PROXY_LOGIN_RATE_PER_MINUTE "${FSS_PROXY_LOGIN_RATE_PER_MINUTE-30}" 10000)
login_burst=$(positive_integer FSS_PROXY_LOGIN_BURST "${FSS_PROXY_LOGIN_BURST-20}" 10000)
client_connections=$(positive_integer FSS_PROXY_CLIENT_CONNECTIONS "${FSS_PROXY_CLIENT_CONNECTIONS-32}" 512)

upload_body=$((batch + 1048576))
json_body=$((1024 + 12 * password_chars + 224 * 100))
if [ "$json_body" -lt 16384 ]; then json_body=16384; fi
proxy_read=$upload_timeout
if [ "$download_timeout" -gt "$proxy_read" ]; then proxy_read=$download_timeout; fi
if [ "$request_timeout" -gt "$proxy_read" ]; then proxy_read=$request_timeout; fi
proxy_read=$((proxy_read + 15))

umask 077
sed -e "s/@UPLOAD_BODY@/$upload_body/g" -e "s/@JSON_BODY@/$json_body/g" -e "s/@REQUEST_TIMEOUT@/$request_timeout/g" \
    -e "s/@UPLOAD_IDLE@/$upload_idle/g" \
    -e "s/@DOWNLOAD_IDLE@/$download_idle/g" -e "s/@LOGIN_RATE@/$login_rate/g" \
    -e "s/@LOGIN_BURST@/$login_burst/g" /etc/nginx/fss-nginx.template >/tmp/fss-nginx.conf
sed -e "s/@UPLOAD_IDLE@/$upload_idle/g" -e "s/@PROXY_READ@/$proxy_read/g" \
    -e "s/@CLIENT_CONNECTIONS@/$client_connections/g" /etc/nginx/fss-proxy.conf >/tmp/fss-proxy.conf
exec nginx -e stderr "$@"
