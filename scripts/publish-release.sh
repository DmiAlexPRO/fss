#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

: "${CI_REGISTRY_IMAGE:?registry is required}"
version=${CI_COMMIT_TAG:-${CI_COMMIT_SHORT_SHA:?release tag or commit is required}}
[[ ${CI_COMMIT_REF_PROTECTED:-} == true ]]
[[ "$version" =~ ^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$ ]]

publish() {
    local service=$1 source=$2 reference digest
    reference="$CI_REGISTRY_IMAGE/$service:$version"
    docker tag "$source" "$reference" || return
    docker push "$reference" >&2 || return
    digest=$(docker image inspect "$reference" --format '{{range .RepoDigests}}{{println .}}{{end}}' |
        awk -v repo="$CI_REGISTRY_IMAGE/$service" 'index($0, repo "@sha256:") == 1 && !found { print; found = 1 }') || return
    if [[ ! ${digest#*@} =~ ^sha256:[a-f0-9]{64}$ ]]; then
        printf 'Invalid digest for %s\n' "$reference" >&2
        return 1
    fi
    printf '%s\n' "$digest"
}

app=$(publish app fss-app:local)
frontend=$(publish frontend fss-frontend:local)
db=$(publish db fss-db:local)
mkdir -p release
jq -n --arg version "$version" --arg app "$app" --arg frontend "$frontend" --arg db "$db" \
    '{version: $version, appImage: $app, frontendImage: $frontend, dbImage: $db}' >release/manifest.json
tar -czf release/config.tar.gz compose.yaml compose.production.yaml .env.example deploy scripts README.md
