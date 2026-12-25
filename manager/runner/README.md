# Manager durable execution runner

This package is an opt-in composition point. Enabling the PostgreSQL store
alone starts no work. It creates no listeners, registrations or source
consumers. The embedding Manager owns their lifecycle and authorization.

## Startup

1. Provision the [private execution listener and reciprocal TLS pins](../../pkg/execution/dispatch/README.md).
   Protect the deployment file, component directory and client keys against
   writes by application users. Use a read-only mount and restrict key reads
   to the Manager. Synchronize clocks with PostgreSQL and the workers.
2. Open [durable PostgreSQL storage](../../pkg/execution/README.md) through
   the Manager factory. Migrate before starting multiple Managers. Pass the
   database and store from the same repository set. Each Manager needs its own
   store instance because shutdown closes its claim gate.
3. Construct the runner once. Supply the loaded `*authz.Authority` and a
   `func(context.Context, execution.Claim) error` action processor. Missing
   grants or invalid deployment files fail startup. The processor must
   honor cancellation and keep arguments, results and provider errors private.

```go
r, err := runner.NewWithAuthority(repos.ExecutionDB, repos.Execution, deploymentPath, authority, apply)
if err != nil {
    return err
}
// Give trusted adapters r.Registry(), r.Dispatcher() and r.Tenants().
// Use the Manager's shared cancellation context and errgroup.
group.Go(func() error { return r.Start(ctx) })
```

Manager uses `NewWithAuthority` to cross-check every approved task,
principal, output and worker pool against the [invocation policy](../../pkg/execution/authz/README.md#upgrades-and-rollback).
Each version needs at least one matching route in its tenant and pool.
The registry probes only approved routes, including when several triggers
share a task. Embedders using the original `New` with a custom dispatch
callback remain responsible for their own placement policy at activation.

Use the returned tenant list as an allowlist for the other adapters. It is a
copy. Authenticate and authorize each operation separately, including reads,
publication and `Dispatcher().Cancel`. Save and activate approved revisions
through the registry. Pass `r.Catalog()` to adapters that validate pending
actions or reconcile previous sends. Each lookup returns an independent
copy of the deployment grant. Keep a failed or paused publication intact on restart.
The dispatcher rechecks the deployment grant for the pinned revision, even
on a warm worker. Its authorization callback must check current rights for
both identities, the tenant, revision, task and worker on each placement.
Translate a temporary authorization service outage to `execution.ErrNotReady`
in the callback. This blocks the current dispatch and schedules a bounded
retry. All other authorization errors deny the attempt without retrying.

For optional [schedules](../../pkg/execution/schedules.md), construct
`execution.NewScheduler(repos.ExecutionDB, scheduleAuthorizer)` before
starting the group. Handle its error. For each tenant in `r.Tenants()`, run
`scheduler.Start(serviceCtx, tenant, 16, 10*time.Second, observe)` in the
same group. Derive a separately authorized service context per tenant from
the shared context. Record bounded counts and suppress raw observer errors.
The scheduler accepts work into the same queue. Never recreate deadlines
on startup.

## Deployment file

Only a trusted operator supplies this JSON. Paths are absolute or relative
to the deployment file. Replace the illustrative worker DER SHA-256 pin,
component digest, paths, reviewed manifest and grants before use.

```json
{
  "pollMs": 250,
  "leaseSeconds": 60,
  "concurrency": 4,
  "tenants": [{
    "id": "tenant-a",
    "workers": [{
      "id": "worker-1", "pool": "reviewed",
      "address": "worker.internal:9443", "serverName": "worker.internal",
      "peerSHA256": "1111111111111111111111111111111111111111111111111111111111111111",
      "caFile": "ca.pem", "certFile": "manager.pem", "keyFile": "manager.key"
    }],
    "approvals": [{
      "triggerId": "rule", "taskId": "task", "artifactFile": "code.wasm",
      "runAs": "principal",
      "source": {"type": "stream", "binding": "input", "channel": "channel"},
      "fields": {"event.value": "f64"},
      "actions": [{"actionTemplate": "template", "outputId": "output"}],
      "function": {
        "id": "evaluate-v1",
        "digest": "sha256:2222222222222222222222222222222222222222222222222222222222222222",
        "export": "evaluate", "interfaceVersion": "evaluate@1.0.0",
        "inputs": [{"name": "reading", "type": "f64"}, {"name": "limit", "type": "f64"}],
        "result": "bool", "allowedImports": [], "pool": "reviewed",
        "limits": {
          "deadlineMs": 2000, "hostCallMs": 100, "memoryBytes": 16777216,
          "tableElements": 1024, "instances": 4, "inputBytes": 4096, "resultBytes": 64
        }
      }
    }]
  }]
}
```

Duplicate or unknown JSON members fail decoding. Use explicit empty `{}`
for no fields and `[]` for no actions. Secret parameters are unsupported.
Each tenant needs at least one route and grant. Each grant is unique by
tenant, trigger ID and function ID and needs a matching pool. Keep the
grants for older versions that must still run. The loader reads regular
files once, checks digests and retains the bytes by tenant, task and digest.
Restart to change grants, files or pins.

| Setting | Limit |
| --- | --- |
| JSON, each PEM, each component | 1 MiB, 64 KiB, 16 MiB |
| Total component bytes across grants | 64 MiB |
| Tenants, workers and grants across the file | 64, 64 and 128 |
| Poll, lease, concurrent processors | 10–60000 ms, 1–7200 s, 1–64 |

Allow enough lease time for probing and cold loading (up to 38 seconds),
authorization, execution or delivery, and persistence. Start reaps up to
64 expired leases per tenant immediately and on each tick, even at capacity.
It polls tenants in round-robin order and only claims available capacity.
Each database poll has a three-second timeout. A failed recovery transaction
halves that tenant's next batch down to a single lease. A successful full
batch increases the limit by one, up to 64. Poll and processing errors
increment `r.Failures()` without exposing their contents. Shutdown cancellation
does not count as a failure.

## Outcomes and rollback

Each compute claim goes to the dispatcher once. Before action handoff, the
runner loads the live claim and checks its pinned version, template and
output against the current deployment. A withdrawn grant fails before
sending. A read outage leaves the lease for recovery. Each approved claim
goes once to the injected processor with a deadline no later than lease
expiry. The processor must verify the live token, pending action, approved destination
and current authority, commit `BeginAction` before sending, and record
the evidence using `FinishAction`. A callback error alone never determines
a delivery outcome. A lost send stays uncertain after reaping until an
authorized reconciler verifies the original key at the destination.

Keep the original worker route and certificate pin during a rollout until
old attempts finish or are canceled. Withdrawing a grant stops new calls
and pending effects. An authorized cancellation can still interrupt the
original assignment using its tenant-scoped historical snapshot.

To roll back, stop intake and scheduling, cancel the group and wait for
`Start` to return `ctx.Err()` before closing storage. This cancels work,
calls `StopClaims` and joins the processors. Keep the ledger, pinned
components and action keys. Fence outstanding work and reconcile uncertain
sends before restoring a previous single writer. Leave the runner disabled
or restart with a fresh store and compatible deployment. Do not undo
migrations or replay unconfirmed sends.

Run `go test -race -count=2 -shuffle=on ./manager/runner`. Set
`PROPELLER_EXECUTION_TEST_DSN` to an isolated PostgreSQL instance for
per-test schemas. With cgo, also set `PROPELLER_EXECUTION_TEST_PROPLET`
to the local executable for loopback mTLS and real Wasmtime computation.
Tests simulate the action destination.
