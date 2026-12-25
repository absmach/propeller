# Integration test

From the repository root in a disposable Linux checkout, run

```sh
tools/ci/integration-test.sh
```

Use Docker Compose v2, curl, jq, GNU coreutils and the build dependencies in
[the integration workflow](../../.github/workflows/integration-test.yml).
The script replaces the local provisioning files, starts the stack, tests
the component and HTTP examples, then switches to in-process Wasmtime.
The outgoing HTTP example uses httpbin.org. Set `CI_SKIP_EXTERNAL=1` to omit it.

## Latent invocation

The [fixture](evaluate/evaluate.wat) exports
`evaluate(reading: f64, limit: f64) -> bool`. It has no imports and compares
the two numbers with strict greater-than. The harness assembles it with the
repository's pinned Wasmtime Go dependency and uploads it once.

A single Proplet receives a broadcast deployment. The harness waits for
that task's precompile acknowledgement in the Proplet log before posting to
`/tasks/{taskID}/invoke`. Only the HTTP adapter handles WAVE strings.
For example, `{"inputs":["97.0","90.0"]}` must return
`{"invoked":true,"results":"true"}`. The three readings 21.5, 90 and 97
must return false, false and true at a limit of 90. A malformed argument must
produce the specific parser error within 15 seconds, followed by a successful
call on the same task.

The test restarts only the Proplet. It checks for a new process start time,
fresh discovery at the Manager and a new heartbeat from the same worker.
It explicitly starts the same stored task again, waits for a new precompile
acknowledgement and checks another real reply. This exercises cold redeployment.
Cold timing measures start through observed readiness, including polling.
Each HTTP timing measures a single round trip. The first missing or incorrect
reply fails the run. Cleanup reports the missing reply count, stops and deletes
the latent task, and removes temporary files even with `CI_KEEP_STACK=1`.

For quick checks without Docker, run `go test ./tools/ci/evaluate` and
`bash tools/ci/test-integration-helpers.sh`.
