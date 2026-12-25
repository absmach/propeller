#!/usr/bin/env bash
# Copyright (c) Abstract Machines
# SPDX-License-Identifier: Apache-2.0
#
# Exercise the assertions without a broker or containers. The integration
# workflow separately exercises the same helpers against the real stack.

set -euo pipefail
# shellcheck source=tools/ci/integration-test.sh
source "$(dirname "${BASH_SOURCE[0]}")/integration-test.sh"

latent_id=fixture
latent_dir="$(mktemp -d)"
trap 'rm -rf -- "$latent_dir"' EXIT
go build -mod=readonly -o "$latent_dir/valid-json" ./tools/ci/valid-json
MANAGER_URL=http://manager.invalid
http_code=200
curl_exit=0

# Check the exact wire request before supplying a controlled response.
curl() {
    [[ "$*" == *'--max-time 15 '* && "$*" == *'-X POST http://manager.invalid/tasks/fixture/invoke '* ]] || return 1
    [[ "$*" == *"-d {\"inputs\":[\"${reading}\",\"90.0\"]}" ]] || return 1
    printf '%s' "$body" >"$latent_dir/reply"
    if [ "${trailing_nul:-0}" = 1 ]; then
        printf '\0' >>"$latent_dir/reply"
    fi
    printf '%s 0.005' "$http_code"
    return "$curl_exit"
}

body='{"invoked":true,"results":"false"}'
invoke_evaluate below 21.5 false
invoke_evaluate equal 90.0 false
body='{"invoked":true,"results":"true"}'
invoke_evaluate above 97.0 true

# Each failure must abort, report missing replies correctly and keep the
# response private. Use a subshell because fail exits the calling shell.
reject_reply() {
    local expected="$1" missing="$2" output
    if output="$(trap 'echo "missing=$missing_replies"' EXIT
        invoke_evaluate negative 97.0 "$expected" 2>&1)"; then
        fail "unexpectedly accepted a bad reply"
    fi
    [[ "$output" == *"missing=$missing"* && "$output" != *sensitive* ]] ||
        fail "incorrect missing count or leaked reply"
}

body=''
reject_reply false 1
body='{"invoked":true}'
reject_reply false 1
body='{"invoked":true,"results":false}'
reject_reply false 0
body='{"invoked":false,"results":"false"}'
reject_reply false 0
body='{"invoked":true,"results":"true"}'
reject_reply false 0
body='sensitive {"invoked":true,"results":"false"}'
reject_reply false 0
body='{} {"invoked":true,"results":"false"}'
reject_reply false 0
body='{"invoked":true,"results":"sensitive","results":"false"}'
reject_reply false 0
body='{"invoked":true,"results":"false"}'
trailing_nul=1 reject_reply false 0
body='{"invoked":true,"results":"sensitive"}'
reject_reply false 0
http_code=500
body='{"invoked":true,"results":"true"}'
reject_reply true 0
body='{"error":"invocation timed out"}'
reject_reply invalid 0
body="{\"error\":\"$wave_error sensitive\"}"
invoke_evaluate bad-input invalid invalid
body="{\"error\":\"sensitive\",\"error\":\"$wave_error sensitive\"}"
reject_reply invalid 0
curl_exit=28
reject_reply invalid 1

# Only the expected task's WAVE error may be excluded from clean-log checks.
docker() { printf '%s\n' "$logs_fixture"; }
logs_fixture="{\"level\":\"ERROR\",\"fields\":{\"message\":\"Invocation of task fixture failed: $wave_error sensitive\"}}"
assert_log_clean propeller-proplet
logs_fixture+=$'\n{"level":"ERROR","msg":"sensitive"}'
if output="$(assert_log_clean propeller-proplet 2>&1)"; then
    fail "unrelated service error ignored"
fi
[[ "$output" != *sensitive* ]] || fail "leaked service error"
pass "rejected missing, malformed and mismatched replies and unexpected errors"

# Exercise the restart gate. The Manager still shows the previous heartbeat
# on the first poll. An unrelated worker also cannot satisfy the check.
timeout() {
    case "$*" in
        "5 docker logs --since restarted propeller-manager") echo "refreshed metadata for known proplet" ;;
        "5 docker logs --since restarted propeller-proplet") echo "Latent task fixture precompiled and ready for on-demand invocation" ;;
        *) return 1 ;;
    esac
}
polls=0
sleep() {
    polls=$((polls + 1))
    (( polls <= 2 )) || fail "failed to recognize rediscovery or deployment"
}
curl() {
    case "$polls" in
        0) echo '{"proplets":[{"id":"original","alive":true,"last_alive_at":"old"}]}' ;;
        1) echo '{"proplets":[{"id":"other","alive":true,"last_alive_at":"new"}]}' ;;
        2) echo '{"proplets":[{"id":"original","alive":true,"last_alive_at":"new"}]}' ;;
    esac
}
wait_for_rediscovery original restarted
(( polls == 2 )) || fail "accepted stale or unrelated heartbeat"
start_task() { [ "$1" = fixture ]; }
deploy_evaluate restarted
