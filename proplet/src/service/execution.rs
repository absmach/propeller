//! Private execution v1. This listener never consumes MQTT discovery, task or
//! application traffic. Each bounded connection carries exactly one exchange.

use crate::runtime::Runtime;
use crate::runtime::triggered::{Deployment, ExecutionError};
use anyhow::{Result, ensure};
use ring::digest::{SHA256, digest};
use rustls::{RootCertStore, ServerConfig, server::WebPkiClientVerifier};
use serde::{Deserialize, Serialize};
use std::collections::HashMap;
use std::env;
use std::fs::File;
use std::io::BufReader;
use std::net::SocketAddr;
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};
use tokio::task::JoinSet;
use tokio::time::timeout;
use tokio_rustls::{TlsAcceptor, server::TlsStream};
use uuid::Uuid;

const VERSION: u32 = 1;
const MAX_HEADER: usize = 128 << 10;
const MAX_BODY: usize = 16 << 20;
const IO_TIMEOUT: Duration = Duration::from_secs(5);
const MAX_CONNECTIONS: usize = 16;

#[derive(Deserialize, Serialize, Clone, PartialEq, Eq)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Attempt {
    run_id: Uuid,
    attempt_id: Uuid,
    generation: i64,
    budget_ms: u64,
    expires_at_ms: u64,
    trace_id: String,
}

#[derive(Deserialize, Serialize, Clone, Copy, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
enum Method {
    Check,
    Load,
    Release,
    Invoke,
    Cancel,
}

#[derive(Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Request {
    version: u32,
    request_id: Uuid,
    method: Method,
    worker_id: String,
    deployment: Deployment,
    #[serde(skip_serializing_if = "Option::is_none")]
    attempt: Option<Attempt>,
}

#[derive(Serialize)]
struct Reply<'a> {
    request: &'a Request,
    status: &'static str,
}

struct Endpoint {
    worker: String,
    tenant: String,
    pool: String,
    runtime: Arc<dyn Runtime>,
    active: Mutex<HashMap<Uuid, Attempt>>,
    // A release cannot acknowledge a missing binding while its cold load
    // is still preparing to publish. Invocations and cancellation stay independent.
    cache_change: tokio::sync::Mutex<()>,
}

pub(super) struct Server {
    address: SocketAddr,
    acceptor: TlsAcceptor,
    manager: [u8; 32],
    endpoint: Endpoint,
}

impl Server {
    pub(super) fn configured(worker: &str, runtime: Arc<dyn Runtime>) -> Result<Option<Self>> {
        let Some(address) = env::var_os("PROPLET_EXECUTION_LISTEN") else {
            return Ok(None);
        };
        let address = address
            .into_string()
            .map_err(|_| anyhow::anyhow!("invalid address"))?
            .parse()?;
        let tenant = env::var("PROPLET_EXECUTION_TENANT")?;
        let pool = env::var("PROPLET_EXECUTION_POOL")?;
        ensure!(!tenant.is_empty() && !pool.is_empty() && !worker.is_empty());
        let mut manager = [0; 32];
        hex::decode_to_slice(env::var("PROPLET_EXECUTION_MANAGER_SHA256")?, &mut manager)?;
        let read = |name| -> Result<_> { Ok(BufReader::new(File::open(env::var(name)?)?)) };
        let mut roots = RootCertStore::empty();
        for cert in rustls_pemfile::certs(&mut read("PROPLET_EXECUTION_CA")?) {
            roots.add(cert?)?;
        }
        let clients = WebPkiClientVerifier::builder(Arc::new(roots)).build()?;
        let certs = rustls_pemfile::certs(&mut read("PROPLET_EXECUTION_CERT")?)
            .collect::<std::io::Result<Vec<_>>>()?;
        let key = rustls_pemfile::private_key(&mut read("PROPLET_EXECUTION_KEY")?)?
            .ok_or_else(|| anyhow::anyhow!("missing control identity"))?;
        let config = ServerConfig::builder_with_protocol_versions(&[&rustls::version::TLS13])
            .with_client_cert_verifier(clients)
            .with_single_cert(certs, key)?;
        Ok(Some(Self {
            address,
            acceptor: TlsAcceptor::from(Arc::new(config)),
            manager,
            endpoint: Endpoint {
                worker: worker.to_owned(),
                tenant,
                pool,
                runtime,
                active: Mutex::default(),
                cache_change: tokio::sync::Mutex::new(()),
            },
        }))
    }

    pub(super) async fn serve(self) -> Result<()> {
        let listener = TcpListener::bind(self.address).await?;
        let server = Arc::new(self);
        let mut tasks = JoinSet::new();
        loop {
            tokio::select! {
                _ = tasks.join_next(), if !tasks.is_empty() => {},
                stream = listener.accept(), if tasks.len() < MAX_CONNECTIONS => {
                    let (stream, _) = stream?;
                    let server = server.clone();
                    tasks.spawn(async move {
                        // Never format protocol, TLS or deserialization errors.
                        if server.handle(stream).await.is_err() {
                            tracing::debug!("execution control connection rejected");
                        }
                    });
                }
            }
        }
    }

    async fn receive(&self, stream: TcpStream) -> Result<(TlsStream<TcpStream>, Request, Vec<u8>)> {
        let mut stream = self.acceptor.accept(stream).await?;
        let peer = stream
            .get_ref()
            .1
            .peer_certificates()
            .and_then(|c| c.first());
        ensure!(peer.is_some_and(|leaf| digest(&SHA256, leaf.as_ref()).as_ref() == self.manager));
        let h = stream.read_u32().await? as usize;
        let n = stream.read_u32().await? as usize;
        ensure!((1..=MAX_HEADER).contains(&h) && n <= MAX_BODY);
        let mut header = vec![0; h];
        stream.read_exact(&mut header).await?;
        let req: Request = serde_json::from_slice(&header)?;
        match req.method {
            Method::Invoke => ensure!(n > 0 && n <= req.deployment.function.limits.input_bytes),
            Method::Load => ensure!(n > 0),
            Method::Check | Method::Release | Method::Cancel => ensure!(n == 0),
        }
        let mut body = vec![0; n];
        stream.read_exact(&mut body).await?;
        Ok((stream, req, body))
    }

    async fn handle(&self, stream: TcpStream) -> Result<()> {
        let (mut stream, request, body) = timeout(IO_TIMEOUT, self.receive(stream)).await??;
        let (status, result) = self
            .endpoint
            .process(&request, body)
            .await
            .unwrap_or_else(|e| (e.code(), Vec::new()));
        let header = serde_json::to_vec(&Reply {
            request: &request,
            status,
        })?;
        ensure!(header.len() <= MAX_HEADER && result.len() <= MAX_BODY);
        timeout(IO_TIMEOUT, async {
            stream.write_u32(header.len() as u32).await?;
            stream.write_u32(result.len() as u32).await?;
            stream.write_all(&header).await?;
            stream.write_all(&result).await?;
            stream.shutdown().await
        })
        .await??;
        Ok(())
    }
}

impl Endpoint {
    async fn process(
        &self,
        req: &Request,
        body: Vec<u8>,
    ) -> Result<(&'static str, Vec<u8>), ExecutionError> {
        use ExecutionError::*;
        let d = &req.deployment;
        if req.version != VERSION {
            return Err(Unsupported);
        }
        if req.worker_id != self.worker || d.tenant != self.tenant || d.function.pool != self.pool {
            return Err(Denied);
        }
        if req.request_id.is_nil()
            || req.attempt.as_ref().is_some_and(|a| {
                a.attempt_id.is_nil()
                    || a.run_id.is_nil()
                    || a.generation <= 0
                    || a.trace_id.len() > 256
                    || a.budget_ms == 0
                    || a.budget_ms > d.function.limits.deadline_ms
            })
        {
            return Err(InvalidInput);
        }
        let runtime = self.runtime.triggered()?;
        let status = match (req.method, &req.attempt) {
            (Method::Check, None) => {
                runtime.ready(d)?;
                "ready"
            }
            (Method::Load, None) => {
                let _change = self.cache_change.try_lock().map_err(|_| Busy)?;
                runtime.load(d, body).await?;
                runtime.ready(d)?;
                "ready"
            }
            (Method::Release, None) => {
                let _change = self.cache_change.try_lock().map_err(|_| Busy)?;
                runtime.ready(d)?;
                if !runtime.unload(d) {
                    return Err(MissingCode);
                }
                "released"
            }
            (Method::Invoke, Some(a)) => {
                let now = SystemTime::now()
                    .duration_since(UNIX_EPOCH)
                    .map_err(|_| Deadline)?;
                let remaining = Duration::from_millis(a.expires_at_ms)
                    .checked_sub(now)
                    .ok_or(Deadline)?;
                let budget = remaining.min(Duration::from_millis(a.budget_ms));
                let _guard = self.track(a)?;
                let result = runtime
                    .invoke(d, &a.attempt_id.to_string(), budget, body)
                    .await?;
                return Ok(("completed", result));
            }
            (Method::Cancel, Some(a)) => {
                let active = self.active.lock().unwrap();
                if active.get(&a.attempt_id) != Some(a)
                    || !runtime.cancel(d, &a.attempt_id.to_string())
                {
                    "not_running"
                } else {
                    "cancelled"
                }
            }
            _ => return Err(InvalidInput),
        };
        Ok((status, Vec::new()))
    }

    fn track(&self, a: &Attempt) -> Result<Active<'_>, ExecutionError> {
        let mut active = self.active.lock().unwrap();
        if active.contains_key(&a.attempt_id) {
            return Err(ExecutionError::Duplicate);
        }
        active.insert(a.attempt_id, a.clone());
        Ok(Active(self, a.attempt_id))
    }
}

// Cleanup also runs when the service drops a connection task on shutdown.
struct Active<'a>(&'a Endpoint, Uuid);

impl Drop for Active<'_> {
    fn drop(&mut self) {
        self.0.active.lock().unwrap().remove(&self.1);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::runtime::wasmtime_runtime::WasmtimeRuntime;
    use futures_util::poll;
    use serde_json::Value;

    const FIXTURE: &str = include_str!("../../../pkg/execution/dispatch/testdata/reply.json");
    const COMPONENT: &str = include_str!("../../../tools/ci/evaluate/evaluate.wat");
    const ARGS: &[u8] =
        br#"[{"name":"reading","type":"f64","value":97},{"name":"limit","type":"f64","value":90}]"#;

    fn endpoint() -> Endpoint {
        let _ = rustls::crypto::ring::default_provider().install_default();
        Endpoint {
            worker: "worker-a".into(),
            tenant: "warehouse-a".into(),
            pool: "reviewed".into(),
            active: Mutex::default(),
            cache_change: tokio::sync::Mutex::new(()),
            runtime: Arc::new(
                WasmtimeRuntime::new_with_options(false, false, false, vec![], 8222, None, false)
                    .unwrap(),
            ),
        }
    }

    fn request() -> Request {
        let wire: Value = serde_json::from_str(FIXTURE).unwrap();
        let mut request: Request = serde_json::from_value(wire["request"].clone()).unwrap();
        let reply = Reply {
            request: &request,
            status: "completed",
        };
        assert_eq!(serde_json::to_value(reply).unwrap(), wire);
        request.attempt.as_mut().unwrap().expires_at_ms =
            (SystemTime::now().duration_since(UNIX_EPOCH).unwrap() + Duration::from_secs(5))
                .as_millis() as u64;
        request
    }

    #[tokio::test]
    async fn load_only_reviewed_bytes_and_recover_exact_deployment() {
        let endpoint = endpoint();
        let mut req = request();
        let attempt = req.attempt.take();
        req.method = Method::Check;
        let bytes = wat::parse_str(COMPONENT).unwrap();
        req.deployment.function.digest = format!("sha256:{}", hex::encode(digest(&SHA256, &bytes)));
        for _ in 0..2 {
            assert_eq!(
                endpoint.process(&req, vec![]).await,
                Err(ExecutionError::MissingCode)
            );
            req.method = Method::Load;
            assert_eq!(
                endpoint.process(&req, vec![0]).await,
                Err(ExecutionError::DigestMismatch)
            );
            assert_eq!(
                endpoint.process(&req, bytes.clone()).await.unwrap().0,
                "ready"
            );
            req.method = Method::Check;
            assert_eq!(endpoint.process(&req, vec![]).await.unwrap().0, "ready");
            req.method = Method::Invoke;
            req.attempt = attempt.clone();
            req.attempt.as_mut().unwrap().attempt_id = Uuid::new_v4();
            assert_eq!(
                endpoint.process(&req, ARGS.to_vec()).await.unwrap(),
                ("completed", b"true".to_vec())
            );
            let mut release = request();
            release.method = Method::Release;
            release.attempt = None;
            release.deployment = req.deployment.clone();
            assert_eq!(
                endpoint.process(&release, vec![]).await.unwrap().0,
                "released"
            );
            assert_eq!(
                endpoint.process(&req, ARGS.to_vec()).await,
                Err(ExecutionError::MissingCode)
            );
            req.method = Method::Check;
            req.attempt = None;
        }
    }

    #[tokio::test]
    async fn release_is_scoped_to_the_exact_binding_and_excludes_concurrent_loads() {
        let endpoint = endpoint();
        let wire: Value = serde_json::from_str(include_str!(
            "../../../pkg/execution/dispatch/testdata/released.json"
        ))
        .unwrap();
        let mut req: Request = serde_json::from_value(wire["request"].clone()).unwrap();
        let reply = Reply {
            request: &req,
            status: "released",
        };
        assert_eq!(serde_json::to_value(reply).unwrap(), wire);

        let bytes = wat::parse_str(COMPONENT).unwrap();
        req.deployment.function.digest = format!("sha256:{}", hex::encode(digest(&SHA256, &bytes)));
        let runtime = endpoint.runtime.triggered().unwrap();
        runtime.load(&req.deployment, bytes).await.unwrap();
        let change = endpoint.cache_change.lock().await;
        assert_eq!(
            endpoint.process(&req, vec![]).await,
            Err(ExecutionError::Busy)
        );
        drop(change);

        req.attempt = request().attempt;
        assert_eq!(
            endpoint.process(&req, vec![]).await,
            Err(ExecutionError::InvalidInput)
        );
        req.attempt = None;
        req.deployment.function.limits.input_bytes += 1;
        assert_eq!(
            endpoint.process(&req, vec![]).await,
            Err(ExecutionError::DeploymentMismatch)
        );
        req.deployment.function.limits.input_bytes -= 1;
        runtime.ready(&req.deployment).unwrap();
        assert_eq!(endpoint.process(&req, vec![]).await.unwrap().0, "released");
        assert_eq!(
            endpoint.process(&req, vec![]).await,
            Err(ExecutionError::MissingCode)
        );
    }

    #[tokio::test]
    async fn reject_wrong_route_version_and_expiry() {
        let endpoint = endpoint();
        let mut req = request();
        req.version += 1;
        assert_eq!(
            endpoint.process(&req, vec![]).await,
            Err(ExecutionError::Unsupported)
        );
        req.version = VERSION;
        req.worker_id = "other".into();
        assert_eq!(
            endpoint.process(&req, vec![]).await,
            Err(ExecutionError::Denied)
        );
        req.worker_id.clone_from(&endpoint.worker);
        req.deployment.tenant = "other".into();
        assert_eq!(
            endpoint.process(&req, vec![]).await,
            Err(ExecutionError::Denied)
        );
        req.deployment.tenant.clone_from(&endpoint.tenant);
        req.deployment.function.pool = "other".into();
        assert_eq!(
            endpoint.process(&req, vec![]).await,
            Err(ExecutionError::Denied)
        );
        req.deployment.function.pool.clone_from(&endpoint.pool);
        req.attempt.as_mut().unwrap().expires_at_ms = 1;
        assert_eq!(
            endpoint.process(&req, vec![]).await,
            Err(ExecutionError::Deadline)
        );
    }

    #[tokio::test]
    async fn cancel_only_matching_active_assignment() {
        let endpoint = endpoint();
        let mut invoke = request();
        let looping = COMPONENT.replace(
            "(f64.gt (local.get $reading) (local.get $limit))",
            "(loop $l (br $l)) i32.const 1",
        );
        let bytes = wat::parse_str(looping).unwrap();
        invoke.deployment.function.digest =
            format!("sha256:{}", hex::encode(digest(&SHA256, &bytes)));
        endpoint
            .runtime
            .triggered()
            .unwrap()
            .load(&invoke.deployment, bytes)
            .await
            .unwrap();
        let mut cancel = request();
        cancel.method = Method::Cancel;
        cancel.deployment = invoke.deployment.clone();
        cancel.attempt.clone_from(&invoke.attempt);
        let mut pending = Box::pin(endpoint.process(&invoke, ARGS.to_vec()));
        assert!(poll!(&mut pending).is_pending());
        assert_eq!(
            endpoint.process(&invoke, ARGS.to_vec()).await,
            Err(ExecutionError::Duplicate)
        );
        // Removing the binding must leave the already running call cancellable.
        let mut release = request();
        release.method = Method::Release;
        release.attempt = None;
        release.deployment = invoke.deployment.clone();
        assert_eq!(
            endpoint.process(&release, vec![]).await.unwrap().0,
            "released"
        );
        assert!(poll!(&mut pending).is_pending());
        cancel.attempt.as_mut().unwrap().generation += 1;
        assert_eq!(
            endpoint.process(&cancel, vec![]).await.unwrap().0,
            "not_running"
        );
        cancel.attempt.clone_from(&invoke.attempt);
        assert_eq!(
            endpoint.process(&cancel, vec![]).await.unwrap().0,
            "cancelled"
        );
        assert_eq!(pending.await, Err(ExecutionError::Cancelled));
        assert!(endpoint.active.lock().unwrap().is_empty());
    }
}
