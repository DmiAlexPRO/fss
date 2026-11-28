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

[[ -n ${FSS_LOCAL_PASSWORD-} ]] || fail 'FSS_LOCAL_PASSWORD is empty'
printf '%s\n' "$FSS_LOCAL_PASSWORD" >"$access/password.tmp"
chown 10001:10001 -- "$access/password.tmp"
chmod 0400 -- "$access/password.tmp"
mv -T -- "$access/password.tmp" "$access/password"

if [[ -f $complete ]]; then
    if [[ -d $stage ]]; then rm -r -- "$stage"; fi
    exit 0
fi

mkdir -p -- "$stage"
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
: >"$complete"
rm -r -- "$stage"
