#!/usr/bin/env bash
# Run only against the binaries listed in the reference app runbook.
set -euo pipefail
cd "$(dirname "$0")/../.."
umask 077
for name in ATOM_BIN PROTON_BIN FLUXMQ_BIN APPLICATION_FLUXMQ_BIN PROPELLER_EXECUTION_TEST_PROPLET; do
    if [[ ${!name:-} != /* || ! -x ${!name:-} ]]; then
        echo "Set $name to the absolute path of a local executable" >&2
        exit 1
    fi
done
export PG_BIN=${PG_BIN:-$(pg_config --bindir)}
[[ $("$PG_BIN/postgres" --version) == *' 15.'* ]] || { echo "Set PG_BIN for PostgreSQL 15" >&2; exit 1; }
python3 -c 'import pika, psutil, psycopg, wasmtime.component, yaml'
bin=$(mktemp -d)
trap 'rm -rf -- "$bin"' EXIT
export MANAGER_BIN=$bin/manager CI_CLI=$bin/cli ALARM_HELPER=$bin/helpers
go build -o "$MANAGER_BIN" ./cmd/manager
go build -o "$CI_CLI" ./cmd/cli
go test -c -o "$ALARM_HELPER" ./manager/runner
python3 -Bu tools/ci/test-alarms.py
