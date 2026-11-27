#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."

: "${FSS_TEST_DB_CERT_DIR:?Provide the host path to generated test certificates}"
: "${FSS_TEST_NETWORK:?Provide the disposable Compose database network}"
: "${FSS_TEST_DB_CONTAINER:?Provide the disposable PostgreSQL container}"
builder=golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34
runner=${FSS_TEST_RUNNER_IMAGE:-postgres:16.16-bookworm@sha256:cd0e9518bda5f2ea667ff84d22795d089720c883f288e215d97ce57437e8ef37}
runtime_root=$(mktemp -d -- "${FSS_TEST_WORK_ROOT:-$(dirname -- "$FSS_TEST_DB_CERT_DIR")}/fss-integration.XXXXXX")
trap 'rm -r -- "$runtime_root"' EXIT
output="$runtime_root/bin"
mkdir -p -- "$output"

docker run --rm --mount "type=bind,source=$PWD/backend,target=/src,readonly" \
    --mount "type=bind,source=$output,target=/out" -e GOFLAGS=-mod=readonly -e CGO_ENABLED=0 -w /src "$builder" \
    sh -ec '
        go test -c -o /out/upgrade ./migrations
        go test -c -o /out/auth ./internal/httpapi
        go test -c -o /out/files ./internal/files
        go test -c -o /out/storage ./internal/storage
    '

for suite in upgrade auth files storage capacity_byte capacity_inode; do
    test_binary=$suite
    capacity_kind=
    test_args=(-test.v -test.timeout=3m)
    case "$suite" in
        capacity_*)
            test_binary=files
            capacity_kind=${suite#capacity_}
            test_args+=('-test.run=^TestCapacityIntegration$')
            ;;
    esac
    database="fss_test_${suite}_$(date +%s)_${RANDOM}"
    [[ $database =~ ^fss_test_[a-z0-9_]+$ ]]
    docker exec --user 999:999 "$FSS_TEST_DB_CONTAINER" psql -X -U postgres -v ON_ERROR_STOP=1 \
        -c "CREATE DATABASE $database OWNER fss_migrator"
    docker exec --user 999:999 "$FSS_TEST_DB_CONTAINER" psql -X -U postgres -d "$database" -v ON_ERROR_STOP=1 \
        -c 'CREATE SCHEMA fss AUTHORIZATION fss_migrator'
    docker run --rm --network "$FSS_TEST_NETWORK" --read-only --cap-drop ALL \
        --security-opt no-new-privileges --memory 1g --pids-limit 128 --user 10001:10001 \
        --tmpfs /tmp:rw,nosuid,nodev,noexec,size=2g \
        --tmpfs /byte-volume:rw,nosuid,nodev,noexec,size=256k,mode=1777 \
        --tmpfs /inode-volume:rw,nosuid,nodev,noexec,size=2g,nr_inodes=64,mode=1777 \
        --mount "type=bind,source=$FSS_TEST_DB_CERT_DIR,target=/test-certs,readonly" \
        --mount "type=bind,source=$output/$test_binary,target=/integration,readonly" \
        -e FSS_TEST_DB_CERT_DIR=/test-certs -e "FSS_TEST_DATABASE=$database" -e "FSS_POSTGRES_DB=$database" \
        -e "FSS_TEST_CAPACITY_KIND=$capacity_kind" \
        -e FSS_TEST_BYTE_VOLUME=/byte-volume -e FSS_TEST_INODE_VOLUME=/inode-volume \
        --entrypoint /integration "$runner" "${test_args[@]}"
done
