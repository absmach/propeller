# Proplet

A Rust worker that executes WebAssembly workloads and communicates with a central Manager via MQTT.

For full documentation, see [propeller.absmach.eu/docs/proplet](https://propeller.absmach.eu/docs/proplet).

## Runtimes

- **Wasmtime** — in-process WebAssembly execution (default)
- **Host runtime** — delegates to an external binary via subprocess
- **TEE runtime** — decrypts and runs encrypted WASM inside a Trusted Execution Environment

## Reviewed event execution

Only the in-process Wasmtime runtime supports `Runtime::triggered()`. This is a
separate API for reviewed components. Regular start, precompile and invoke
commands keep their existing behavior. There is no fallback to them from this
path. The authenticated dispatch adapter owns routing, assignment, lease and
worker pool checks. It must obtain the approved deployment independently of
event data and bound the envelope before deserializing it.

1. Deserialize `runtime::triggered::Deployment` with `tenant`, `taskId` and
   `function` from the [reviewed contract](../pkg/execution/README.md).
   Call `load(&deployment, bytes).await` with the exact binary component.
   The worker verifies the SHA-256 digest, literal top-level export, ordered
   parameter names and scalar types, single result, imports and limits. It
   instantiates once under those limits without invoking the function.
   The interface version is a reviewed label bound to the digest. A bare WIT
   function like `evaluate` carries no independent version to discover.
2. Advertise readiness only after load succeeds. `ready(&deployment)` checks
   the full cached binding. `unload(&deployment)` removes that exact binding
   immediately. Running calls keep the image charged against both tenant
   and worker limits until the last reference drops.
   A different profile for a loaded tenant/task pair fails closed. On cache
   loss, recover the pinned version and repeat the check before dispatch.
3. Call `invoke(&deployment, attempt_id, remaining_budget, arguments).await`
   with the ordered JSON array of `execution.Argument` objects. Each element
   must have a string `name`, a string `type` and a scalar `value`. The byte
   limit includes names, types and JSON syntax. Each invocation gets a new store,
   including fresh globals and memory, from the same compiled component.
   The return value is a bounded JSON scalar. Supported types are finite
   `f64`, `bool` and NUL-free `string`.
4. A tenant's attempt IDs must be unique while active. Use
   `cancel(&deployment, attempt_id)` for a queued or running attempt.
   Dropping the invocation future also releases the slot. Durable deduplication
   and rejecting stale replies remain the caller's responsibility. Report only
   `ExecutionError::code()` on failures. No arguments, results, credentials
   or Wasmtime errors belong in logs.

The linker starts empty. The only grantable host import is the optional
`sleep-ms: func(ms: u32)` timer, bounded by `hostCallMs`. The reference alarm
grants no imports. WASI, preopens, environment, network, HAL, USB and secret
parameters are unavailable regardless of ordinary Proplet settings. Fuel
yields make guest execution interruptible, including module start functions.
Queue time counts toward the shorter of the remaining lease and `deadlineMs`.
A late wakeup cannot extend a host call or publish expired readiness. The
probe must finish within both its profile deadline and the overall load timeout.

| Resource | Worker | Per tenant |
| --- | ---: | ---: |
| Running stores, including readiness probes | 8 | 4 |
| Queued calls | 16 | 8 |
| Queued input bytes | 32 MiB | 16 MiB |
| Reserved store and payload bytes | 512 MiB | 256 MiB |
| Cached deployments | 64 | 16 |
| Live compiled image bytes | 256 MiB | 128 MiB |

The queue charges the full capacity of each input buffer, including unused
space. Each running slot reserves the manifest's linear memory, pointer-sized
table entries, the larger of input capacity and `inputBytes`, two additional
input buffers and eight result buffers for JSON and string conversion.
Growth is charged across all memories and tables in the store.
The instance limit also caps memory and table counts. Overload returns
`busy` once the queue fills. These are admission budgets for this runtime.
Allow separate process headroom for Wasmtime, stacks, compilation and other
Proplet workloads. Binary artifacts are capped at 16 MiB. Load has a 30-second
timeout. Only one compile can run at a time. A synchronous compile that outlives
that timeout retains the compiler permit until it finishes and cannot publish
readiness.

Run `cargo test --locked --release runtime::triggered` from this directory.
The tests assemble binary components in memory and use the repository's
[reference fixture](../tools/ci/evaluate/evaluate.wat) and
[example profile](../pkg/execution/example.json) with the fixture's real digest.

## Build

```bash
# Standard build
cargo build --release
```

## Configure

| Variable                           | Description                                                                                                               | Default                |
| ---------------------------------- | ------------------------------------------------------------------------------------------------------------------------- | ---------------------- |
| `PROPLET_LOG_LEVEL`                | Log level (`debug`, `info`, `warn`, `error`)                                                                              | `info`                 |
| `PROPLET_INSTANCE_ID`              | Unique ID for this instance                                                                                               | Generated UUID         |
| `PROPLET_MQTT_ADDRESS`             | MQTT broker address                                                                                                       | `tcp://localhost:1883` |
| `PROPLET_MQTT_TIMEOUT`             | MQTT operation timeout (seconds)                                                                                          | `30`                   |
| `PROPLET_MQTT_QOS`                 | MQTT Quality of Service level                                                                                             | `2`                    |
| `PROPLET_LIVELINESS_INTERVAL`      | Heartbeat interval in seconds                                                                                             | `10`                   |
| `PROPLET_TENANT_ID`                | Propeller tenant ID                                                                                                       |                        |
| `PROPLET_CHANNEL_ID`               | Propeller channel ID                                                                                                      |                        |
| `PROPLET_ENTITY_ID`                | MQTT entity ID                                                                                                            |                        |
| `PROPLET_API_KEY`                  | MQTT entity key                                                                                                           |                        |
| `PROPLET_EXTERNAL_WASM_RUNTIME`    | Path to external Wasm runtime; uses Wasmtime if unset                                                                     | `""` (empty)           |
| `PROPLET_HAL_ENABLED`              | Expose the ELASTIC TEE HAL to workloads (see HAL section)                                                                 | `true`                 |
| `PROPLET_TEE_ENABLED`              | Force the TEE runtime on/off, overriding auto-detection                                                                   | (unset)                |
| `PROPLET_KBS_URI`                  | Key Broker Service URL (required for encrypted workloads)                                                                 |                        |
| `PROPLET_AA_CONFIG_PATH`           | Path to the Attestation Agent config file (`.toml`/`.json`)                                                               |                        |
| `PROPLET_LAYER_STORE_PATH`         | OCI layer cache path                                                                                                      | `/tmp/proplet/layers`  |
| `PROPLET_CHUNK_WAIT_TIMEOUT`       | Timeout waiting for artifact chunks (seconds)                                                                             | `60`                   |
| `PROPLET_ARTIFACT_CACHE_ENABLED`   | Cache fetched Wasm artifacts in memory; each start first checks that the copy is current (registry digest or HTTP `ETag`) | `true`                 |
| `PROPLET_ARTIFACT_CACHE_MAX_BYTES` | Maximum in-memory artifact cache size in bytes                                                                            | `33554432` (32 MiB)    |
| `PROPLET_ARTIFACT_CACHE_TTL`       | Seconds an unused artifact or compiled module stays cached (`0` = no expiry); expired entries are freed within a minute                     | `300`                  |
| `PROPLET_MODULE_CACHE_MAX_BYTES` | Maximum size of compiled modules kept for reuse, in bytes (`0` = disabled). Applies to the in-process Wasmtime runtime | `33554432` (32 MiB) |

## Run without TEE

### Embedded Wasmtime runtime (default)

```bash
export PROPLET_TENANT_ID="your_tenant_id"
export PROPLET_CHANNEL_ID="your_channel_id"
export PROPLET_ENTITY_ID="your_entity_id"
export PROPLET_API_KEY="your_api_key"
./target/release/proplet
```

### External host runtime

```bash
export PROPLET_TENANT_ID="your_tenant_id"
export PROPLET_CHANNEL_ID="your_channel_id"
export PROPLET_ENTITY_ID="your_entity_id"
export PROPLET_API_KEY="your_api_key"
export PROPLET_EXTERNAL_WASM_RUNTIME="/usr/bin/wasmtime"
./target/release/proplet
```

CLI arguments and inputs are passed through the task definition:

```json
{
  "name": "add",
  "cli_args": ["--invoke", "add"],
  "inputs": [10, 20]
}
```

## Hardware Abstraction Layer (HAL)

The embedded Wasmtime runtime exposes the [ELASTIC TEE HAL](https://github.com/elasticproject-eu/wasmhal)
(platform, attestation, crypto, clock, random) to workloads. Enabled by
default; disable with `PROPLET_HAL_ENABLED=false`.

**HAL is available to P2 components only** (`wasm32-wasip2`, component model).
Typed WIT bindings are generated from `wit/hal/hal.wit`
(package `elastic:hal@0.1.0`) and wired in `src/hal_component.rs`: guests
`import` the HAL interfaces and the host provides them on the component linker.
See the `hal-test` and `attestation-test` examples (and the standalone
`hal-runner` for running HAL components outside proplet).

The HAL bridges to the `elastic_tee_hal` providers, returning real values on
TEE hardware (AMD SEV / Intel TDX) and safe defaults elsewhere. v1 covers the
provider-backed interfaces (`platform`, `attestation`, `crypto`, `clock`,
`random`); the stub-only interfaces (`sockets`, `gpu`, `resources`, `events`,
`communication`, `storage`) and the async HTTP-proxy path are not yet wired.

On Azure AMD CVMs the paravisor exposes no `/dev/sev*` or TSM configfs, so both
detection and attestation go through the guest vTPM: the platform provider
reports `AmdSev` and `attestation` returns the HCL report, a TPM quote bound to
the caller's report data, and the VCEK certificate from IMDS. This requires a
`elastic-tee-hal` revision with that support — older revs report no TEE and
return placeholder measurements. Reading the vTPM needs root or the `tss` group.

## Run inside a TEE

Proplet auto-detects TEE hardware by checking device files at startup:

- **Intel TDX** — `/dev/tdx_guest`
- **AMD SEV/SNP** — `/dev/sev`
- **Intel SGX** — `/dev/sgx_enclave`

No flag is needed. When a TEE is found, proplet logs:

```bash
INFO TEE detected automatically: TDX (method: device_file, details: "/dev/tdx_guest exists")
```

When no TEE is found, it runs in standard mode:

```bash
INFO No TEE detected, running in standard mode
```

### Start proplet in TEE mode

```bash
export PROPLET_TENANT_ID="your_tenant_id"
export PROPLET_CHANNEL_ID="your_channel_id"
export PROPLET_ENTITY_ID="your_entity_id"
export PROPLET_API_KEY="your_api_key"
export PROPLET_MQTT_ADDRESS="your_mqtt_address"
export PROPLET_KBS_URI="http://10.0.2.2:8082"
export PROPLET_AA_CONFIG_PATH="/etc/default/proplet.toml"
./target/release/proplet
```

`PROPLET_AA_CONFIG_PATH` points to the Attestation Agent config:

```toml
[token_configs]
[token_configs.coco_kbs]
url = "http://10.0.2.2:8082"
```

### Encrypted task definition

```json
{
  "name": "add",
  "image_url": "docker.io/rodneydav/tee-wasm-addition:encrypted",
  "encrypted": true,
  "kbs_resource_path": "default/key/propeller-addition",
  "cli_args": ["--invoke", "add"],
  "inputs": [10, 20]
}
```

Do not include a `file` field for encrypted workloads.

For full TEE setup (KBS, image encryption, CVM provisioning), see the [Encrypted workloads guide](https://propeller.absmach.eu/docs/tee).
