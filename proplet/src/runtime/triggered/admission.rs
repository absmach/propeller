//! Reserve the full store budget before instantiation. Count queued inputs separately.
//! All transitions are synchronous, including cleanup when the caller drops a future.

use super::ExecutionError::*;
use super::{Deployment, ExecutionError, Limits};
use std::sync::Mutex;
use tokio::sync::{Notify, oneshot};

#[derive(Clone, Copy)]
struct Capacity {
    running: usize,
    queued: usize,
    bytes: usize,
    queued_bytes: usize,
}

const WORKER: Capacity = Capacity {
    running: 8,
    queued: 16,
    bytes: 512 << 20,
    queued_bytes: 32 << 20,
};
const TENANT: Capacity = Capacity {
    running: 4,
    queued: 8,
    bytes: 256 << 20,
    queued_bytes: 16 << 20,
};

impl Limits {
    fn reservation(&self, input_capacity: usize) -> usize {
        // The caller's Vec can retain more than inputBytes even when the payload
        // fits. Reserve its whole allocation in addition to decoding scratch.
        self.memory_bytes
            .saturating_add(
                self.table_elements * size_of::<usize>()
                    + self.input_bytes * 2
                    + self.result_bytes * 8,
            )
            .saturating_add(input_capacity.max(self.input_bytes))
    }
}

struct Slot {
    deployment: Deployment,
    id: String,
    input_capacity: usize,
    running: bool,
    cancel: Option<oneshot::Sender<()>>,
}

#[derive(Default)]
pub(super) struct Admission {
    slots: Mutex<Vec<Slot>>,
    changed: Notify,
}

pub(super) struct Permit<'a> {
    admission: &'a Admission,
    tenant: &'a str,
    id: &'a str,
}

impl Permit<'_> {
    fn matches(&self, slot: &Slot) -> bool {
        slot.id == self.id && slot.deployment.tenant == self.tenant
    }

    pub async fn enter(&self) {
        loop {
            let changed = self.admission.changed.notified();
            {
                let mut slots = self.admission.slots.lock().unwrap();
                let index = slots.iter().position(|s| self.matches(s)).unwrap();
                if slots[index].running || slots[index].fits(&slots, true) {
                    slots[index].running = true;
                    return;
                }
            }
            changed.await;
        }
    }
}

impl Drop for Permit<'_> {
    fn drop(&mut self) {
        self.admission
            .slots
            .lock()
            .unwrap()
            .retain(|s| !self.matches(s));
        self.admission.changed.notify_waiters();
    }
}

impl Slot {
    fn fits(&self, slots: &[Slot], running: bool) -> bool {
        let mut worker = WORKER;
        let mut tenant = TENANT;
        for slot in slots.iter().filter(|s| s.running == running).chain([self]) {
            let cost = if running {
                slot.deployment
                    .function
                    .limits
                    .reservation(slot.input_capacity)
            } else {
                slot.input_capacity
            };
            if !worker.take(running, cost)
                || (slot.deployment.tenant == self.deployment.tenant && !tenant.take(running, cost))
            {
                return false;
            }
        }
        true
    }
}

impl Capacity {
    fn take(&mut self, running: bool, cost: usize) -> bool {
        let (count, bytes) = if running {
            (&mut self.running, &mut self.bytes)
        } else {
            (&mut self.queued, &mut self.queued_bytes)
        };
        if *count == 0 || *bytes < cost {
            return false;
        }
        *count -= 1;
        *bytes -= cost;
        true
    }
}

impl Admission {
    // Empty ID is reserved for the serial readiness probe.
    pub fn register<'a>(
        &'a self,
        deployment: &'a Deployment,
        id: &'a str,
        input_capacity: usize,
    ) -> Result<(Permit<'a>, oneshot::Receiver<()>), ExecutionError> {
        if deployment.function.limits.reservation(input_capacity) > TENANT.bytes {
            return Err(MemoryLimit);
        }
        let mut slots = self.slots.lock().unwrap();
        if slots
            .iter()
            .any(|s| s.id == id && s.deployment.tenant == deployment.tenant)
        {
            return Err(Duplicate);
        }
        let (tx, rx) = oneshot::channel();
        let mut slot = Slot {
            deployment: deployment.clone(),
            id: id.to_owned(),
            input_capacity,
            running: false,
            cancel: Some(tx),
        };
        slot.running = slot.fits(&slots, true);
        if !slot.running && !slot.fits(&slots, false) {
            return Err(Busy);
        }
        slots.push(slot);
        let permit = Permit {
            admission: self,
            tenant: &deployment.tenant,
            id,
        };
        Ok((permit, rx))
    }

    pub fn cancel(&self, deployment: &Deployment, id: &str) -> bool {
        !id.is_empty()
            && self
                .slots
                .lock()
                .unwrap()
                .iter_mut()
                .find(|s| s.id == id && s.deployment == *deployment)
                .and_then(|slot| slot.cancel.take())
                .is_some_and(|tx| tx.send(()).is_ok())
    }

    #[cfg(test)]
    pub fn counts(&self) -> (usize, usize) {
        let slots = self.slots.lock().unwrap();
        let running = slots.iter().filter(|s| s.running).count();
        (running, slots.len() - running)
    }
}
