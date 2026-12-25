# Provision Propeller with Atom V2

This project defines the control channel for a standalone deployment. Atom
authenticates the operator and the service accounts. FluxMQ calls Atom over
mutual TLS for MQTT login and topic authorization. PostgreSQL is required for
the broker topic model at the pinned Atom revision. SQLite migrations support
local policy tests. Use Proton 2.0.0-rc.1 from the pinned Atom commit
below for the initial migration `0001_propeller` in both dialects. The standalone project omits Atom's
optional file service. Compose sets `ATOM_APP_WITHOUT=files` to match.

## Fresh deployment

Use a clean checkout and a separate Docker host for rehearsal. The sample
stack uses fixed container names, network, subnet and ports. A different
Compose project name alone cannot isolate it. Run commands from the repository
root on Linux with Docker Compose v2, Go, Git, OpenSSL and Make.

```bash
export PROPELLER_UID="$(id -u)" PROPELLER_GID="$(id -g)"
bash tools/ci/build-atom-v2.sh
make cli
# For a new deployment only. Keep these values in your secret store across restarts.
export ATOM_ADMIN_SECRET="$(openssl rand -hex 24)"
export ATOM_DB_PASS="$(openssl rand -hex 24)"
export ATOM_KEY_ENCRYPTION_KEY="$(openssl rand -base64 32)"
make start-base
curl --retry 60 --retry-delay 2 --retry-all-errors -fsS http://localhost:8080/health/ready
export PROPELLER_ATOM_IDENTIFIER=admin
export PROPELLER_ATOM_SECRET="$ATOM_ADMIN_SECRET"
./build/cli provision -f docker/config.toml --without-proxy
./build/cli provision add-proxy -f docker/config.toml
./build/cli provision add-proplets --total 2 -f docker/config.toml
unset PROPELLER_ATOM_IDENTIFIER PROPELLER_ATOM_SECRET
make start-propeller
curl -fsS http://localhost:7070/proplets
```

The build helper uses Atom commit
`73bb216c7b9cd93fccf0061a707259a4ac99039c` and its upstream release
Dockerfile. It reuses an existing local image. Set `ATOM_IMAGE` to use a
compatible preloaded build. Atom V1 or a floating image may reject the
project. The V2 console is part of Atom at `/console/`.

The first start on an empty database creates the operator named `admin` with
the supplied `ADMIN_SECRET` (Compose passes `ATOM_ADMIN_SECRET`). No signup
is required. The tracked settings in [docker/.env](../.env) are public local
demo defaults. On an existing database use the current operator password.
Changing the bootstrap variable does not reset it. For Kubernetes use the
operator credential configured on that Atom instance and point `--atom-url`
at its private HTTPS endpoint or a local port forward. An ordinary signed-up
user lacks provisioning authority. Omitting both operator variables opens a
masked password prompt. Never place the password on the command line.

The normal initial command includes a Proxy and one Proplet. Optional initial
variables are `PROPELLER_TENANT_NAME`, `PROPELLER_MANAGER_ENTITY_NAME`,
`PROPELLER_PROXY_ENTITY_NAME`, `PROPELLER_CHANNEL_NAME` and
`PROPELLER_PROPLET_COUNT`. Use `--tenant-id UUID` to select an existing
tenant explicitly. Names alone never adopt an account or tenant.

## Files and access

The operator inventory `docker/config.toml` (0600) records the deployment,
tenant and channel UUIDs, account and credential IDs, and pending operations.
Keep a backup with the database. Each file in `docker/config.toml.d/` (0700)
contains exactly one MQTT identity (0600). See [the sample](../config.example.toml).
The runtime's historical `api_key` field holds an MQTT shared key. The only
Atom HTTP bearer token here is the operator session held in CLI memory. Never
give the broker an Atom API token or use the broker file for application API
access. Keep secrets out of build contexts, logs and support bundles.

| Slot | File | Bind read-only inside the container |
| --- | --- | --- |
| Manager | manager.toml | /config.toml |
| Proxy | proxy.toml | /config.toml |
| Proplet 1 | proplet-1.toml | /home/proplet/config.toml |
| Proplet 2 | proplet-2.toml | /home/proplet/config.toml on the second worker |

The Compose example launches the first worker. Adding a slot issues its file.
To run the second worker on the same isolated Docker host with the default
ports and paths, reuse the first worker's image and mount only the second file.

```bash
docker run -d --name propeller-proplet-2 --network propeller-base-net \
  --user "$(id -u):$(id -g)" -e PROPLET_MQTT_ADDRESS=tcp://nginx:1883 \
  -e PROPLET_CONFIG_FILE=/home/proplet/config.toml -e PROPLET_CONFIG_SECTION=proplet \
  --mount "type=bind,src=$PWD/docker/config.toml.d/proplet-2.toml,dst=/home/proplet/config.toml,readonly" \
  "$(docker inspect --format '{{.Config.Image}}' propeller-proplet)"
curl -fsS http://localhost:7070/proplets
```

On another host, deliver just that file to the worker's UID as `config.toml`,
keep `PROPLET_CONFIG_SECTION=proplet` and configure its reachable TLS broker.
For Kubernetes use one Secret per component, a read-only mount and matching
ownership. Never mount the inventory, whole directory or another worker's
file. To change Compose's source directory set `PROPELLER_CONFIG_DIR` to the
absolute path of the inventory with `.d` appended.

The broker maps `m/{tenant}/c/{resource}/{subtopic}` to
`PropellerChannel`. The two identifiers are the tenant UUID and actual
`appCreate` record UUID. The CLI makes each service a tenant member with
only the `propeller` role, adds it to the record's `participants` set
and verifies both `authzCheck`
decisions. A valid shared key alone grants no topic access. Each participant
can send and receive on this one control channel. Use a separate broker for
application data and keep the Manager API private. This policy does not
separate command and reply subtopics within the control channel.

The optional nginx-x509 configuration needs the nginx stream njs module.
For MQTT 3.1.1 over TLS use `make -C docker/ssl client_cert CLIENT_ENTITY_ID=<uuid>`
with the **public entity UUID** as the certificate CN and MQTT username.
FluxMQ validates the MQTT password independently. Give each account its own
certificate and private key, and set `CRT_FILE_NAME` for each. Use a separate
client CA from the broker callout CA outside the isolated demo.

For HTTP and WebSocket broker access the optional listener requires a
verified certificate with an entity UUID in the CN. The client must also
supply its own broker credentials. Only the MQTT 3.1.1 listener compares
the certificate identity with the MQTT username.

## Rotate, revoke and resume

Authenticate as the operator again, then target one slot.

```bash
./build/cli provision rotate proplet-1 -f docker/config.toml
docker compose -f docker/compose.propeller.yaml --env-file docker/.env up -d --force-recreate --no-deps proplet
# After stopping the second worker and disconnecting its broker session
./build/cli provision revoke proplet-2 -f docker/config.toml
```

Rotation installs the new file atomically then revokes the previous credential.
Recreate the affected container because a bind mount can keep the old inode.
The standalone Manager keeps its default Badger and SQLite paths on the
project's named `propeller-manager-v2-data` volume. Preserve this volume on
recreation. For custom paths, mount persistent storage before running the
Manager. Back up any earlier container-only store before replacing it.
The CI overlay mounts a separate `propeller-manager-ci-data` volume for
its own inventory and keeps it across Manager restarts. Both the test helper
and the CI containers use `docker/.propeller-ci.toml` and its private files.
CI pins Badger under `/tmp/badger`, ignoring standalone store settings
and `PROPELLER_CONFIG_DIR`. Run the stack only in an isolated environment
with its own Atom database, bootstrap settings and unused container names.

Verification and rotation check both publish and subscribe permissions.
If either permission has changed, inspect the channel assignment and policy
in Atom. The CLI leaves removed grants alone. Restore access explicitly if
intended, or retire the slot with `revoke`. You can revoke a rotation in
progress without restoring access. Let outstanding requests settle first.
The CLI removes the channel assignment and retires the recorded key plus
any single replacement matching the journaled fingerprint. Unrelated or
ambiguous keys require operator reconciliation before revocation completes.
You can retire a disabled or suspended service without reactivating it.
If Atom refuses to reveal a replacement key after an interrupted rotation,
inspect and revoke the remaining key in Atom, then repeat `revoke`.
Retirement verifies the identity, removal of the assignment, denial of both
broker operations and absence of active shared keys.
Revocation removes the credential, channel assignment and runtime file.
Terminate existing connections and clear persistent sessions at the broker
before relying on a cutoff. The authentication check happens on CONNECT.
Revoked slots stay retired, including on ordinary reruns. Allocate another
worker number with `add-proplets --total N`, counting retired slots too.

If interrupted, rerun `provision` with the **same inventory, endpoint and
database**. The CLI locks the directory, journals IDs before mutations and
looks up the channel by its tenant and unique deployment ID. It checks for
existing membership. Before asking Atom to store a random MQTT key, the CLI
saves only its SHA-256 fingerprint in the inventory. After a lost reply it
compares the key returned by `revealSharedKey` with that fingerprint. It
checks the active key set after issue and again after rotation or revocation.
A replacement from a different request cannot complete this rotation.

If issuance is unconfirmed, wait for the outstanding request to finish and
rerun `provision`. Atom assigns a new ID on every create. The CLI will not
issue a second key automatically. Only after verifying in Atom that the
previous request ended without creating a key, run
`./build/cli provision --retry-issuance proplet-1 -f docker/config.toml`,
substituting the affected slot. That flag targets only the named slot.
Plain `provision` resumes all incomplete slots first. Run it again after
completion to verify every ready slot or restore a lost file. On an incomplete
initial enrollment the CLI attempts to remove channel access and the local
file. If cleanup fails, check the assignment in Atom before proceeding.
Use a single credential administrator per deployment. Atom grants access
by entity, so every key on that entity shares the same rights.

On HTTP 429 the CLI waits for Atom's numeric `Retry-After` for reads
(up to 60 seconds, twice per request). Mutations are never replayed
automatically on error. Wait for the rate window to reset before resuming.
For an ambiguous create follow the recovery steps above.

Dedicated service accounts must have no unrelated credentials. Investigate
any unexpected key before removing it through Atom. Revocation removes the
channel assignment and local file but stays pending if another active key
remains. After reconciling the dedicated account, repeat the command. Changed
identities and missing committed records also require operator inspection.
Repeating a completed `rotate` starts a new rotation. Repeating
`add-proxy`, `add-proplets --total N` or `revoke` is safe. If the inventory
is missing, restore the matching backup before resuming. Do not delete it
to bypass an error. A legacy combined TOML file is rejected.

## Verify

With TinyGo and jq installed, build the addition fixture and check for a
result of 30 and a nonempty worker ID. Wait until the worker is alive in
`/proplets`. Repeat the final GET until the task completes.

```bash
make addition
base=http://localhost:7070/tasks
id=$(curl -fsS "$base" -H 'Content-Type: application/json' -d '{"name":"add","inputs":[10,20]}' | jq -er .id)
curl -fsS -X PUT "$base/$id/upload" -F file=@build/addition.wasm >/dev/null
curl -fsS -X POST "$base/$id/start"
curl -fsS "$base/$id" | jq '{state,proplet_id,results}'
```

For a disposable authentication test use the pinned Atom V2 binary, FluxMQ
v1.0.0 binary, PostgreSQL server tools, Python 3.11+ (or 3.10 with tomli)
and the built CLI. Run as an unprivileged user. The test generates its own
CA, database, credentials and loopback ports. It checks MQTT 5 SUBACK and
PUBACK, denied access for an unassigned member, recovery after lost replies,
and successful and failed reconnects after key changes.

```bash
proton check docker/atom
proton migrate docker/atom --check
proton migrate docker/atom --dialect sqlite --check
proton test docker/atom --sql
go test ./pkg/atomsdk ./cli ./cmd/cli
node --test docker/ssl/authorization.test.mjs
ATOM_BIN=/path/to/atom FLUXMQ_BIN=/path/to/fluxmq PG_BIN="$(pg_config --bindir)" python3 tools/ci/test-atom-v2.py
```

## Host-owned app

Include only `schema/propeller.cedarschema` and `schema/propeller.cedar` in
the host project. Use its tenant type and add a dedicated `propeller: Role`
to it. Give this role no inherited access to application data. Preserve the channel model,
`tenant`, `deployment`, `name` and `participants` fields, and the service
membership check. Merge existing publish and subscribe declarations with
the new targets. Review broad host permits and grants for unintended access.
The provisioning operator needs tenant access, service account creation and
listing, `manage_members`, `manage_credentials`, `check_access` and channel
CRUD. Keep that authority off broker accounts. Use the existing tenant UUID.

Generate the next migration with the host's Proton CLI, review it and port the
access fixtures to the host suite. Run both assigned and denied checks. Keep
the host's platform policies, bootstrap, features and migration history.
Never apply the standalone initial migration to an existing host schema.
Atom has one configured broker topic model. Where application traffic already
uses it, isolate Propeller on a separate control broker and Atom deployment
or integrate both into a single reviewed host model before enabling traffic.

## Upgrade and rollback

1. Back up V1 database, volumes, credentials and configuration. Keep the
   existing deployment running. Rehearse on another host with synthetic data,
   fresh V2 volumes, a new inventory and independent keys.
2. Build and start V2 Atom with the matching project and PostgreSQL, then
   FluxMQ with its gRPC client certificate. Verify readiness and provision.
3. Distribute only the corresponding file per service. Start the Manager,
   Proxy and workers. Verify registration, the real addition task and negative
   broker checks before switching clients. Stop old writers before cutover.
4. On failure stop the new writers, switch clients back to the preserved
   deployment and verify the old worker. Revoke rehearsal credentials when
   done. No in-place conversion of old data or permissions is performed.
