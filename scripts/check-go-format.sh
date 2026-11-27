#!/bin/sh
set -eu

cd "$(dirname "$0")/../backend"
for tool in gofmt goimports; do
  paths=$("$tool" -l .)
  if [ -n "$paths" ]; then
    printf '%s\n%s\n' "$tool" "$paths" >&2
    exit 1
  fi
done
