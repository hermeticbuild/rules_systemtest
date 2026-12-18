#!/usr/bin/env bash
# Proves the per-fixture runner extension's Begin env reached the inner test.
set -euo pipefail

if [ "${MARKER:-}" != "phase3" ]; then
    echo "FAIL: expected MARKER=phase3 from the runner extension, got '${MARKER:-}'" >&2
    exit 1
fi
echo "PASS: runner extension env reached the test (MARKER=${MARKER})"
