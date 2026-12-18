#!/usr/bin/env bash
# Asserts the root module's systemtest.registry tag was rendered into registry.json.
# --- begin runfiles.bash initialization v3 ---
set -euo pipefail
f=bazel_tools/tools/bash/runfiles/runfiles.bash
source "${RUNFILES_DIR:-/dev/null}/$f" 2>/dev/null || \
  source "$(grep -sm1 "^$f " "${RUNFILES_MANIFEST_FILE:-/dev/null}" | cut -f2- -d' ')" 2>/dev/null || \
  source "$0.runfiles/$f" 2>/dev/null || \
  { echo >&2 "cannot find runfiles.bash"; exit 1; }
# --- end runfiles initialization ---
json="$(cat "$(rlocation "$REGISTRY_JSON")")"
echo "$json"
expect() { grep -qF "$1" <<<"$json" || { echo "missing: $1" >&2; exit 1; }; }
expect '"url": "registry.example.test:5000"'
expect '"repository_prefix": "ci/e2e"'
expect '"insecure": true'
