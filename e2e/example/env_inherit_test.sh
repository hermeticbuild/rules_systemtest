#!/usr/bin/env bash
# Proves env_inherit adds to the variables the systemtest rule always inherits.
set -euo pipefail

for name in XML_OUTPUT_FILE TEST_UNDECLARED_OUTPUTS_DIR FROM_HOST; do
    if ! grep -qx "$name" "$1"; then
        echo "FAIL: ${name} is not inherited; got:" >&2
        cat "$1" >&2
        exit 1
    fi
done
echo "PASS: env_inherit variables are inherited along with the built-in ones"
