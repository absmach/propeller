#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
umask 077
for name in ATOM_BIN PROTON_BIN PROPELLER_EXECUTION_TEST_PROPLET; do
    [[ ${!name:-} = /* && -x ${!name:-} ]] || { echo "Set $name to a local executable (absolute path)" >&2; exit 1; }
done
export PG_BIN=${PG_BIN:-$(pg_config --bindir)}
[[ $("$PG_BIN/postgres" --version) == *' 15.'* ]] || { echo "Set PG_BIN for PostgreSQL 15" >&2; exit 1; }
python3 -c 'import pika, psutil, psycopg, wasmtime.component, yaml'
bin=$(mktemp -d)
trap 'rm -rf -- "$bin"' EXIT
export ALARM_HELPER=$bin/alarms REPORT_TEST=$bin/reports
go test -c -o "$ALARM_HELPER" ./manager/runner
go test -race -c -o "$REPORT_TEST" ./examples/event-execution/reports
python3 -Bu tools/ci/test-reports.py
