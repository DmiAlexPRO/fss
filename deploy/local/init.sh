#!/usr/bin/env bash
set -euo pipefail
umask 077

access=/state/access
stage=$access/.bootstrap
complete=$access/.prepared

fail() { printf 'Local initialization: %s\n' "$1" >&2; exit 1; }

prepare_volume() {
    local path=$1 owner=$2 mode=$3
    [[ -d $path && ! -L $path ]] || fail "Missing volume at $path"
    if [[ $(stat -c '%u:%g:%a' -- "$path") == "$owner:$mode" ]]; then return; fi
    [[ ! -e $complete && -z $(ls -A -- "$path") ]] || fail "Unexpected ownership or mode at $path"
    chown "$owner" -- "$path"
    chmod "$mode" -- "$path"
}

prepare_volume "$access" 0:0 711
prepare_volume /state/frontend 101:101 700
prepare_volume /state/app 10001:10001 700
prepare_volume /state/app-db 10001:10001 700
prepare_volume /state/postgres 999:999 700
prepare_volume /state/migrator 10001:10001 700
prepare_volume /state/operator 10001:10001 700
prepare_volume /state/uploads 10001:10001 700
prepare_volume /state/pgdata 999:999 700

if [[ -f $complete ]]; then
    if [[ -d $stage ]]; then rm -r -- "$stage"; fi
    exit 0
fi

integer() {
    local value=$1 min=$2 name=$3
    [[ $value =~ ^[0-9]+$ ]] || fail "$name must be a decimal integer"
    value=${value#"${value%%[!0]*}"}
    [[ ${#value} -le 4 && ${value:-0} -ge $min && ${value:-0} -le 4096 ]] || fail "$name is outside its allowed range"
    printf '%s\n' "$value"
}

minimum=$(integer "${FSS_MIN_PASSWORD_CHARACTERS-15}" 15 FSS_MIN_PASSWORD_CHARACTERS)
maximum=$(integer "${FSS_MAX_PASSWORD_CHARACTERS-1024}" 64 FSS_MAX_PASSWORD_CHARACTERS)
[[ $minimum -le $maximum ]] || fail 'Password lower bound exceeds upper bound'
length=$((minimum > 64 ? minimum : 64))

mkdir -p -- "$stage"
if [[ ! -f $stage/password ]]; then
    openssl rand -hex "$(((length + 1) / 2))" | cut -c "1-$length" >"$stage/password.tmp"
    chown 10001:10001 -- "$stage/password.tmp"
    chmod 0400 -- "$stage/password.tmp"
    mv -T -- "$stage/password.tmp" "$stage/password"
fi

FSS_SECRETS_DIR="$stage/bundle" FSS_UPLOADS_HOST_PATH=/state/uploads FSS_POSTGRES_HOST_PATH=/state/pgdata \
    bash /bootstrap/scripts/prepare-local.sh >/dev/null

install_once() {
    local source=$1 destination=$2
    if [[ -e $destination || -L $destination ]]; then
        [[ -f $destination && ! -L $destination ]] && cmp -s -- "$source" "$destination" ||
            fail "Unexpected existing file at $destination"
        return
    fi
    cp -p -- "$source" "$destination.staging"
    mv -T -- "$destination.staging" "$destination"
}

for directory in frontend app app-db postgres migrator operator; do
    for file in "$stage/bundle/$directory/"*; do
        install_once "$file" "/state/$directory/${file##*/}"
    done
done
install_once "$stage/bundle/browser-ca.crt" "$access/browser-ca.crt"
install_once "$stage/password" "$access/password"
: >"$complete"
rm -r -- "$stage"
