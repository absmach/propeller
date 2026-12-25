#!/usr/bin/env bash
# Copyright (c) Abstract Machines
# SPDX-License-Identifier: Apache-2.0

# Run from the repository root against the isolated CI database.
set -euo pipefail
set +x
umask 077
export PROPELLER_ATOM_IDENTIFIER="${CI_ATOM_IDENTIFIER:-admin}"
export PROPELLER_ATOM_SECRET="${CI_ATOM_SECRET:-${ATOM_ADMIN_SECRET:-$(sed -n 's/^ATOM_ADMIN_SECRET=//p' docker/.env | tail -1)}}"
: "${PROPELLER_ATOM_SECRET:?missing CI Atom password}"
# Keep the helper and the CI Compose overlay on one dedicated inventory,
# including when the operator has exported a standalone config directory.
inventory="$PWD/docker/.propeller-ci.toml"
config_dir="$inventory.d"
cli=("${CI_CLI:-./build/cli}" --atom-url "${CI_ATOM_URL:-http://localhost:8080}" provision -f "$inventory")
if [[ ${1:-} = rotate-manager ]]; then
    "${cli[@]}" rotate manager
    exit 0
fi
"${cli[@]}" --without-proxy
"${cli[@]}" add-proxy
for component in manager proplet-1 proxy; do
    file="$config_dir/$component.toml"
    test "$(stat -c %a "$file")" = 600
    test "$(grep -c '^\[' "$file")" = 1
    grep -q "^\[${component%-1}\]$" "$file"
    grep -q '^[[:space:]]*api_key = "[^"]\+"' "$file"
done
