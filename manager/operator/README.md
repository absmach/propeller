# Investigating durable execution

Use this API only on the private Manager listener. Keep the
[Atom authority, network restrictions and service grants](../../pkg/execution/authz/README.md)
in place. A bearer fixes the caller and tenant. Manager rejects forwarded
identities and tenant overrides. Use a private token file outside the source
tree, readable only by its owner. The execution client verifies HTTPS, allows
HTTP only on loopback, never follows redirects and ignores the legacy CLI's
TLS verification flag.

The routes are opt-in. In durable mode, wrap the private legacy handler in
`api.WithExecution(legacy, operator.Config{...})` and stop startup on error.
Pass the verified runner's Registry, Catalog, Dispatcher and Tenants, the
execution Store and DB, Authority and Logger. The Dispatcher must be the
runner's dispatcher so cancellation can interrupt an assigned worker.
A source installation must supply `Source(ctx, key)` backed by the Atom
binding status lookup. Only `execution.ErrNotFound` means unmanaged.
Supply `Observe(ctx, tenant)` for live measurements. This package starts no
listeners, sources, workers or schedulers. Enabling ordinary task mode alone
does not install these routes.

## Permissions and calls

Send one bearer header and use JSON for POST requests. All commands require
the current integer `generation`, including zero for new registrations and
unclaimed runs. Only registration takes a `snapshot` and only activation
needs a positive `revision`. The registration shape is
`{"generation":0,"snapshot":{...}}` with a [reviewed snapshot](../../pkg/execution/example.json).
The path trigger and authenticated tenant must match that snapshot. A
function version and its trigger revision register together. The deployment
catalog must independently approve the exact manifest and binding.

| HTTP route | Go method on `sdk.ExecutionClient` | Atom operation and resource |
| --- | --- | --- |
| POST /triggers/{id}/register | Register | edit trigger and publish function version |
| POST /triggers/{id}/activate | Activate | activate trigger, including rollback to a verified revision |
| GET /triggers/{id} | TriggerStatus | history on trigger |
| GET /triggers/{id}/versions/{version} | Version | history on trigger and publish on version |
| POST /triggers/{id}/pause or /resume | Pause, Resume | pause on trigger |
| GET /runs | ListRuns | list tenant, history on any requested trigger and each returned run |
| GET /runs/{id} | GetRun | history on stored trigger |
| POST /runs/{id}/retry or /cancel | Retry, Cancel | retry or cancel on stored trigger |
| GET /execution/metrics | Metrics | admin for caller's tenant |

The SDK constructor is `sdk.NewExecutionClient(managerURL, bearer)`.
Methods accept a context. Use `operations.Filter` from
`pkg/api/operations` for ListRuns and a run UUID, after generation and
page size for GetRun. The CLI commands below use the same client.

If `manifestMismatch` is true, the stored version differs from the current
catalog approval, even if its artifact digest is unchanged. The API reports
registration, verification and active revision for the exact approved
manifest. Restore the approval or register a new immutable version ID.

Use the returned generation or refresh status before the next command.
Run command acknowledgements identify the generation acted on. The next
lease advances the generation. A 409 means the generation, transition or
readiness check failed. Inspect status before deciding whether to act again.
400 indicates an invalid request, 401 an invalid identity, 404 a missing or
unauthorized resource, and 503 an unavailable dependency. After a timeout
or lost acknowledgement read back state before taking any further action.

For Atom-managed triggers compare `upstream.desiredRevision` with
`upstream.activeRevision`. An upstream hold can precede the first registry
row. An active revision of zero means no usable upstream publication.
Inspect `registry.lifecycle` separately. A locally paused trigger stays
paused through activation or synchronization. Manual registration and
activation cannot override source ownership. Resume explicitly after the
source is healthy. A pause can still be requested during a source outage.
Pausing fences new work and sends, while in-flight external operations may
already have committed.

## Investigate one failed delivery

The example uses synthetic IDs and a local private listener. Replace the
time range and identifiers with the values from the incident.

```sh
operator() {
  propeller-cli --manager-url http://127.0.0.1:7070 execution \
    --token-file "$HOME/.config/propeller/operator.token" "$@"
}
operator status rule-42
operator version rule-42 threshold-v3
operator runs --trigger rule-42 --status failed --limit 20 \
  --from 2026-12-24T00:00:00Z --until 2026-12-25T00:00:00Z
run=5b43ef15-bd33-443b-b24e-d8685615c059
operator run "$run"
operator metrics
```

1. Record the receipt, event, run, trace and action IDs, pinned revision
   and digest. Suppose attempt 1 computed successfully and attempt 2
   reports `denied` at `apply`. Check the original actor, execution
   principal and dedicated writer grants with the application owner.
   For repeated failures use `operator pause rule-42 3` if the trigger
   generation is 3. Inspect source synchronization and status again.
2. After correcting the grant, explicitly resume using the **current**
   trigger generation, for example `operator resume rule-42 4`. Verify
   that the action failed before send. If the run is still failed at
   generation 2, issue `operator retry "$run" 2` once. A competing
   click conflicts. Retry keeps the run, original identities, arguments,
   revision, digest, completed computation and action key. A new trigger
   revision will not repair the pinned inputs.
3. Inspect `operator run "$run" --after 2`. Check for a new apply attempt
   and a confirmed action with the original key. For `uncertain` or
   `delivery_unknown`, reconcile by that key with the destination.
   Never retry a possible send. Only independent evidence of non-acceptance
   can reopen it as a failed action eligible for explicit retry.
4. For pending work that should stop, run `operator cancel "$run" 2`
   with the actual generation. Cancellation fences future dispatch and
   late replies. It cannot recall a send. A sending action conflicts.
   The warning `canceled_interrupt_unconfirmed` means the durable fence
   committed but worker interruption could not be confirmed.

Use `operator register snapshot.json 0` and `operator activate rule-42 1 7`
for a new manually managed trigger with revision 7 and saved generation 1.
To roll back, use the current generation and a previously verified revision.

### Paging and evidence

`GET /runs` filters by `trigger`, `status`, inclusive `from` and exclusive
`until` (RFC3339 creation times). States are queued, running, applying,
retryable, failed, succeeded, canceled and uncertain. Results sort by
creation time then UUID, both descending. The page size is 1–63, default 25.
Pass `next` as `cursor` (CLI `--cursor`) with the same filters and identity.
Even an empty page can continue because only 64 candidates are inspected.
Tokens are opaque and local to one Manager process. Use the same instance
or restart the query after failover. Pages are live, so a status change can
affect subsequent pages. Detail returns attempts in ascending generation
order with the same limits. If the run keeps changing while reading the
attempts, refresh the detail page on a 409 response. Pass `nextAfter` as
`after` (CLI `--after`).

An attempt marked `held` stopped before transmission. Its `dispatchedAt`
timestamp, if present, records when Manager reserved the work. After the
hold clears, Manager can claim a new generation with the same action key.
An uncertain delivery still requires reconciliation.

Read models omit arguments, results, credentials, principals, worker names,
templates, recipients and output references. Canonical UUIDs and W3C trace
IDs are preserved. Other source IDs are correlated by the first 16 bytes of
SHA-256 in hex. A missing source trace stays absent. Search the operation
span for `execution.run` and `execution.attempt` events to link those IDs.
Audit entries record the operation, outcome, generation, revision and
fingerprints of actor, tenant and resource. Keep audit and trace storage
private. Never enable raw body, URL query or authorization-header logging.

## Diagnostics

Scrape the private endpoint with a tenant admin credential. Each scrape
uses a dedicated registry, with no per-record labels. All metric names
start with `propeller_execution_`. A missing optional sample is unknown or
has no population. Live observations include a separate `_known` gauge.

| Suffix | Meaning and first check |
| --- | --- |
| activation_lag_revisions, upstream_lag_revisions | Largest absolute desired to active revision gap. Check readiness, approvals, source holds and lease expiry. |
| oldest_unprocessed_event_seconds, backlog | Age by source event time and count of due unleased work on active eligible triggers. Check source clock skew and capacity. Delayed retries, pauses and uncertain sends are excluded. |
| retention_headroom_seconds | Seconds until earliest settled receipt group becomes eligible for purge. Negative means eligible already. Check replay windows before cleanup. |
| stream_retention_headroom | Next unread offset minus broker retention floor. Investigate a shrinking margin. Leave unknown when the broker has no floor observation. |
| ready_workers, responding_workers | Runner-observed ready count and distinct workers with successful computations in the last five minutes. Recent activity alone cannot establish readiness. |
| run_latency_seconds | Mean creation-to-finish time for retained terminal runs, including delays and retries. |
| timeouts | Retained attempts closed on lease expiry or an authenticated worker deadline or host timeout. Worker timeouts are retryable and appear as `worker_timeout`. Older `unavailable` outcomes cannot distinguish deadlines. |
| duplicates_suppressed_total | Replays suppressed by the reporting live source since startup. Check reconnects and acknowledgement failures. |
| denied_actions, uncertain_deliveries | Retained denied apply attempts and currently uncertain actions. Review grants or reconcile with the destination. |
| overdue_schedules | Unblocked schedules for the active revision past their intended instant, including retry backoff and temporary Atom source holds. Disabled and superseded bindings advance as gaps. |
| source_held_overdue_schedules | Subset of overdue schedules waiting for an Atom source lease. Check source connectivity and permissions. Held runs stay out of the dispatch backlog. |
| blocked_schedules | Quarantined schedules requiring intervention. |

Retention can reduce all historical gauges. Prefix matching a metric name
does not grant access to any run. Validate the incident path against an
isolated PostgreSQL test database with `PROPELLER_EXECUTION_TEST_DSN` set
and `go test -race -count=1 ./manager/api ./pkg/sdk ./cli`. The tests use
temporary schemas, simulated Atom and worker boundaries, and no real sends.
