#!/usr/bin/env bash
# Proves the systemtest rule's env and test_env reached the inner test.
set -euo pipefail

if [ "${FROM_ENV:-}" != "env" ]; then
    echo "FAIL: expected FROM_ENV=env, got '${FROM_ENV:-}'" >&2
    exit 1
fi
if [ "${OVERRIDDEN:-}" != "test_env" ]; then
    echo "FAIL: expected test_env to win over env, got '${OVERRIDDEN:-}'" >&2
    exit 1
fi

echo "PASS: env and test_env reached the test"
