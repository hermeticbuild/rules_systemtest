#!/bin/bash
# Asserts the generated fixture JSON serializes imageInputs naming "img", and
# that inputs.img.str holds the (pre-rewrite) rlocation path.
set -eu
f="$1"
fail() { echo "FAIL: $1" >&2; echo "--- $f ---" >&2; cat "$f" >&2; exit 1; }
[[ -f "$f" ]] || fail "fixture json not found"
tr -d ' \n\t' <"$f" >"${TEST_TMPDIR:-/tmp}/flat.json"
flat="${TEST_TMPDIR:-/tmp}/flat.json"
grep -q '"imageInputs":\["img"\]' "$flat" || fail 'imageInputs missing or does not name "img"'
grep -q '"img":{"str":"[^"]*fake_oci_layout"}' "$flat" || fail 'inputs.img.str does not hold the fake_oci_layout rlocation'
echo PASS
