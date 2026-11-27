#!/bin/sh
set -eu
cd "$(dirname "$0")/.."

ci_images=$(awk '$1 == "image:" || ($1 == "-" && $2 == "name:") { print $NF }
    $1 == "TRIVY_IMAGE:" { print $2 }' .gitlab-ci.yml)
for image in $ci_images; do
    printf '%s\n' "$image" | grep -Eq '^[^@ ]+@sha256:[0-9a-f]{64}$' || {
        printf 'Invalid CI image reference: %s\n' "$image" >&2
        exit 1
    }
done
node_image=$(awk '$1 == "FROM" && $2 ~ /^node:/ { print $2 }' frontend/Dockerfile)
ci_node=$(printf '%s\n' "$ci_images" | awk '/^node:/')
if [ -z "$node_image" ] || [ "$ci_node" != "$node_image" ]; then
    printf '%s\n' 'The CI frontend job must use the pinned Node image from frontend/Dockerfile.' >&2
    exit 1
fi
