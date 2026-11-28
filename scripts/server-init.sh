#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
umask 077

fail() { printf '%s\n' "$*" >&2; exit 1; }

[[ $(id -u) == 0 ]] || fail 'Run as root on the FSS host.'
: "${FSS_DOMAIN:?set the public DNS name}"
FSS_PASSWORD_BLOCKLIST=${FSS_PASSWORD_BLOCKLIST:-deploy/password-blocklist.dev.txt}
[[ $FSS_DOMAIN =~ ^[a-z0-9][a-z0-9.-]*[a-z0-9]$ ]] || fail 'Invalid FSS_DOMAIN.'
[[ -s $FSS_PASSWORD_BLOCKLIST ]] || fail 'The password list is empty or missing.'

etc=/etc/fss
secrets=$etc/secrets
uploads=/srv/fss/uploads
postgres=/srv/fss/postgres
state=/var/lib/fss-operations
restic_repository=/var/backups/fss-restic
restic_password=$etc/restic-password

install_packages() (
    umask 022
    export DEBIAN_FRONTEND=noninteractive
    if ! command -v docker >/dev/null; then
        apt-get update
        apt-get install -y ca-certificates curl
        install -d -m 0755 /etc/apt/keyrings
        curl -fsSL https://download.docker.com/linux/debian/gpg -o /etc/apt/keyrings/docker.asc
        chmod 0644 /etc/apt/keyrings/docker.asc
        . /etc/os-release
        printf 'Types: deb\nURIs: https://download.docker.com/linux/debian\nSuites: %s\nComponents: stable\nSigned-By: /etc/apt/keyrings/docker.asc\n' \
            "$VERSION_CODENAME" >/etc/apt/sources.list.d/docker.sources
        apt-get update
        apt-get install -y docker-ce docker-ce-cli containerd.io docker-compose-plugin
    fi
    apt-get install -y jq restic iptables certbot
    systemctl enable --now docker
)

prepare_credentials() {
    install -d -m 0700 -- "$etc" "$state"
    install -d -m 0755 -- /opt/fss /opt/fss/releases
    if [[ ! -d $secrets ]]; then
        FSS_SECRETS_DIR=$secrets FSS_UPLOADS_HOST_PATH=$uploads FSS_POSTGRES_HOST_PATH=$postgres FSS_CERT_DAYS=825 \
            bash scripts/prepare-local.sh
        rm -f -- "$secrets/browser-ca.crt"
    fi
    printf 'server_name %s;\n' "$FSS_DOMAIN" >"$secrets/frontend/hostname.conf.tmp"
    chmod 0444 -- "$secrets/frontend/hostname.conf.tmp"
    mv -f -- "$secrets/frontend/hostname.conf.tmp" "$secrets/frontend/hostname.conf"
    install -m 0444 -- "$FSS_PASSWORD_BLOCKLIST" "$secrets/operator/password-blocklist.txt"
}

install_public_certificate() {
    local live=/etc/letsencrypt/live/$FSS_DOMAIN hook=/etc/letsencrypt/renewal-hooks/deploy/fss.sh
    install -d -m 0755 -- "$(dirname -- "$hook")"
    cat >"$hook" <<EOF
#!/bin/sh
set -eu
[ "\${RENEWED_LINEAGE:-$live}" = "$live" ] || exit 0
install -m 0444 -o 101 -g 101 $live/fullchain.pem $secrets/frontend/public.crt
install -m 0400 -o 101 -g 101 $live/privkey.pem $secrets/frontend/public.key
frontend=\$(docker ps -q --filter label=com.docker.compose.project=fss --filter label=com.docker.compose.service=frontend)
if [ -n "\$frontend" ]; then docker exec "\$frontend" nginx -s reload; fi
EOF
    chmod 0700 -- "$hook"
    if [[ ! -d $live ]]; then
        : "${FSS_ACME_EMAIL:?set the e-mail for certificate expiry notices}"
        certbot certonly --standalone --non-interactive --agree-tos -m "$FSS_ACME_EMAIL" -d "$FSS_DOMAIN"
    fi
    "$hook"
}

disable_llmnr() {
    install -d -m 0755 -- /etc/systemd/resolved.conf.d
    printf '[Resolve]\nLLMNR=no\nMulticastDNS=no\n' >/etc/systemd/resolved.conf.d/fss.conf
    chmod 0644 -- /etc/systemd/resolved.conf.d/fss.conf
    systemctl restart systemd-resolved
}

install_firewall() {
    cat >/usr/local/sbin/fss-edge-firewall <<'EOF'
#!/bin/sh
set -eu
for chain in DOCKER-USER INPUT; do
    iptables -C "$chain" -i fss-edge -m conntrack --ctstate NEW -j REJECT 2>/dev/null ||
        iptables -I "$chain" 1 -i fss-edge -m conntrack --ctstate NEW -j REJECT
done
EOF
    chmod 0700 /usr/local/sbin/fss-edge-firewall
    cat >/etc/systemd/system/fss-edge-firewall.service <<'EOF'
[Unit]
Description=Block new outbound connections from the FSS frontend
Requires=docker.service
After=docker.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/fss-edge-firewall

[Install]
WantedBy=multi-user.target
EOF
    systemctl daemon-reload
    systemctl enable --now fss-edge-firewall.service
}

prepare_backups() {
    install -d -m 0700 -- "$restic_repository"
    if [[ ! -s $restic_password ]]; then
        openssl rand -hex 32 >"$restic_password"
        chmod 0400 -- "$restic_password"
    fi
    if ! RESTIC_PASSWORD_FILE=$restic_password restic -r "$restic_repository" cat config >/dev/null 2>&1; then
        RESTIC_PASSWORD_FILE=$restic_password restic -r "$restic_repository" init
    fi
}

write_operations_env() {
    local uuid
    uuid=$(findmnt -T "$uploads" -nro UUID)
    [[ -n $uuid ]] || fail 'Could not determine the filesystem UUID of the uploads directory.'
    cat >"$etc/ops.env.tmp" <<EOF
COMPOSE_PROJECT_NAME=fss
POSTGRES_DB=fss
FSS_PUBLIC_ORIGIN=https://$FSS_DOMAIN
FSS_SECRETS_DIR=$secrets
FSS_UPLOADS_HOST_PATH=$uploads
FSS_UPLOADS_FS_UUID=$uuid
FSS_POSTGRES_HOST_PATH=$postgres
FSS_RELEASE_MANIFEST=/opt/fss/current/release/manifest.json
FSS_OPS_STATE_DIR=$state
FSS_BACKUP_STAGING_DIR=$state
RESTIC_REPOSITORY=$restic_repository
RESTIC_PASSWORD_FILE=$restic_password
EOF
    if [[ -n ${FSS_ALERT_TO:-} ]]; then printf 'FSS_ALERT_TO=%s\n' "$FSS_ALERT_TO" >>"$etc/ops.env.tmp"; fi
    mv -f -- "$etc/ops.env.tmp" "$etc/ops.env"
}

authorize_deploy_key() {
    [[ -n ${FSS_DEPLOY_PUBLIC_KEY:-} ]] || return 0
    [[ $FSS_DEPLOY_PUBLIC_KEY =~ ^ssh-ed25519\ [A-Za-z0-9+/=]+(\ [^[:cntrl:]]*)?$ ]] || fail 'Invalid deploy key.'
    install -d -m 0700 -- /root/.ssh
    touch /root/.ssh/authorized_keys
    grep -qxF -- "$FSS_DEPLOY_PUBLIC_KEY" /root/.ssh/authorized_keys ||
        printf '%s\n' "$FSS_DEPLOY_PUBLIC_KEY" >>/root/.ssh/authorized_keys
}

install_packages
prepare_credentials
install_public_certificate
disable_llmnr
install_firewall
prepare_backups
write_operations_env
authorize_deploy_key
printf 'FSS host is ready: https://%s\n' "$FSS_DOMAIN"
