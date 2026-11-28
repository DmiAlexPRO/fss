#!/usr/bin/env bash
set -euo pipefail
umask 077

fail() { printf '%s\n' "$*" >&2; exit 1; }

version=${1:-}
upload=${2:-}
[[ $version =~ ^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$ ]] || fail 'Usage: deploy-remote.sh <version> <upload directory>'
[[ $upload == /root/fss-upload.* && -d $upload && ! -L $upload ]] || fail 'Unexpected upload directory.'
[[ $(id -u) == 0 ]] || fail 'Run as root.'
trap 'rm -rf -- "$upload"' EXIT
IFS= read -r registry
IFS= read -r registry_user
IFS= read -r registry_password

releases=/opt/fss/releases
target=$releases/$version
set -a
. /etc/fss/ops.env
set +a

rm -rf -- "$target.tmp"
install -d -m 0755 -- "$target.tmp" "$target.tmp/release"
tar -xzf "$upload/config.tar.gz" -C "$target.tmp"
install -m 0644 -- "$upload/manifest.json" "$target.tmp/release/manifest.json"
overrides=$upload/app.env
[[ -f $overrides ]] || overrides=/dev/null
awk 'FILENAME == ARGV[1] { if ($0 ~ /^[A-Z_][A-Z0-9_]*=/) { split($0, kv, "="); override[kv[1]] = 1 }; next }
    /^[A-Z_][A-Z0-9_]*=/ { split($0, kv, "="); if (kv[1] in override) next }
    { print }' "$overrides" "$target.tmp/.env.example" >"$target.tmp/.env"
cat -- "$overrides" >>"$target.tmp/.env"
chmod 0600 -- "$target.tmp/.env"
rm -rf -- "$target"
mv -T -- "$target.tmp" "$target"
export FSS_RELEASE_MANIFEST=$target/release/manifest.json

printf '%s' "$registry_password" | docker login --username "$registry_user" --password-stdin "$registry" >/dev/null
trap 'docker logout "$registry" >/dev/null 2>&1 || true; rm -rf -- "$upload"' EXIT
cd "$target"
bash scripts/ops.sh deploy
ln -sfn -- "$target" /opt/fss/current.tmp
mv -T -- /opt/fss/current.tmp /opt/fss/current

if [[ -s $upload/admin-login && -s $upload/admin-password ]]; then
    login=$(cat -- "$upload/admin-login")
    install -m 0400 -o 10001 -g 10001 -- "$upload/admin-password" "$FSS_OPS_STATE_DIR/admin-password"
    FSS_APP_IMAGE=$(jq -er .appImage "$FSS_RELEASE_MANIFEST") \
        FSS_FRONTEND_IMAGE=$(jq -er .frontendImage "$FSS_RELEASE_MANIFEST") \
        FSS_DB_IMAGE=$(jq -er .dbImage "$FSS_RELEASE_MANIFEST") \
        docker compose -p "$COMPOSE_PROJECT_NAME" -f compose.yaml -f compose.production.yaml run --rm --no-deps \
        -v "$FSS_OPS_STATE_DIR/admin-password:/run/fss/admin-password:ro" \
        -e FSS_LOCAL_PASSWORD_FILE=/run/fss/admin-password -e "FSS_LOCAL_LOGIN=$login" \
        operator bootstrap-local
    rm -f -- "$FSS_OPS_STATE_DIR/admin-password"
fi

install -m 0644 -- deploy/systemd/* /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now fss-backup.timer fss-monitor.timer fss-maintenance.timer

current=$(readlink -f /opt/fss/current)
find "$releases" -mindepth 1 -maxdepth 1 -type d -printf '%T@ %p\n' | sort -rn | tail -n +6 | cut -d' ' -f2- |
    while IFS= read -r old; do
        [[ $old == "$current" ]] || rm -rf -- "$old"
    done
printf 'Deployed %s\n' "$version"
