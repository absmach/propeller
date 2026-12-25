#!/usr/bin/env bash
# Copyright (c) Abstract Machines
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail
cd "$(dirname "$0")/../.."

# Resolve the optional layers without starting containers or reading credentials.
export MANAGER_POSTGRES_HOST=db.invalid MANAGER_POSTGRES_PASS=test-only
export MANAGER_AUTH_DIR=/unused/authority MANAGER_EXECUTION_FILE=/run/authority/runtime.json
export PROPLET_EXECUTION_DIR=/unused/worker PROPLET_PRIVATE_IP=172.30.0.213
export MANAGER_EXECUTION_IMAGE=local/manager:test PROPLET_EXECUTION_IMAGE=local/proplet:test
export PROPLET_EXECUTION_POOL=test-pool PROPLET_EXECUTION_TENANT=test-tenant
export PROPLET_EXECUTION_MANAGER_SHA256=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
export PROPLET_EXTERNAL_WASM_RUNTIME=wasmtime

layers=(--env-file docker/.env -f docker/compose.propeller.yaml -f docker/compose.execution.yaml)
docker compose "${layers[@]}" config --format json |
    jq -e '.services.proplet.environment.PROPLET_EXECUTION_LISTEN == null' >/dev/null

docker compose "${layers[@]}" -f docker/compose.execution-worker.yaml config --format json |
    jq -e '
        .services.manager.image == env.MANAGER_EXECUTION_IMAGE and
        .services.manager.environment.MANAGER_EXECUTION_FILE == env.MANAGER_EXECUTION_FILE and
        (.services.proplet |
            .image == env.PROPLET_EXECUTION_IMAGE and
            .networks["propeller-base-net"].ipv4_address == env.PROPLET_PRIVATE_IP and
            all(.ports[]?; .target != 9443) and
            any(.volumes[]; .target == "/run/worker" and .read_only and .source == env.PROPLET_EXECUTION_DIR) and
            (.environment |
                .PROPLET_EXTERNAL_WASM_RUNTIME == "" and
                .PROPLET_EXECUTION_LISTEN == (env.PROPLET_PRIVATE_IP + ":9443") and
                .PROPLET_EXECUTION_TENANT == env.PROPLET_EXECUTION_TENANT and
                .PROPLET_EXECUTION_POOL == env.PROPLET_EXECUTION_POOL and
                .PROPLET_EXECUTION_MANAGER_SHA256 == env.PROPLET_EXECUTION_MANAGER_SHA256 and
                .PROPLET_EXECUTION_CA == "/run/worker/ca.crt" and
                .PROPLET_EXECUTION_CERT == "/run/worker/server.crt" and
                .PROPLET_EXECUTION_KEY == "/run/worker/server.key"))
    ' >/dev/null
