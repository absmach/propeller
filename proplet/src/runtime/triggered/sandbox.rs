//! Independent engine and linker. Neither the legacy WASI context nor the Proplet's
//! preopens, environment, proxy, network, HAL or USB settings enter this store.

use super::ExecutionError::{self, *};
use super::profile::TIMER;
use super::{FunctionVersion, Limits};
use ring::digest::{SHA256, digest};
use std::time::Duration;
use tokio::time::{Instant, sleep_until};
use wasmtime::component::{Component, InstancePre, Linker, Val, types::ComponentItem};
use wasmtime::{Config, Engine, ResourceLimiter, Store};

pub(super) fn engine() -> Result<Engine, ExecutionError> {
    let mut config = Config::new();
    config
        .consume_fuel(true)
        .wasm_backtrace_max_frames(None)
        .wasm_threads(false) // Shared memories bypass ResourceLimiter.
        .wasm_gc(false)
        .wasm_memory64(false)
        .concurrency_support(false)
        .parallel_compilation(false);
    Engine::new(&config).map_err(|_| Unsupported)
}

pub(super) struct Budget {
    limits: Limits,
    memory: usize,
    elements: usize,
}

// Wasmtime calls these hooks for each individual memory/table, including the
// initial allocation. Charge the deltas to the whole store. Trap on denial so
// guests cannot ignore a failed grow and report a successful result.
impl ResourceLimiter for Budget {
    fn memory_growing(
        &mut self,
        current: usize,
        desired: usize,
        _: Option<usize>,
    ) -> wasmtime::Result<bool> {
        self.memory = self
            .memory
            .checked_sub(desired - current)
            .ok_or_else(|| wasmtime::Error::new(MemoryLimit))?;
        Ok(true)
    }

    fn memory_grow_failed(&mut self, _: wasmtime::Error) -> wasmtime::Result<()> {
        Err(wasmtime::Error::new(MemoryLimit))
    }

    fn table_growing(
        &mut self,
        current: usize,
        desired: usize,
        _: Option<usize>,
    ) -> wasmtime::Result<bool> {
        self.elements = self
            .elements
            .checked_sub(desired - current)
            .ok_or_else(|| wasmtime::Error::new(TableLimit))?;
        Ok(true)
    }

    fn table_grow_failed(&mut self, _: wasmtime::Error) -> wasmtime::Result<()> {
        Err(wasmtime::Error::new(TableLimit))
    }

    fn instances(&self) -> usize {
        self.limits.instances
    }
    fn tables(&self) -> usize {
        self.limits.instances
    }
    fn memories(&self) -> usize {
        self.limits.instances
    }
}

pub(super) fn verify_digest(f: &FunctionVersion, bytes: &[u8]) -> Result<(), ExecutionError> {
    if hex::encode(digest(&SHA256, bytes)) != f.digest[7..] {
        return Err(DigestMismatch);
    }
    Ok(())
}

pub(super) fn compile(
    engine: &Engine,
    f: &FunctionVersion,
    bytes: &[u8],
) -> Result<InstancePre<Budget>, ExecutionError> {
    let component = Component::from_binary(engine, bytes).map_err(|_| InvalidComponent)?;
    let ty = component.component_type();
    let mut linker = Linker::<Budget>::new(engine);
    for (name, _) in ty.imports(engine) {
        if name != TIMER || !f.allowed_imports.iter().any(|s| s == name) {
            return Err(Denied);
        }
        linker
            .root()
            .func_wrap_async(TIMER, |store, (ms,): (u32,)| {
                let start = Instant::now();
                let deadline = start + Duration::from_millis(store.data().limits.host_call_ms);
                let wake = start + Duration::from_millis(ms.into());
                Box::new(async move {
                    // A late poll can find both the requested delay and its cutoff
                    // elapsed. Never let the delay win just because it was polled first.
                    sleep_until(wake.min(deadline)).await;
                    if Instant::now() >= deadline {
                        return Err(wasmtime::Error::new(HostTimeout));
                    }
                    Ok(())
                })
            })
            .map_err(|_| Denied)?;
    }
    // Iterate for literal export equality, avoiding semver-compatible lookup.
    let (_, export) = ty
        .exports(engine)
        .find(|(name, _)| *name == f.export)
        .ok_or(SignatureMismatch)?;
    let ComponentItem::ComponentFunc(func) = export.ty else {
        return Err(SignatureMismatch);
    };
    if func.async_()
        || export
            .implements
            .is_some_and(|name| name != f.interface_version)
        || !func
            .params()
            .eq(f.inputs.iter().map(|p| (p.name.as_str(), p.ty.wit())))
        || !func.results().eq([f.result.wit()])
    {
        return Err(SignatureMismatch);
    }
    linker.instantiate_pre(&component).map_err(|_| Denied)
}

fn classify(err: wasmtime::Error) -> ExecutionError {
    if let Some(err) = err.downcast_ref::<ExecutionError>() {
        return *err;
    }
    // Wasmtime 50 keeps the hostcall-fuel error private. Inspect only its fixed
    // category locally, never propagate a guest-controlled diagnostic.
    if err
        .root_cause()
        .to_string()
        .starts_with("too much data is being copied between the host and the guest")
    {
        return ResultLimit;
    }
    Trap
}

pub(super) async fn execute(
    code: &InstancePre<Budget>,
    f: &FunctionVersion,
    args: Option<Vec<Val>>,
) -> Result<Vec<u8>, ExecutionError> {
    let limits = f.limits;
    let mut store = Store::new(
        code.engine(),
        Budget {
            limits,
            memory: limits.memory_bytes,
            elements: limits.table_elements,
        },
    );
    store.limiter(|budget| budget);
    store.set_max_component_handles(limits.table_elements);
    // Accommodate UTF-16 lifting. The final JSON size is checked separately.
    store.set_hostcall_fuel(limits.result_bytes * 2);
    // Fuel yields make even start functions and infinite loops interruptible by
    // the enclosing deadline/cancellation select, including on one Tokio thread.
    store.set_fuel(u64::MAX).map_err(|_| Unsupported)?;
    store
        .fuel_async_yield_interval(Some(10_000))
        .map_err(|_| Unsupported)?;
    let instance = code.instantiate_async(&mut store).await.map_err(|err| {
        if err.downcast_ref::<wasmtime::Trap>().is_none()
            && err.downcast_ref::<ExecutionError>().is_none()
        {
            ResourceLimit
        } else {
            classify(err)
        }
    })?;
    let func = instance
        .get_func(&mut store, f.export.as_str())
        .ok_or(SignatureMismatch)?;
    let Some(args) = args else {
        // A readiness check instantiates and resolves, but never calls the export.
        return Ok(Vec::new());
    };
    let mut result = [Val::Bool(false)];
    func.call_async(&mut store, &args, &mut result)
        .await
        .map_err(classify)?;
    f.encode(&result[0])
}
