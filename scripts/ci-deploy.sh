#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
umask 077

: "${DEPLOY_HOST:?set DEPLOY_HOST in the GitLab CI/CD variables}"
: "${DEPLOY_USER:=root}"
: "${SSH_PRIVATE_KEY:?set SSH_PRIVATE_KEY as a file variable}"
: "${SSH_KNOWN_HOSTS:?set SSH_KNOWN_HOSTS as a file variable}"
version=${CI_COMMIT_SHORT_SHA:?}

install -d -m 0700 "$HOME/.ssh"
install -m 0600 "$SSH_PRIVATE_KEY" "$HOME/.ssh/deploy"
install -m 0600 "$SSH_KNOWN_HOSTS" "$HOME/.ssh/known_hosts"
target="$DEPLOY_USER@$DEPLOY_HOST"
ssh_options="-i $HOME/.ssh/deploy -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes"

staging=$(mktemp -d)
trap 'rm -rf "$staging"' EXIT
cp release/manifest.json release/config.tar.gz "$staging/"
if [ -n "${FSS_ENV_FILE:-}" ]; then cp "$FSS_ENV_FILE" "$staging/app.env"; fi
if [ -n "${FSS_ADMIN_LOGIN:-}" ] && [ -n "${FSS_ADMIN_PASSWORD:-}" ]; then
    printf '%s\n' "$FSS_ADMIN_LOGIN" >"$staging/admin-login"
    printf '%s\n' "$FSS_ADMIN_PASSWORD" >"$staging/admin-password"
fi

remote=$(ssh $ssh_options "$target" 'mktemp -d /root/fss-upload.XXXXXX')
scp -q $ssh_options "$staging"/* "$target:$remote/"
printf '%s\n%s\n%s\n' "$CI_REGISTRY" "$CI_REGISTRY_USER" "$CI_REGISTRY_PASSWORD" |
    ssh $ssh_options "$target" \
        "tar -xzf $remote/config.tar.gz -C $remote scripts/deploy-remote.sh && bash $remote/scripts/deploy-remote.sh $version $remote"
