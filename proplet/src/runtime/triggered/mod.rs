//! Opt-in reviewed execution. Only an authenticated adapter may supply the tenant,
//! worker placement, approved deployment, attempt identity and remaining lease.

mod admission;
pub mod profile;
mod sandbox;
#[cfg(test)]
mod tests;

use admission::Admission;
pub use profile::{Deployment, FunctionVersion, Limits};
use sandbox::Budget;
use std::sync::{Arc, Mutex, Weak};
use std::time::Duration;
use tokio::sync::Semaphore;
use tokio::time::{Instant, sleep_until, timeout_at};
use wasmtime::Engine;
use wasmtime::component::InstancePre;

use ExecutionError::*;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ExecutionError {
    Unsupported,
    InvalidProfile,
    InvalidComponent,
    DigestMismatch,
    SignatureMismatch,
    Denied,
    MissingCode,
    DeploymentMismatch,
    Duplicate,
    Busy,
    InvalidInput,
    InvalidResult,
    InputLimit,
    ResultLimit,
    MemoryLimit,
    TableLimit,
    ResourceLimit,
    Deadline,
    HostTimeout,
    Trap,
    Cancelled,
}

impl ExecutionError {
    pub fn code(self) -> &'static str {
        match self {
            Unsupported => "unsupported",
            InvalidProfile => "invalid_profile",
            InvalidComponent => "invalid_component",
            DigestMismatch => "digest_mismatch",
            SignatureMismatch => "signature_mismatch",
            Denied => "denied",
            MissingCode => "missing_code",
            DeploymentMismatch => "deployment_mismatch",
            Duplicate => "duplicate",
            Busy => "busy",
            InvalidInput => "invalid_input",
            InvalidResult => "invalid_result",
            InputLimit => "input_limit",
            ResultLimit => "result_limit",
            MemoryLimit => "memory_limit",
            TableLimit => "table_limit",
            ResourceLimit => "resource_limit",
            Deadline => "deadline",
            HostTimeout => "host_timeout",
            Trap => "trap",
            Cancelled => "cancelled",
        }
    }
}

impl std::fmt::Display for ExecutionError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(self.code())
    }
}
impl std::error::Error for ExecutionError {}

struct Loaded {
    deployment: Deployment,
    pre: InstancePre<Budget>,
}

impl Loaded {
    fn size(&self) -> usize {
        let range = self.pre.component().image_range();
        range.end as usize - range.start as usize
    }
}

struct Cache {
    ready: Vec<Arc<Loaded>>,
    // Unload removes the binding immediately. Keep charging an image until
    // the last invocation drops its strong reference, including on cancellation.
    images: Vec<Weak<Loaded>>,
    worker_bytes: usize,
    tenant_bytes: usize,
}

impl Cache {
    fn publish(&mut self, entry: Loaded, deadline: Instant) -> Result<(), ExecutionError> {
        self.images.retain(|image| image.strong_count() > 0);
        let mut worker = entry.size();
        let mut tenant = worker;
        for image in self.images.iter().filter_map(Weak::upgrade) {
            worker += image.size();
            if image.deployment.tenant == entry.deployment.tenant {
                tenant += image.size();
            }
        }
        let bindings = self
            .ready
            .iter()
            .filter(|e| e.deployment.tenant == entry.deployment.tenant);
        // Check under the cache lock. The timer may have expired while the
        // probe was completing or while publication waited for the lock.
        check_deadline(deadline)?;
        if self.ready.len() >= 64
            || bindings.count() >= 16
            || worker > self.worker_bytes
            || tenant > self.tenant_bytes
        {
            return Err(Busy);
        }
        let entry = Arc::new(entry);
        self.images.push(Arc::downgrade(&entry));
        self.ready.push(entry);
        Ok(())
    }
}

fn check_deadline(deadline: Instant) -> Result<(), ExecutionError> {
    if Instant::now() >= deadline {
        return Err(Deadline);
    }
    Ok(())
}

pub struct TriggeredRuntime {
    engine: Engine,
    compiler: Arc<Semaphore>,
    cache: Mutex<Cache>,
    admission: Admission,
}

impl TriggeredRuntime {
    pub(super) fn new() -> Result<Self, ExecutionError> {
        Ok(Self {
            engine: sandbox::engine()?,
            compiler: Arc::new(Semaphore::new(1)),
            cache: Mutex::new(Cache {
                ready: Vec::new(),
                images: Vec::new(),
                worker_bytes: 256 << 20,
                tenant_bytes: 128 << 20,
            }),
            admission: Admission::default(),
        })
    }

    /// Only matching, successfully probed code can be addressed. A task cannot
    /// silently change versions, pool, interface label, capability list or limits.
    fn lookup(&self, d: &Deployment) -> Result<Arc<Loaded>, ExecutionError> {
        let cache = self.cache.lock().unwrap();
        let entry = cache
            .ready
            .iter()
            .find(|entry| {
                entry.deployment.tenant == d.tenant && entry.deployment.task_id == d.task_id
            })
            .ok_or(MissingCode)?;
        if entry.deployment != *d {
            return Err(DeploymentMismatch);
        }
        Ok(Arc::clone(entry))
    }

    pub fn ready(&self, d: &Deployment) -> Result<(), ExecutionError> {
        d.validate()?;
        self.lookup(d).map(|_| ())
    }

    pub fn unload(&self, d: &Deployment) -> bool {
        let mut cache = self.cache.lock().unwrap();
        let Some(index) = cache.ready.iter().position(|entry| entry.deployment == *d) else {
            return false;
        };
        cache.ready.swap_remove(index);
        true
    }

    /// Verify every supplied artifact, including repeat loads. Do not publish
    /// readiness until a bounded instantiation under the final policy succeeds.
    pub async fn load(&self, d: &Deployment, bytes: Vec<u8>) -> Result<(), ExecutionError> {
        let deadline = Instant::now() + Duration::from_secs(30);
        timeout_at(deadline, self.prepare(d, bytes, deadline))
            .await
            .unwrap_or(Err(Deadline))
            .inspect_err(|err| tracing::warn!(code = err.code(), "triggered load failed"))
    }

    async fn prepare(
        &self,
        d: &Deployment,
        bytes: Vec<u8>,
        load_deadline: Instant,
    ) -> Result<(), ExecutionError> {
        d.validate()?;
        if bytes.len() > 16 << 20 {
            return Err(ResourceLimit);
        }
        // Wasmtime compilation is synchronous. Keep its single permit inside the
        // blocking job so a timed-out caller cannot start unbounded compilers.
        let compiler = self
            .compiler
            .clone()
            .try_acquire_owned()
            .map_err(|_| Busy)?;
        let cached = self.lookup(d).map(|_| ());
        let engine = self.engine.clone();
        let f = d.function.clone();
        let compiled = tokio::task::spawn_blocking(move || {
            sandbox::verify_digest(&f, &bytes)?;
            let pre = match cached {
                Ok(()) => None,
                Err(MissingCode) => Some(sandbox::compile(&engine, &f, &bytes)?),
                Err(e) => return Err(e),
            };
            Ok((pre, compiler))
        })
        .await;
        check_deadline(load_deadline)?;
        let (pre, _compiler) = compiled.map_err(|_| InvalidComponent)??;
        let Some(pre) = pre else {
            // Don't resurrect a binding unloaded while verifying a repeat load.
            let ready = self.lookup(d);
            check_deadline(load_deadline)?;
            return ready.map(|_| ());
        };
        let deadline = load_deadline
            .min(Instant::now() + Duration::from_millis(d.function.limits.deadline_ms));
        let (permit, _cancel) = self.admission.register(d, "", 0)?;
        let result = timeout_at(deadline, async {
            permit.enter().await;
            check_deadline(deadline)?;
            sandbox::execute(&pre, &d.function, None).await
        })
        .await;
        check_deadline(deadline)?;
        result.map_err(|_| Deadline)??;
        let entry = Loaded {
            deployment: d.clone(),
            pre,
        };
        self.cache.lock().unwrap().publish(entry, deadline)
    }

    /// The budget includes queue time. Arguments are the ordered JSON array of
    /// pkg/execution.Argument, the reply is one JSON scalar.
    pub async fn invoke(
        &self,
        d: &Deployment,
        attempt_id: &str,
        budget: Duration,
        arguments: Vec<u8>,
    ) -> Result<Vec<u8>, ExecutionError> {
        self.run(d, attempt_id, budget, arguments)
            .await
            .inspect_err(|err| tracing::warn!(code = err.code(), "triggered invocation failed"))
    }

    async fn run(
        &self,
        d: &Deployment,
        id: &str,
        budget: Duration,
        arguments: Vec<u8>,
    ) -> Result<Vec<u8>, ExecutionError> {
        let start = Instant::now();
        self.ready(d)?;
        let limits = d.function.limits;
        if !profile::identifier(id) {
            return Err(InvalidInput);
        }
        if arguments.len() > limits.input_bytes {
            return Err(InputLimit);
        }
        let deadline = start + budget.min(Duration::from_millis(limits.deadline_ms));
        check_deadline(deadline)?;
        let (permit, mut cancel) = self.admission.register(d, id, arguments.capacity())?;
        let result = tokio::select! {
            biased;
            _ = &mut cancel => return Err(Cancelled),
            _ = sleep_until(deadline) => return Err(Deadline),
            result = async {
                permit.enter().await;
                // A queued call must recheck availability after any cache loss.
                check_deadline(deadline)?;
                let entry = self.lookup(d)?;
                let args = d.function.arguments(&arguments)?;
                check_deadline(deadline)?;
                sandbox::execute(&entry.pre, &d.function, Some(args)).await
            } => result,
        };
        // Account for a signal or deadline during the final synchronous poll.
        cancel.close();
        if cancel.try_recv().is_ok() {
            return Err(Cancelled);
        }
        check_deadline(deadline)?;
        result
    }

    pub fn cancel(&self, d: &Deployment, attempt_id: &str) -> bool {
        self.admission.cancel(d, attempt_id)
    }
}
