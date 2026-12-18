#!/usr/bin/env bash
# Inner test for //k8s:nginx_e2e_test: connects to the port-forwarded nginx
# Service the k8s fixture provisioned on a real cluster.
set -euo pipefail

: "${WEB_HTTP_HOST:?WEB_HTTP_HOST was not injected by the systemtest runner}"
: "${WEB_HTTP_PORT:?WEB_HTTP_PORT was not injected by the systemtest runner}"

url="http://${WEB_HTTP_HOST}:${WEB_HTTP_PORT}/"
body="$(curl -fsS --retry 5 --retry-connrefused --retry-delay 2 --max-time 10 "${url}")" || {
    echo "FAIL: GET ${url} failed" >&2
    exit 1
}
if [ -z "${body}" ]; then
    echo "FAIL: GET ${url} returned an empty body" >&2
    exit 1
fi

echo "GET ${url} -> 200 (${#body} bytes)"
echo "PASS: connected to the port-forwarded nginx service via the k8s fixture"
