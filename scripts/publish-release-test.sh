#!/usr/bin/env bash
set -euo pipefail

root=$(mktemp -d)
trap 'rm -rf -- "$root"' EXIT
source_dir=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$root/scripts" "$root/bin" "$root/deploy"
cp "$source_dir/scripts/publish-release.sh" "$root/scripts/"
cp "$source_dir"/compose{,.production}.yaml "$source_dir/README.md" "$source_dir/.env.example" "$root/"
export PATH="$root/bin:$PATH"
export CI_REGISTRY_IMAGE=registry.test/fss CI_COMMIT_TAG=v1 CI_COMMIT_REF_PROTECTED=true
export CALLS="$root/calls"
cat >"$root/bin/docker" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$CALLS"
case "$1" in
    tag|push) [[ "$FAILURE" != "$1:$*" ]] || exit 17 ;;
    image)
        if [[ "$FAILURE" == "digest:$3" ]]; then
            printf '%s@sha256:bad\n' "${3%:*}"
            exit 0
        fi
        printf '%s@sha256:%064d\n' "${3%:*}" 0
        if [[ "$FAILURE" == "inspect:$3" ]]; then exit 18; fi
        ;;
    *) exit 99 ;;
esac
SH
chmod +x "$root/bin/docker"

run_failure() {
    export FAILURE=$1
    : >"$CALLS"
    if bash "$root/scripts/publish-release.sh"; then
        printf 'Expected release failure for %s\n' "$FAILURE" >&2
        exit 1
    fi
    [[ ! -e "$root/release" ]]
    if grep -q '/db:' "$CALLS"; then exit 1; fi
}

run_failure 'tag:tag fss-app:local registry.test/fss/app:v1'
run_failure 'push:push registry.test/fss/app:v1'
run_failure 'push:push registry.test/fss/frontend:v1'
run_failure 'inspect:registry.test/fss/frontend:v1'
run_failure 'digest:registry.test/fss/frontend:v1'
export FAILURE=''
bash "$root/scripts/publish-release.sh"
jq -e 'keys == ["appImage", "dbImage", "frontendImage", "version"]' "$root/release/manifest.json" >/dev/null
archive=$(tar -tzf "$root/release/config.tar.gz")
grep -Fxq 'compose.production.yaml' <<<"$archive"
grep -Fxq 'README.md' <<<"$archive"
grep -Fxq '.env.example' <<<"$archive"

rm -rf "$root/release"
(unset CI_COMMIT_TAG; CI_COMMIT_SHORT_SHA=abc1234 bash "$root/scripts/publish-release.sh")
jq -e '.version == "abc1234" and (.appImage | startswith("registry.test/fss/app@sha256:"))' "$root/release/manifest.json" >/dev/null
grep -q 'tag fss-app:local registry.test/fss/app:abc1234' "$CALLS"
