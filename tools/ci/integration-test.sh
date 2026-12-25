#!/usr/bin/env bash
# Copyright (c) Abstract Machines
# SPDX-License-Identifier: Apache-2.0
#
# Propeller end-to-end integration test.
#
# Brings the stack up the same way the getting-started guide does — base
# services, provisioning, Propeller — then deploys the documented examples and
# asserts each one ran to completion with the right result and that the
# service logs show the expected flow. Exits non-zero on the first failed
# assertion, after printing a redacted service summary.
#
# Everything runs against images built from the working tree
# (`make ci-images` + `make start-propeller-ci`), not the published ghcr.io
# images, so a pull request is tested against its own code.
#
# Examples covered, and what each one is here to prove:
#   addition            TinyGo module over the multipart upload path
#   addition-wat        same result via the inline base64 upload path
#   greet-component     WASM Component Model, WAVE-encoded string argument
#   http-server         WASI P2 proxy component serving real inbound HTTP
#   http-client         WASI P2 component making outgoing HTTP requests
#   filesystem          WASI P1 preopened directory round-trip
#   evaluate            latent component calls and cold redeploy after restart
#
# Usage:
#   tools/ci/integration-test.sh
#
# Environment:
#   PROPELLER_CI_SKIP_BUILD=1  reuse the existing propeller-ci/* images
#   CI_SKIP_EXTERNAL=1        skip http-client, which calls httpbin.org
#   CI_EXPECTED_ADDITION=30   expected sum for the addition examples
#   CI_HTTP_SERVER_PORT=8044  port the http-server workload must bind
#   CI_PROPLET_DIRS=/tmp      host dirs preopened for the filesystem example
#   CI_ATOM_IDENTIFIER        Atom login    (default: admin)
#   CI_ATOM_SECRET            Atom password (default: $ATOM_ADMIN_SECRET in docker/.env)
#   CI_KEEP_STACK=1           leave the containers running on exit

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO_ROOT"

MANAGER_URL="${CI_MANAGER_URL:-http://localhost:7070}"
ATOM_URL="${CI_ATOM_URL:-http://localhost:8080}"

# 10 + 20. Covers both the TinyGo module and the WAT/base64 variant.
EXPECTED_ADDITION="${CI_EXPECTED_ADDITION:-30}"
# Must match CI_HTTP_SERVER_PORT in docker/compose.propeller.ci.yaml, which is
# the port published from the proplet container.
HTTP_SERVER_PORT="${CI_HTTP_SERVER_PORT:-8044}"

# Task states (pkg/task.State): 0 Pending, 1 Scheduled, 2 Running, 3 Completed.
STATE_RUNNING=2
STATE_COMPLETED=3

log()   { printf '\n\033[1;34m==> %s\033[0m\n' "$*"; }
info()  { printf '    %s\n' "$*"; }
pass()  { printf '\033[1;32m    PASS\033[0m %s\n' "$*"; }

fail() {
    printf '\n\033[1;31m==> FAIL: %s\033[0m\n' "$*" >&2
    exit 1
}

# Logs can include provisioning credentials, arguments and results. Only emit
# container state and counts, even when a service writes non-JSON logs.
dump_diagnostics() {
    {
        for container in propeller-atom propeller-fluxmq-node1 propeller-nginx \
            propeller-manager propeller-proplet propeller-proxy; do
            echo "----- $container -----"
            docker inspect -f 'state={{.State.Status}} exit={{.State.ExitCode}} restarts={{.RestartCount}}' \
                "$container" 2>/dev/null || continue
            docker logs --tail 500 "$container" 2>&1 | awk '
                /"level":"ERROR"|panic:|fatal runtime error/ { errors++ }
                /"level":"WARN"/ { warnings++ }
                END { printf "last %d lines: errors=%d warnings=%d\n", NR, errors, warnings }
            ' || true
        done
    } >&2
}

cleanup() {
    local status=$?
    if [ -n "${latent_dir:-}" ]; then
        info "evaluate missing replies: $missing_replies"
        if [ -n "${latent_id:-}" ]; then
            json -f -X POST "${MANAGER_URL}/tasks/${latent_id}/stop" >/dev/null || status=1
            json -f -X DELETE "${MANAGER_URL}/tasks/${latent_id}" >/dev/null || status=1
        fi
        rm -rf -- "$latent_dir" || status=1
    fi
    if [ "$status" -ne 0 ]; then
        dump_diagnostics
    fi
    if [ "${CI_KEEP_STACK:-0}" = "1" ]; then
        info "CI_KEEP_STACK=1, leaving containers running"
    else
        log "Tearing down"
        make stop-propeller-ci >/dev/null 2>&1 || true
        make stop-base >/dev/null 2>&1 || true
    fi
    exit "$status"
}

# wait_for_url polls a URL until it answers 2xx, up to a timeout in seconds.
# A real request is required; testing the string only checks it is non-empty.
wait_for_url() {
    local what="$1" url="$2" timeout="$3"
    local deadline=$((SECONDS + timeout))

    until curl -sSf -o /dev/null --max-time 2 "$url"; do
        if (( SECONDS >= deadline )); then
            fail "$what ($url) did not become ready within ${timeout}s"
        fi
        sleep 2
    done
    pass "$what ready"
}

# assert_eq compares an actual value against an expected one.
assert_eq() {
    local what="$1" expected="$2" actual="$3"
    if [ "$actual" != "$expected" ]; then
        fail "$what: value did not match"
    fi
    pass "$what = $actual"
}

# assert_log_contains fails unless the container's logs contain the pattern.
# Logs are captured first to avoid a SIGPIPE failure under `set -o pipefail`.
assert_log_contains() {
    local container="$1" pattern="$2" what="$3"
    local logs
    logs="$(docker logs "$container" 2>&1 || true)"
    if ! grep -qF -- "$pattern" <<<"$logs"; then
        fail "$what (no '$pattern' in $container logs)"
    fi
    pass "$what"
}

# wait_for_log_contains polls a container's logs until the pattern appears.
# The manager HTTP endpoint can answer /health before its MQTT subscriptions are
# established, so tasks started right after that would have their results
# published before the manager is listening for them.
wait_for_log_contains() {
    local container="$1" pattern="$2" what="$3" timeout="${4:-180}" since="${5:-0}"
    local deadline=$((SECONDS + timeout)) logs

    while true; do
        logs="$(timeout 5 docker logs --since "$since" "$container" 2>&1 || true)"
        if grep -qF -- "$pattern" <<<"$logs"; then
            pass "$what"
            return 0
        fi
        if (( SECONDS >= deadline )); then
            fail "$what (no '$pattern' in $container logs)"
        fi
        sleep 0.2
    done
}

# assert_log_clean fails if a container logged an ERROR or panicked. WARN is
# allowed: a stock stack logs some (unconfigured FL coordinator, no local data
# store) and those are not failures.
assert_log_clean() {
    local container="$1"
    local logs offending
    logs="$(docker logs "$container" 2>&1)" || fail "could not read $container logs"
    # The negative test below deliberately causes one WAVE parser error.
    if [ "$container" = propeller-proplet ] && [ -n "${latent_id:-}" ]; then
        logs="$(grep -vF "Invocation of task ${latent_id} failed: ${wave_error}" <<<"$logs" || true)"
    fi
    # rumqttc logs "Unsolicited pubrec packet: N" at ERROR when a PUBREC
    # arrives for a packet id it has already resolved, which happens
    # intermittently while the proplet resumes an MQTT session. It is protocol
    # bookkeeping, not a fault, and it is logged from the client library rather
    # than from Propeller, so it is filtered out. Any other ERROR still fails.
    offending="$(grep -E '"level":"ERROR"|panic:|fatal runtime error' <<<"$logs" |
        grep -v 'Unsolicited pubrec packet' || true)"
    if [ -n "$offending" ]; then
        fail "$container logged an error or panicked"
    fi
    pass "$container logged no unexpected errors"
}

json() { curl -sS --max-time 30 "$@"; }

# --- task helpers ----------------------------------------------------------
#
# Every example follows create -> upload -> start -> wait, with the details
# (upload mechanism, CLI args, daemon mode) varying. These helpers keep the
# per-example blocks to their interesting assertions.

# create_task <json-body> -> echoes the task id. The body is passed through
# verbatim so each example can match its documented create call exactly.
create_task() {
    local body="$1" id
    id="$(json -X POST "${MANAGER_URL}/tasks" \
        -H 'Content-Type: application/json' -d "$body" | jq -r '.id // empty')"
    [ -n "$id" ] || fail "could not create task"
    printf '%s' "$id"
}

# upload_multipart <task-id> <wasm-file> — the /upload endpoint.
upload_multipart() {
    local id="$1" file="$2" response
    response="$(json -X PUT "${MANAGER_URL}/tasks/${id}/upload" -F "file=@${file}")"
    assert_eq "upload accepted for $id" "$id" "$(jq -r '.id // empty' <<<"$response")"
    [ "$(jq -r '.file // empty' <<<"$response")" != "" ] || fail "task ${id} has no file after upload"
}

# upload_base64 <task-id> <wasm-file> — the JSON body upload path used by the
# addition-wat example, which carries the module inline as base64.
upload_base64() {
    local id="$1" file="$2" encoded response
    encoded="$(base64 -w0 <"$file")"
    response="$(json -X PUT "${MANAGER_URL}/tasks/${id}" \
        -H 'Content-Type: application/json' \
        -d "$(jq -n --arg file "$encoded" '{file: $file}')")"
    assert_eq "base64 upload accepted for $id" "$id" "$(jq -r '.id // empty' <<<"$response")"
    [ "$(jq -r '.file // empty' <<<"$response")" != "" ] || fail "task ${id} has no file after base64 upload"
}

# start_task <task-id>
start_task() {
    local id="$1"
    assert_eq "task ${id} accepted for start" "true" \
        "$(json -X POST "${MANAGER_URL}/tasks/${id}/start" | jq -r '.started // false')"
}

# wait_task <task-id> [timeout] -> echoes the final task JSON once it reaches a
# terminal state. A failure or interrupted state is fatal.
wait_task() {
    local id="$1" timeout="${2:-120}"
    local deadline=$((SECONDS + timeout)) task state

    while true; do
        task="$(json "${MANAGER_URL}/tasks/${id}")"
        state="$(jq -r '.state' <<<"$task")"
        case "$state" in
            "$STATE_COMPLETED") printf '%s' "$task"; return 0 ;;
            # 4 Failed, 5 Skipped, 6 Interrupted
            4 | 5 | 6) fail "task ${id} ended in terminal state ${state}" ;;
        esac
        if (( SECONDS >= deadline )); then
            fail "task ${id} did not complete within ${timeout}s (state=${state})"
        fi
        sleep 1
    done
}

# wait_task_running <task-id> [timeout] -> echoes the task JSON once it is
# Running. Daemon workloads stay in this state for as long as they run, so they
# never reach Completed on their own.
wait_task_running() {
    local id="$1" timeout="${2:-120}"
    local deadline=$((SECONDS + timeout)) task state

    while true; do
        task="$(json "${MANAGER_URL}/tasks/${id}")"
        state="$(jq -r '.state' <<<"$task")"
        case "$state" in
            "$STATE_RUNNING") printf '%s' "$task"; return 0 ;;
            4 | 5 | 6) fail "task ${id} ended in terminal state ${state}" ;;
        esac
        if (( SECONDS >= deadline )); then
            fail "task ${id} did not start within ${timeout}s (state=${state})"
        fi
        sleep 1
    done
}

# assert_result <label> <expected> <task-json>
# The single-value examples print their result with a trailing newline, so
# compare with newlines stripped.
assert_result() {
    local label="$1" expected="$2" task="$3" actual
    actual="$(jq -r '.results // ""' <<<"$task" | tr -d '\r\n')"
    [ "$actual" = "$expected" ] || fail "$label result did not match"
    pass "$label result matched"
}

# assert_result_contains <label> <substring> <task-json>
assert_result_contains() {
    local label="$1" needle="$2" task="$3"
    if ! jq -r '.results // ""' <<<"$task" | grep -qF -- "$needle"; then
        fail "$label: results do not contain '$needle'"
    fi
    pass "$label results contain '$needle'"
}

# assert_http <label> <expected-body> <url> [curl-args...]
assert_http() {
    local label="$1" expected="$2" url="$3"
    shift 3
    local body deadline=$((SECONDS + 30))
    # The proplet returns "started at port ..." before the workload is
    # accepting connections, so poll rather than assume.
    while true; do
        body="$(curl -sS -m 5 "$@" "$url" 2>/dev/null || true)"
        if [ "$body" = "$expected" ]; then
            pass "$label ($url) = $expected"
            return 0
        fi
        if (( SECONDS >= deadline )); then
            fail "$label ($url): response did not match"
        fi
        sleep 1
    done
}

# --- latent component ------------------------------------------------------
latent_dir=""
latent_id=""
missing_replies=0
wave_error="Failed to parse WAVE argument 'invalid' for export 'evaluate':"

# This is the WAVE boundary. The component takes two f64s and returns a bool,
# while the Manager accepts and returns strings. Never coerce a missing result
# or a JSON boolean to the WAVE string "false".
invoke_evaluate() {
    local phase="$1" reading="$2" expected="$3"
    local payload stats status elapsed reply="$latent_dir/reply"
    payload="$(jq -cn --arg reading "$reading" '{inputs: [$reading, "90.0"]}')"
    : >"$reply"
    if ! stats="$(curl -sS --max-time 15 -o "$reply" -w '%{http_code} %{time_total}' \
        -X POST "${MANAGER_URL}/tasks/${latent_id}/invoke" \
        -H 'Content-Type: application/json' -d "$payload")" || [ ! -s "$reply" ]; then
        missing_replies=$((missing_replies + 1))
        fail "$phase: missing invoke reply"
    fi
    read -r status elapsed <<<"$stats"
    info "$phase: HTTP $status in ${elapsed}s"

    # Reject duplicate keys and trailing bytes before inspecting the values.
    "$latent_dir/valid-json" <"$reply" || fail "$phase: malformed JSON reply"
    if [ "$expected" = invalid ]; then
        # The current API maps Proplet execution errors to HTTP 500. A broker
        # timeout or a generic server error must not pass as input rejection.
        if [ "$status" != 500 ] || ! jq -es --arg prefix "$wave_error" '
            length == 1 and (.[0] | keys == ["error"] and (.error | startswith($prefix)))
        ' "$reply" >/dev/null 2>&1; then
            fail "$phase: expected a WAVE parse error"
        fi
    else
        if jq -es 'length == 1 and (.[0] | .results == null or .results == "")' "$reply" >/dev/null 2>&1; then
            missing_replies=$((missing_replies + 1))
            fail "$phase: missing invoke result"
        fi
        if [ "$status" != 200 ] || ! jq -es --arg expected "$expected" '
            . == [{"invoked": true, "results": $expected}]
        ' "$reply" >/dev/null 2>&1; then
            fail "$phase: malformed or mismatched invoke reply"
        fi
    fi
    pass "$phase: verified serialized reply"
}

# Manager marks a task Running on dispatch. Only the Proplet can confirm
# precompilation, and docker restart retains the previous process's logs.
deploy_evaluate() {
    local since="$1" start
    start="$(date +%s%3N)"
    start_task "$latent_id"
    wait_for_log_contains propeller-proplet \
        "Latent task ${latent_id} precompiled and ready for on-demand invocation" \
        "evaluate ready" 30 "$since"
    info "cold start to ready: $(($(date +%s%3N) - start))ms"
}

proplet_started_at() {
    timeout 5 docker inspect -f '{{.State.StartedAt}}' propeller-proplet
}

# A stale record can remain alive for ten seconds after a restart. Require
# fresh discovery AND a heartbeat newer than a sample taken after restart.
wait_for_rediscovery() {
    local worker="$1" since="$2" sample deadline
    sample="$(json -f "${MANAGER_URL}/proplets" |
        jq -er --arg id "$worker" '.proplets[] | select(.id == $id) | .last_alive_at')"
    wait_for_log_contains propeller-manager "refreshed metadata for known proplet" \
        "manager received fresh discovery" 45 "$since"
    deadline=$((SECONDS + 30))
    until curl -fsS --max-time 3 "${MANAGER_URL}/proplets" |
        jq -e --arg id "$worker" --arg sample "$sample" '
            [.proplets[] | select(.alive == true)] |
            length == 1 and .[0].id == $id and (.[0].last_alive_at | type == "string" and . != $sample)
        ' >/dev/null; do
        (( SECONDS < deadline )) || fail "no fresh heartbeat for the restarted proplet"
        sleep 1
    done
    pass "same proplet registered a fresh heartbeat"
}

test_latent_invocation() {
    local worker before after
    log "Example: evaluate (latent component, in-process Wasmtime)"
    latent_dir="$(mktemp -d)"
    go build -mod=readonly -o "$latent_dir/valid-json" ./tools/ci/valid-json
    go run -mod=readonly ./tools/ci/evaluate >"$latent_dir/evaluate.wasm"
    worker="$(json -f "${MANAGER_URL}/proplets" |
        jq -er '[.proplets[] | select(.alive == true)] | select(length == 1) | .[0].id')" ||
        fail "evaluate requires exactly one live proplet"
    before="$(proplet_started_at)"
    # A broadcast deployment lets us start the same task again without a
    # stale task-to-worker pin. Invocations still target the single worker.
    latent_id="$(create_task '{"name":"evaluate","latent":true,"broadcast":true}')"
    upload_multipart "$latent_id" "$latent_dir/evaluate.wasm"
    deploy_evaluate "$before"
    invoke_evaluate first 21.5 false
    invoke_evaluate warm-equal 90.0 false
    invoke_evaluate warm-above 97.0 true
    invoke_evaluate invalid-input invalid invalid
    invoke_evaluate warm-after-invalid 97.0 true
    [ "$(proplet_started_at)" = "$before" ] || fail "proplet restarted during warm calls"

    log "Restarting only the Proplet; recovery: explicit redeploy of the same task and bytes"
    timeout 30 docker restart propeller-proplet >/dev/null
    after="$(proplet_started_at)"
    [[ -n "$after" && "$before" != "$after" ]] || fail "proplet did not restart"
    wait_for_rediscovery "$worker" "$after"
    deploy_evaluate "$after"
    invoke_evaluate cold-after-restart 97.0 true
}

# The focused harness tests source the helpers without touching the stack.
if [[ "${BASH_SOURCE[0]}" != "$0" ]]; then
    return 0
fi
trap cleanup EXIT

# ---------------------------------------------------------------------------
# 1. Build the images under test
# ---------------------------------------------------------------------------

if [ "${PROPELLER_CI_SKIP_BUILD:-0}" != "1" ]; then
    log "Building images under test"
    make ci-images
fi

[ -x ./build/cli ] || fail "build/cli is missing — run without PROPELLER_CI_SKIP_BUILD=1"
[ -f build/addition.wasm ] || fail "build/addition.wasm is missing — run without PROPELLER_CI_SKIP_BUILD=1"

# ---------------------------------------------------------------------------
# 2. Start the base services (Atom, FluxMQ, Nginx) and wait for Atom
# ---------------------------------------------------------------------------

# Use the host owner's UID to read only the per-service 0600 credentials.
# Keep the inventory with the test database so interrupted runs can resume.
export PROPELLER_UID="$(id -u)" PROPELLER_GID="$(id -g)"
export PROPELLER_TENANT_NAME="${CI_TENANT_NAME:-propeller-ci}"
export CI_ATOM_URL="$ATOM_URL"
# The inventory changes between standalone and CI. Check the resolved
# volume names too so an overlay edit cannot replay standalone tasks.
manager_volume() {
    docker compose -f docker/compose.propeller.yaml "$@" --env-file docker/.env config --format json |
        jq -er '.services.manager.volumes[] as $v | select($v.target == "/tmp" and $v.type == "volume") | .volumes[$v.source].name'
}
standalone_store="$(manager_volume)"
ci_store="$(manager_volume -f docker/compose.propeller.ci.yaml)"
[[ "$ci_store" != "$standalone_store" ]] || fail "CI and standalone share Manager storage"
PROPELLER_CONFIG_DIR=/unused/standalone MANAGER_STORAGE_TYPE=postgres \
    MANAGER_DURABLE_EXECUTION=true MANAGER_EXECUTION_AUTH_FILE=/unused/policy MANAGER_EXECUTION_FILE=/unused/runtime \
    MANAGER_POSTGRES_DB=standalone MANAGER_BADGER_PATH=/unused/store \
    docker compose -f docker/compose.propeller.yaml -f docker/compose.propeller.ci.yaml \
        --env-file docker/.env config --format json |
    jq -e --arg dir "$REPO_ROOT/docker/.propeller-ci.toml.d/" '
        (.services.manager.environment | .MANAGER_STORAGE_TYPE == "badger" and
            .MANAGER_BADGER_PATH == "/tmp/badger" and
            .MANAGER_DURABLE_EXECUTION == "false" and
            .MANAGER_EXECUTION_FILE == null and .MANAGER_EXECUTION_AUTH_FILE == null and
            all(keys[]; startswith("MANAGER_POSTGRES_") | not)) and
        all(["manager", "proplet", "proxy"][] as $s | .services[$s].volumes[] |
            select(.type == "bind"); .read_only and (.source | startswith($dir)))
    ' >/dev/null || fail "CI must use its own credentials and local Manager store"
log "Preparing Atom V2"
bash tools/ci/build-atom-v2.sh
log "Starting base services"
make start-base
wait_for_url "atom" "${ATOM_URL}/health/ready" 240

log "Validating the optional X.509 listener with the deployed nginx modules"
docker compose -f docker/compose.yaml --env-file docker/.env run --rm --no-deps \
    -v "$REPO_ROOT/docker/nginx/nginx-x509.conf:/etc/nginx/nginx.conf.template:ro" \
    --entrypoint /docker-entrypoint.d/entrypoint.sh nginx -t

# ---------------------------------------------------------------------------
# 3. Provision the V2 app and issue separate credentials for each service
# ---------------------------------------------------------------------------

log "Provisioning Atom V2 service accounts and control channel"
bash tools/ci/provision-v2.sh

# ---------------------------------------------------------------------------
# 4. Start Propeller and wait for the proplet to register
#
# PROPLET_HTTP_ENABLED lets workloads make outgoing requests and serve inbound
# HTTP; PROPLET_DIRS preopens host directories into WASI P1 guests.
# ---------------------------------------------------------------------------

log "Starting Propeller"
# shellcheck disable=SC2086
PROPLET_HTTP_ENABLED=true PROPLET_DIRS="${CI_PROPLET_DIRS:-/tmp}" \
    make start-propeller-ci
wait_for_url "manager" "${MANAGER_URL}/health" 180

log "Waiting for the proplet to register"
# The count defaults to 0 so a transient empty response reads as "not yet".
alive_proplets() {
    local count
    count="$(json "${MANAGER_URL}/proplets" 2>/dev/null |
        jq -r '[.proplets[]? | select(.alive == true)] | length' 2>/dev/null)" || count=""

    printf '%s' "${count:-0}"
}

wait_for_proplet() {
    local deadline=$((SECONDS + 180))
    until [ "$(alive_proplets)" -ge 1 ]; do
        if (( SECONDS >= deadline )); then
            fail "no proplet registered as alive within 180s"
        fi
        sleep 2
    done
    pass "proplet registered and alive"
}

wait_for_proplet
wait_for_log_contains propeller-manager "Subscribe to MQTT topic completed successfully" "manager subscribed to control topics"

# ---------------------------------------------------------------------------
# 5. Deploy the examples
# ---------------------------------------------------------------------------

log "Example: addition (TinyGo module, multipart upload)"
addition_id="$(create_task '{"name":"add","inputs":[10,20]}')"
info "task id: $addition_id"
upload_multipart "$addition_id" build/addition.wasm
start_task "$addition_id"
addition_task="$(wait_task "$addition_id")"
assert_result "addition" "$EXPECTED_ADDITION" "$addition_task"
assert_eq "addition ran on a proplet" "true" \
    "$(jq -r '(.proplet_id // "") != ""' <<<"$addition_task")"

if [ "${CI_TEST_MANAGER_ROTATION:-0}" = 1 ]; then
    log "Rotating the test Manager credential and verifying stored task recovery"
    rotated_worker="$(jq -er '.proplet_id' <<<"$addition_task")"
    bash tools/ci/provision-v2.sh rotate-manager
    docker compose -f docker/compose.propeller.yaml -f docker/compose.propeller.ci.yaml \
        --env-file docker/.env up -d --force-recreate --no-deps manager
    wait_for_url "manager" "${MANAGER_URL}/health" 180
    wait_for_log_contains propeller-manager "Subscribe to MQTT topic completed successfully" \
        "manager subscribed after rotation"
    assert_result "restored addition" "$EXPECTED_ADDITION" "$(json "${MANAGER_URL}/tasks/${addition_id}")"
    # A persisted heartbeat can already be stale when the Manager returns.
    # Confirm a new one over the rotated connection before another dispatch.
    previous_heartbeat="$(json -f "${MANAGER_URL}/proplets" |
        jq -er --arg id "$rotated_worker" '[.proplets[]? | select(.id == $id) | .last_alive_at][0] // "none"')"
    heartbeat_deadline=$((SECONDS + 45))
    until curl -fsS --max-time 3 "${MANAGER_URL}/proplets" |
        jq -e --arg id "$rotated_worker" --arg previous "$previous_heartbeat" '
            any(.proplets[]?; .id == $id and .alive == true and
                (.last_alive_at | type == "string" and . != $previous))
        ' >/dev/null; do
        (( SECONDS < heartbeat_deadline )) || fail "no fresh heartbeat after Manager rotation"
        sleep 1
    done
    pass "Manager received a fresh heartbeat after rotation"
    assert_log_clean propeller-manager
fi

log "Example: addition-wat (WAT module, base64 upload)"
# Same example compiled from WebAssembly text, carried inline as base64 in the
# task body rather than multipart. Exercises the other upload path.
addition_wat_id="$(create_task '{"name":"add","inputs":[10,20]}')"
info "task id: $addition_wat_id"
upload_base64 "$addition_wat_id" build/addition-wat.wasm
start_task "$addition_wat_id"
addition_wat_task="$(wait_task "$addition_wat_id")"
assert_result "addition-wat" "$EXPECTED_ADDITION" "$addition_wat_task"

log "Example: greet-component (WASM Component Model)"
# The task name must match the WIT export (greet) and the argument is
# WAVE-encoded. wasmtime wants double quotes here: greet('World') is rejected
# with "invalid token", greet("World") returns the string.
greet_id="$(create_task '{"name":"greet","inputs":["\"World\""]}')"
info "task id: $greet_id"
upload_multipart "$greet_id" build/greet-component.wasm
start_task "$greet_id"
greet_task="$(wait_task "$greet_id")"
assert_result "greet-component" '"Hello, World!"' "$greet_task"

log "Example: http-server (WASI P2 proxy component, daemon)"
# -Scli is required: the component imports wasi:cli/environment, which the
# proplet's default -Shttp alone does not link. The port must be given as
# --addr; a --port argument is passed through to the component and ignored
# for binding, which would leave the workload on the default proxy port.
http_server_id="$(create_task "{\"name\":\"_start\",\"daemon\":true,\"cli_args\":[\"-Scli\",\"--addr\",\"0.0.0.0:${HTTP_SERVER_PORT}\"]}")"
info "task id: $http_server_id"
upload_multipart "$http_server_id" build/http-server.wasm
start_task "$http_server_id"
http_server_task="$(wait_task_running "$http_server_id")"
pass "http-server daemon started ($(jq -r '.results // ""' <<<"$http_server_task" | tr -d '\n'))"

# The proplet reports the port before the component is accepting connections.
assert_http "http-server /health" "ok" "http://localhost:${HTTP_SERVER_PORT}/health"
assert_http "http-server /" "Hello from proplet WASM HTTP server!" "http://localhost:${HTTP_SERVER_PORT}/"
assert_http "http-server /echo" "Hello from curl" "http://localhost:${HTTP_SERVER_PORT}/echo" -X POST -d 'Hello from curl'

if [ "${CI_SKIP_EXTERNAL:-0}" = "1" ]; then
    log "Example: http-client SKIPPED (CI_SKIP_EXTERNAL=1)"
else
    log "Example: http-client (WASI P2 outgoing HTTP)"
    # -Shttp is required or the component's wasi:http/types import is unlinked.
    # NOTE: this example calls httpbin.org, so it depends on a third-party
    # service being reachable. Set CI_SKIP_EXTERNAL=1 to drop it from the run.
    http_client_id="$(create_task '{"name":"_start","cli_args":["-Shttp"]}')"
    info "task id: $http_client_id"
    upload_multipart "$http_client_id" build/http-client.wasm
    start_task "$http_client_id"
    http_client_task="$(wait_task "$http_client_id" 180)"
    assert_result_contains "http-client" "httpbin.org/get" "$http_client_task"
    assert_result_contains "http-client" "Status: 200 OK" "$http_client_task"
fi

# ---------------------------------------------------------------------------
# 6. Check the logs from the external-runtime phase
#
# These run before the proplet restart below: `docker logs` only shows the
# current container instance, so the messages from the tasks above are gone
# once the proplet is recreated.
# ---------------------------------------------------------------------------

# Clear the live daemon assignment while the original worker is still
# available. A persistent Manager would otherwise recover it on the new
# in-process worker, which never hosted this daemon.
json -f -X POST "${MANAGER_URL}/tasks/${http_server_id}/stop" >/dev/null
wait_for_log_contains propeller-proplet "Stopping Host runtime app: task_id=${http_server_id}" \
    "external worker received HTTP daemon stop"

log "Checking service logs (external runtime phase)"
# The manager's "successfully created proplet" line is not asserted: the
# discovery message is published once at startup and may race the manager's
# subscription. The /proplets assertion above is the registration check.
assert_log_contains propeller-manager "MQTT connection established" "manager connected to MQTT"
assert_log_contains propeller-manager "Subscribe to MQTT topic completed successfully" "manager subscribed to control topics"
assert_log_contains propeller-manager "\"msg\":\"Starting task completed successfully\"" "manager started a task"
assert_log_contains propeller-proplet "Decoded wasm binary" "proplet received a wasm module"
assert_log_contains propeller-proplet "Starting Host runtime app" "proplet ran a task on the external runtime"
for id in "$addition_id" "$addition_wat_id" "$greet_id"; do
    assert_log_contains propeller-proplet "Successfully published result for task ${id}" \
        "proplet published the result for ${id}"
done
[ "${CI_SKIP_EXTERNAL:-0}" = "1" ] ||
    assert_log_contains propeller-proplet "Successfully published result for task ${http_client_id}" \
        "proplet published the result for ${http_client_id}"

for container in propeller-manager propeller-proplet propeller-proxy; do
    assert_log_clean "$container"
done

# ---------------------------------------------------------------------------
# 7. filesystem on the in-process Wasmtime runtime
#
# PROPLET_DIRS is only honoured by the in-process runtime, so restart the
# proplet with PROPLET_EXTERNAL_WASM_RUNTIME="" to select it.
# ---------------------------------------------------------------------------

log "Example: filesystem (WASI P1 preopened dirs, in-process runtime)"
log "Restarting the proplet on the in-process Wasmtime runtime"
# shellcheck disable=SC2086
PROPLET_EXTERNAL_WASM_RUNTIME="" PROPLET_HTTP_ENABLED=true PROPLET_DIRS="${CI_PROPLET_DIRS:-/tmp}" \
    make stop-propeller-ci
# Use seconds below the Manager's 10s alive timeout, including on restart.
PROPLET_EXTERNAL_WASM_RUNTIME="" PROPLET_HTTP_ENABLED=true PROPLET_DIRS="${CI_PROPLET_DIRS:-/tmp}" \
    PROPLET_LIVELINESS_INTERVAL=2 make start-propeller-ci
wait_for_url "manager" "${MANAGER_URL}/health" 180
wait_for_proplet
wait_for_log_contains propeller-manager "Subscribe to MQTT topic completed successfully" "manager subscribed to control topics"

filesystem_id="$(create_task '{"name":"_start"}')"
info "task id: $filesystem_id"
upload_multipart "$filesystem_id" build/filesystem.wasm
start_task "$filesystem_id"
filesystem_task="$(wait_task "$filesystem_id")"
assert_result_contains "filesystem" "All filesystem operations succeeded" "$filesystem_task"
assert_result_contains "filesystem" "Round-trip verification OK" "$filesystem_task"

# ---------------------------------------------------------------------------
# 8. Verify repeated invocation and restart recovery, then check service logs
# ---------------------------------------------------------------------------

test_latent_invocation

log "Checking service logs (in-process runtime phase)"
assert_log_contains propeller-proplet "Using Wasmtime runtime" "proplet selected the in-process runtime"
assert_log_contains propeller-proplet "Starting Wasmtime runtime app" "proplet ran the task on the in-process runtime"
assert_log_contains propeller-proplet "Successfully published result for task ${filesystem_id}" \
    "proplet published the filesystem result"

for container in propeller-manager propeller-proplet propeller-proxy; do
    assert_log_clean "$container"
done

log "Integration test passed"
