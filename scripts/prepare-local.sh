#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

if [[ $(id -u) != 0 ]]; then
    printf '%s\n' 'Run as root on the Linux Docker host to set numeric container ownership.' >&2
    exit 1
fi
umask 077
secrets=${FSS_SECRETS_DIR:-./.secrets/local}
uploads=${FSS_UPLOADS_HOST_PATH:-/srv/fss/uploads}
postgres=${FSS_POSTGRES_HOST_PATH:-/srv/fss/postgres}
days=${FSS_CERT_DAYS:-14}
[[ $days =~ ^[1-9][0-9]{0,3}$ ]] || { printf '%s\n' 'FSS_CERT_DAYS must be between 1 and 9999.' >&2; exit 1; }

prepare_directory() {
    local directory=$1 owner=$2 group=$3 mode=$4
    if [[ ! -e $directory && ! -L $directory ]]; then
        install -d -m "$mode" -o "$owner" -g "$group" -- "$directory"
    fi
    if [[ ! -d $directory || -L $directory || $(stat -c '%u:%g:%a' -- "$directory") != "$owner:$group:${mode#0}" ]]; then
        printf 'Unexpected directory owner, type or mode for %s\n' "$directory" >&2
        exit 1
    fi
}

prepare_directory "$uploads" 10001 10001 0700
prepare_directory "$postgres" 999 999 0700

if [[ -L $secrets || (-e $secrets && ! -d $secrets) ]]; then
    printf '%s\n' 'The development credentials path must be a directory.' >&2
    exit 1
fi
if [[ -d $secrets ]]; then
    printf '%s\n' 'Existing credentials were left in place. Confirm they are valid before starting.'
    exit 0
fi
secret_parent=$(dirname -- "$secrets")
if [[ ! -e $secret_parent && ! -L $secret_parent ]]; then
    install -d -m 0711 -o 0 -g 0 -- "$secret_parent"
fi
[[ -d $secret_parent && ! -L $secret_parent ]]
staging=$(mktemp -d -- "$secret_parent/.local-fss.XXXXXX")
trap 'rm -r -- "$staging"' EXIT
bundle=$staging/bundle
install -d -m 0711 -o 0 -g 0 -- "$bundle"

new_ca() {
    local name=$1
    openssl req -new -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc -sha256 \
        -days "$days" -subj "/CN=FSS local $name CA" \
        -addext 'basicConstraints=critical,CA:TRUE,pathlen:0' \
        -addext 'keyUsage=critical,keyCertSign,cRLSign' \
        -keyout "$staging/$name.key" -out "$staging/$name.crt"
}

leaf() {
    local ca=$1 dir=$2 file=$3 name=$4 usage=$5 san=$6 uid=$7
    install -d -m 0700 -o "$uid" -g "$uid" -- "$bundle/$dir"
    openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc \
        -subj "/CN=$name" -keyout "$staging/leaf.key" -out "$staging/leaf.csr"
    printf 'basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=%s\nsubjectAltName=%s\n' \
        "$usage" "$san" >"$staging/leaf.ext"
    openssl x509 -req -in "$staging/leaf.csr" -sha256 -days "$days" \
        -CA "$staging/$ca.crt" -CAkey "$staging/$ca.key" -CAcreateserial \
        -extfile "$staging/leaf.ext" -out "$staging/leaf.crt"
    install -m 0400 -o "$uid" -g "$uid" -- "$staging/leaf.key" "$bundle/$dir/$file.key"
    install -m 0444 -o "$uid" -g "$uid" -- "$staging/leaf.crt" "$bundle/$dir/$file.crt"
}

new_ca browser
new_ca proxy
new_ca database
leaf browser frontend public localhost serverAuth 'DNS:localhost,IP:127.0.0.1' 101
leaf proxy frontend client frontend clientAuth DNS:frontend 101
leaf proxy app server app serverAuth DNS:app 10001
leaf database postgres server db serverAuth DNS:db 999
leaf database app-db client fss_app clientAuth DNS:fss_app 10001
leaf database migrator client fss_migrator clientAuth DNS:fss_migrator 10001
leaf database operator client fss_operator clientAuth DNS:fss_operator 10001

install -m 0444 -- "$staging/browser.crt" "$bundle/browser-ca.crt"
install -m 0444 -- "$staging/proxy.crt" "$bundle/frontend/ca.crt"
install -m 0444 -- "$staging/proxy.crt" "$bundle/app/ca.crt"
for dir in postgres app-db migrator operator; do
    install -m 0444 -- "$staging/database.crt" "$bundle/$dir/ca.crt"
done
printf '%s\n' 'server_name localhost;' >"$staging/hostname.conf"
install -m 0444 -- "$staging/hostname.conf" "$bundle/frontend/hostname.conf"
install -m 0444 -- deploy/password-blocklist.dev.txt "$bundle/operator/password-blocklist.txt"
openssl rand -hex 32 >"$staging/bootstrap-password"
install -m 0400 -o 999 -g 999 -- "$staging/bootstrap-password" "$bundle/postgres/bootstrap-password"
mv -T -- "$bundle" "$secrets"
printf 'Local credentials prepared. Trust this CA for local development: %s/browser-ca.crt\n' "$secrets"
