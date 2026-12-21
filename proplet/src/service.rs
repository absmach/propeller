use crate::config::PropletConfig;
use crate::metrics::MetricsCollector;
use crate::monitoring::{ProcessMonitor, system::SystemMonitor};
use crate::mqtt::{MqttMessage, PubSub, build_topic};
use crate::plugin::registry::PluginRegistry;
use crate::plugin::{TaskInfo as PluginTaskInfo, TaskResult as PluginTaskResult};
use crate::runtime::{Runtime, RuntimeContext, StartConfig};
use crate::telemetry::PropletMetrics;
use crate::types::*;
use anyhow::{Context, Result};
use dlopen2::wrapper::Container;
use elastic_wasi_security::{WasiSecurity, WasiSecurityProvider, WasmWorkloadMetadata};
use reqwest::Client as HttpClient;
use std::collections::{BTreeMap, HashMap, VecDeque};
use std::sync::Arc;
use std::time::{Duration, SystemTime};
use sysinfo::System;
use tokio::sync::{Mutex, mpsc, watch};
use tokio::time::Instant;
use tracing::{Instrument, debug, error, info, warn};

const WASM_FETCH_MAX_BYTES: usize = 100 * 1024 * 1024; // 100MB
const WASM_MAGIC: &[u8] = b"\0asm";

/// App name and artifact digest. Keeping versions apart stops chunks of an old
/// and a new build from being mixed. Older proxies do not send a digest.
type AssemblyKey = (String, Option<String>);

#[derive(Debug)]
struct ChunkAssemblyState {
    chunks: BTreeMap<usize, Vec<u8>>,
    total_chunks: usize,
    created_at: Instant,
}

impl ChunkAssemblyState {
    fn new(total_chunks: usize) -> Self {
        Self {
            chunks: BTreeMap::new(),
            total_chunks,
            created_at: Instant::now(),
        }
    }

    fn is_complete(&self) -> bool {
        self.chunks.len() == self.total_chunks
    }

    fn is_expired(&self, ttl: tokio::time::Duration) -> bool {
        self.created_at.elapsed() > ttl
    }

    fn assemble(&self) -> Vec<u8> {
        let mut binary = Vec::new();
        for chunk_data in self.chunks.values() {
            binary.extend_from_slice(chunk_data);
        }
        binary
    }
}

/// A cached artifact and the version it was served under: the layer digest for
/// registry images, the `ETag` for HTTP URLs. URLs and tags are mutable, so the
/// version must be checked against the source before the data is reused.
#[derive(Debug, Clone, PartialEq)]
struct ArtifactVersion {
    version: String,
    data: Arc<Vec<u8>>,
}

#[derive(Debug)]
struct CachedArtifact {
    artifact: ArtifactVersion,
    inserted_at: Instant,
}

#[derive(Debug)]
struct ArtifactCache {
    enabled: bool,
    max_bytes: usize,
    ttl: Duration,
    entries: HashMap<String, CachedArtifact>,
    order: VecDeque<String>,
    total_bytes: usize,
}

impl ArtifactCache {
    fn new(enabled: bool, max_bytes: usize, ttl: Duration) -> Self {
        Self {
            enabled: enabled && max_bytes > 0,
            max_bytes,
            ttl,
            entries: HashMap::new(),
            order: VecDeque::new(),
            total_bytes: 0,
        }
    }

    fn remove(&mut self, key: &str) {
        if let Some(entry) = self.entries.remove(key) {
            self.total_bytes = self.total_bytes.saturating_sub(entry.artifact.data.len());
            self.order.retain(|existing| existing != key);
        }
    }

    fn touch(&mut self, key: &str) {
        if let Some(position) = self.order.iter().position(|existing| existing == key)
            && let Some(existing) = self.order.remove(position)
        {
            self.order.push_back(existing);
        }
    }

    fn is_expired(&self, entry: &CachedArtifact) -> bool {
        !self.ttl.is_zero() && entry.inserted_at.elapsed() > self.ttl
    }

    fn get(&mut self, key: &str) -> Option<ArtifactVersion> {
        let entry = self.entries.get(key)?;
        if self.is_expired(entry) {
            self.remove(key);
            return None;
        }
        let artifact = entry.artifact.clone();
        self.touch(key);
        Some(artifact)
    }

    /// Frees expired entries, which would otherwise stay in memory until their
    /// key is requested again.
    fn remove_expired(&mut self) {
        let expired: Vec<String> = self
            .entries
            .iter()
            .filter(|(_, entry)| self.is_expired(entry))
            .map(|(key, _)| key.clone())
            .collect();
        for key in expired {
            self.remove(&key);
        }
    }

    fn put(&mut self, key: String, artifact: ArtifactVersion) {
        if !self.enabled {
            return;
        }
        self.remove(&key);
        let size = artifact.data.len();
        if size > self.max_bytes {
            info!(
                "Not caching artifact '{}': {} bytes exceeds the {} byte cache limit",
                key, size, self.max_bytes
            );
            return;
        }
        self.total_bytes += size;
        self.entries.insert(
            key.clone(),
            CachedArtifact {
                artifact,
                inserted_at: Instant::now(),
            },
        );
        self.order.push_back(key);
        while self.total_bytes > self.max_bytes {
            let Some(oldest) = self.order.pop_front() else {
                break;
            };
            if let Some(entry) = self.entries.remove(&oldest) {
                self.total_bytes = self.total_bytes.saturating_sub(entry.artifact.data.len());
            }
        }
    }
}

/// Address of the interface used for outbound traffic, if there is a route.
fn local_ip() -> Option<String> {
    std::net::UdpSocket::bind("0.0.0.0:0")
        .and_then(|s| {
            s.connect("8.8.8.8:80")?;
            s.local_addr()
        })
        .ok()
        .map(|addr| addr.ip().to_string())
}

/// Collects the metadata that cannot change while the proplet runs. The IP can,
/// so it is filled in on every announcement.
fn build_discovery_metadata(config: &PropletConfig) -> PropletMetadata {
    let (environment, os, hostname, cpu_arch, total_memory_bytes) = if config.collect_system_info {
        let environment = if std::path::Path::new("/.dockerenv").exists() {
            "docker".to_string()
        } else {
            "binary".to_string()
        };

        let mut sys = System::new().expect("failed to initialize system information");
        sys.refresh_memory();
        let hostname = System::host_name().ok();
        let total_memory_bytes = sys.total_memory();

        (
            environment,
            std::env::consts::OS.to_string(),
            hostname,
            std::env::consts::ARCH.to_string(),
            total_memory_bytes,
        )
    } else {
        (String::new(), String::new(), None, String::new(), 0)
    };

    let proplet_version = env!("CARGO_PKG_VERSION").to_string();
    let wasm_runtime = match &config.external_wasm_runtime {
        Some(rt) => rt.clone(),
        None => "wasmtime-internal".to_string(),
    };

    PropletMetadata {
        description: config.description.clone(),
        tags: config.tags.clone(),
        location: config.location.clone(),
        ip: None,
        environment,
        os,
        hostname,
        cpu_arch,
        total_memory_bytes,
        proplet_version,
        wasm_runtime,
    }
}

pub struct PropletService {
    config: PropletConfig,
    proplet: Arc<Mutex<Proplet>>,
    pubsub: PubSub,
    runtime: Arc<dyn Runtime>,
    tee_runtime: Option<Arc<dyn Runtime>>,
    chunk_assembly: Arc<Mutex<HashMap<AssemblyKey, ChunkAssemblyState>>>,
    /// Latest "not modified" reply per app: the digest and when it arrived.
    not_modified: Arc<Mutex<HashMap<String, (String, Instant)>>>,
    /// Serialises registry fetches of the same app, since one set of chunks
    /// can only satisfy one of them.
    fetch_locks: Arc<Mutex<HashMap<String, Arc<Mutex<()>>>>>,
    chunk_ready_tx: watch::Sender<u64>,
    artifact_cache: Arc<Mutex<ArtifactCache>>,
    discovery_metadata: PropletMetadata,
    running_tasks: Arc<Mutex<HashMap<String, TaskState>>>,
    monitor: Arc<SystemMonitor>,
    metrics_collector: Arc<Mutex<MetricsCollector>>,
    http_client: HttpClient,
    plugin_registry: Option<Arc<PluginRegistry>>,
    metrics: Arc<PropletMetrics>,
}

impl PropletService {
    /// Re-announce discovery every 6 liveness ticks.
    const DISCOVERY_RENOTIFY_TICKS: u64 = 6;

    pub fn new(
        config: PropletConfig,
        pubsub: PubSub,
        runtime: Arc<dyn Runtime>,
        plugin_registry: Option<Arc<PluginRegistry>>,
        metrics: Arc<PropletMetrics>,
    ) -> Self {
        let proplet = Proplet::new(config.entity_id.clone(), "proplet".to_string());
        let monitor = Arc::new(SystemMonitor::new(MonitoringProfile::default()));
        let metrics_collector = Arc::new(Mutex::new(MetricsCollector::new()));
        let http_client = build_http_client(
            config.http_tls_ca_cert.as_deref(),
            config.http_tls_insecure_skip_verify,
        );
        let discovery_metadata = build_discovery_metadata(&config);
        let (chunk_ready_tx, _) = watch::channel(0u64);
        let artifact_cache = Arc::new(Mutex::new(ArtifactCache::new(
            config.artifact_cache_enabled,
            config.artifact_cache_max_bytes,
            config.artifact_cache_ttl(),
        )));

        let service = Self {
            config,
            proplet: Arc::new(Mutex::new(proplet)),
            pubsub,
            runtime,
            tee_runtime: None,
            chunk_assembly: Arc::new(Mutex::new(HashMap::new())),
            not_modified: Arc::new(Mutex::new(HashMap::new())),
            fetch_locks: Arc::new(Mutex::new(HashMap::new())),
            chunk_ready_tx,
            artifact_cache,
            discovery_metadata,
            running_tasks: Arc::new(Mutex::new(HashMap::new())),
            monitor,
            metrics_collector,
            http_client,
            plugin_registry,
            metrics,
        };

        service.start_chunk_expiry_task();

        service
    }

    pub fn with_tee_runtime(
        config: PropletConfig,
        pubsub: PubSub,
        runtime: Arc<dyn Runtime>,
        tee_runtime: Arc<dyn Runtime>,
        plugin_registry: Option<Arc<PluginRegistry>>,
        metrics: Arc<PropletMetrics>,
    ) -> Self {
        let proplet = Proplet::new(config.entity_id.clone(), "proplet".to_string());
        let monitor = Arc::new(SystemMonitor::new(MonitoringProfile::default()));
        let metrics_collector = Arc::new(Mutex::new(MetricsCollector::new()));
        let http_client = build_http_client(
            config.http_tls_ca_cert.as_deref(),
            config.http_tls_insecure_skip_verify,
        );
        let discovery_metadata = build_discovery_metadata(&config);
        let (chunk_ready_tx, _) = watch::channel(0u64);
        let artifact_cache = Arc::new(Mutex::new(ArtifactCache::new(
            config.artifact_cache_enabled,
            config.artifact_cache_max_bytes,
            config.artifact_cache_ttl(),
        )));

        let service = Self {
            config,
            proplet: Arc::new(Mutex::new(proplet)),
            pubsub,
            runtime,
            tee_runtime: Some(tee_runtime),
            chunk_assembly: Arc::new(Mutex::new(HashMap::new())),
            not_modified: Arc::new(Mutex::new(HashMap::new())),
            fetch_locks: Arc::new(Mutex::new(HashMap::new())),
            chunk_ready_tx,
            artifact_cache,
            discovery_metadata,
            running_tasks: Arc::new(Mutex::new(HashMap::new())),
            monitor,
            metrics_collector,
            http_client,
            plugin_registry,
            metrics,
        };

        service.start_chunk_expiry_task();

        service
    }

    #[allow(dead_code)]
    pub fn set_tee_runtime(&mut self, tee_runtime: Arc<dyn Runtime>) {
        self.tee_runtime = Some(tee_runtime);
    }

    fn start_chunk_expiry_task(&self) {
        let chunk_assembly = self.chunk_assembly.clone();
        let not_modified = self.not_modified.clone();
        let fetch_locks = self.fetch_locks.clone();
        let artifact_cache = self.artifact_cache.clone();
        // Never expire chunks a task may still be waiting for.
        let ttl = Duration::from_secs(300).max(
            self.config
                .chunk_wait_timeout()
                .saturating_add(Duration::from_secs(60)),
        );

        tokio::spawn(async move {
            let mut interval = tokio::time::interval(tokio::time::Duration::from_secs(60));
            loop {
                interval.tick().await;

                artifact_cache.lock().await.remove_expired();
                not_modified
                    .lock()
                    .await
                    .retain(|_, (_, received_at)| received_at.elapsed() <= ttl);
                fetch_locks
                    .lock()
                    .await
                    .retain(|_, lock| Arc::strong_count(lock) > 1);

                let mut assembly = chunk_assembly.lock().await;
                let expired: Vec<AssemblyKey> = assembly
                    .iter()
                    .filter(|(_, state)| state.is_expired(ttl))
                    .map(|(key, _)| key.clone())
                    .collect();

                for key in expired {
                    if let Some(state) = assembly.remove(&key) {
                        warn!(
                            "Expired unused chunk assembly for '{}': received {}/{} chunks",
                            key.0,
                            state.chunks.len(),
                            state.total_chunks
                        );
                    }
                }
            }
        });
    }

    pub async fn run(self: Arc<Self>, mut mqtt_rx: mpsc::Receiver<MqttMessage>) -> Result<()> {
        info!("Starting PropletService");

        // Subscribe before announcing so the proplet can receive work once visible.
        self.subscribe_topics().await?;

        self.publish_discovery().await?;

        let service = self.clone();
        tokio::spawn(async move {
            service.start_liveliness_updates().await;
        });

        if self.config.enable_monitoring && self.config.metrics_interval > 0 {
            let service = self.clone();
            tokio::spawn(async move {
                service.start_metrics_updates().await;
            });
        }

        while let Some(msg) = mqtt_rx.recv().await {
            let service = self.clone();
            tokio::spawn(async move {
                if let Err(e) = service.handle_message(msg).await {
                    error!("Error handling message: {}", e);
                }
            });
        }

        Ok(())
    }

    async fn subscribe_topics(&self) -> Result<()> {
        let qos = self.config.qos();

        let start_topic = build_topic(
            &self.config.tenant_id,
            &self.config.channel_id,
            "control/manager/start",
        );
        self.pubsub.subscribe(&start_topic, qos).await?;

        let stop_topic = build_topic(
            &self.config.tenant_id,
            &self.config.channel_id,
            "control/manager/stop",
        );
        self.pubsub.subscribe(&stop_topic, qos).await?;

        let invoke_topic = build_topic(
            &self.config.tenant_id,
            &self.config.channel_id,
            "control/manager/invoke",
        );
        self.pubsub.subscribe(&invoke_topic, qos).await?;

        let chunk_topic = build_topic(
            &self.config.tenant_id,
            &self.config.channel_id,
            "registry/server",
        );
        self.pubsub.subscribe(&chunk_topic, qos).await?;

        Ok(())
    }

    async fn publish_discovery(&self) -> Result<()> {
        let mut metadata = self.discovery_metadata.clone();
        if self.config.collect_system_info {
            metadata.ip = local_ip();
        }

        let discovery = DiscoveryMessage {
            proplet_id: self.config.entity_id.clone(),
            namespace: self
                .config
                .k8s_namespace
                .clone()
                .unwrap_or_else(|| "default".to_string()),
            metadata,
        };

        let topic = build_topic(
            &self.config.tenant_id,
            &self.config.channel_id,
            "control/proplet/create",
        );

        self.pubsub
            .publish(&topic, &discovery, self.config.qos())
            .await?;
        info!("Published discovery message");

        Ok(())
    }

    async fn start_liveliness_updates(&self) {
        let mut interval = tokio::time::interval(self.config.liveliness_interval());
        let mut ticks: u64 = 0;

        loop {
            interval.tick().await;
            ticks += 1;

            if let Err(e) = self.publish_liveliness().await {
                error!("Failed to publish liveliness: {}", e);
            }

            // Re-announce periodically: a discovery message sent before the
            // manager subscribed is lost and liveness carries no metadata.
            if ticks.is_multiple_of(Self::DISCOVERY_RENOTIFY_TICKS)
                && let Err(e) = self.publish_discovery().await
            {
                error!("Failed to re-publish discovery: {}", e);
            }
        }
    }

    async fn publish_liveliness(&self) -> Result<()> {
        let mut proplet = self.proplet.lock().await;
        proplet.set_alive(true);

        let running_tasks = self.running_tasks.lock().await;
        proplet.task_count = running_tasks.len();

        let liveliness = LivelinessMessage {
            proplet_id: self.config.entity_id.clone(),
            status: "alive".to_string(),
            namespace: self
                .config
                .k8s_namespace
                .clone()
                .unwrap_or_else(|| "default".to_string()),
        };

        let topic = build_topic(
            &self.config.tenant_id,
            &self.config.channel_id,
            "control/proplet/alive",
        );

        self.pubsub
            .publish(&topic, &liveliness, self.config.qos())
            .await?;
        debug!("Published liveliness update");

        Ok(())
    }

    async fn start_metrics_updates(&self) {
        let mut interval = tokio::time::interval(self.config.metrics_interval());

        loop {
            interval.tick().await;

            if let Err(e) = self.publish_proplet_metrics().await {
                error!("Failed to publish proplet metrics: {}", e);
            }
        }
    }

    async fn publish_proplet_metrics(&self) -> Result<()> {
        let (cpu_metrics, memory_metrics) = {
            let mut collector = self.metrics_collector.lock().await;
            collector.collect()
        };

        self.metrics.cpu_usage.set(cpu_metrics.percent / 100.0);
        self.metrics.cpu_user_seconds.set(cpu_metrics.user_seconds);
        self.metrics
            .cpu_system_seconds
            .set(cpu_metrics.system_seconds);
        self.metrics
            .memory_rss_bytes
            .set(memory_metrics.rss_bytes as f64);
        if let Some(usage) = memory_metrics.container_usage_bytes {
            self.metrics.memory_container_usage_bytes.set(usage as f64);
        }
        if let Some(limit) = memory_metrics.container_limit_bytes {
            self.metrics.memory_container_limit_bytes.set(limit as f64);
        }

        #[derive(serde::Serialize)]
        struct PropletMetricsMessage {
            proplet_id: String,
            namespace: String,
            timestamp: SystemTime,
            cpu_metrics: crate::metrics::CpuMetrics,
            memory_metrics: crate::metrics::MemoryMetrics,
        }

        let msg = PropletMetricsMessage {
            proplet_id: self.config.entity_id.clone(),
            namespace: self
                .config
                .k8s_namespace
                .clone()
                .unwrap_or_else(|| "default".to_string()),
            timestamp: SystemTime::now(),
            cpu_metrics,
            memory_metrics,
        };

        let topic = build_topic(
            &self.config.tenant_id,
            &self.config.channel_id,
            "control/proplet/metrics",
        );

        self.pubsub.publish(&topic, &msg, self.config.qos()).await?;
        debug!("Published proplet metrics");

        Ok(())
    }

    async fn handle_message(&self, msg: MqttMessage) -> Result<()> {
        // Handle reconnection - re-subscribe to topics
        if msg.is_reconnect {
            info!("Reconnection detected, re-subscribing to topics");
            self.metrics.mqtt_reconnects.inc();
            if let Err(e) = self.subscribe_topics().await {
                error!("Failed to re-subscribe after reconnection: {}", e);
            } else {
                info!("Successfully re-subscribed to topics after reconnection");
            }

            // Re-announce: a discovery message sent while the manager was not
            // subscribed is lost.
            if let Err(e) = self.publish_discovery().await {
                error!("Failed to re-publish discovery after reconnection: {}", e);
            } else {
                info!("Re-published discovery message after reconnection");
            }

            return Ok(());
        }

        debug!("Handling message from topic: {}", msg.topic);

        if let Ok(payload_str) = String::from_utf8(msg.payload.clone()) {
            debug!(
                "Raw message payload: {}",
                crate::redact::redact_payload(&payload_str)
            );
        }

        if msg.topic.contains("control/manager/start") {
            self.handle_start_command(msg).await
        } else if msg.topic.contains("control/manager/invoke") {
            self.handle_invoke_command(msg).await
        } else if msg.topic.contains("control/manager/stop") {
            self.handle_stop_command(msg).await
        } else if msg.topic.contains("registry/server") {
            self.handle_chunk(msg).await
        } else {
            debug!("Ignoring message from unknown topic: {}", msg.topic);
            Ok(())
        }
    }

    #[tracing::instrument(skip(self, msg), name = "task.start", fields(task_id, task_name))]
    async fn handle_start_command(&self, msg: MqttMessage) -> Result<()> {
        let req: StartRequest = msg.decode().map_err(|e| {
            error!(
                "Failed to decode start request ({} bytes): {}",
                msg.payload.len(),
                e
            );
            e
        })?;
        if let Err(e) = req.validate() {
            error!("Invalid start request for task '{}': {:#}", req.id, e);
            if !req.id.is_empty() {
                self.publish_result(&req.id, Vec::new(), Some(format!("{e:#}")))
                    .await?;
            }
            return Err(e);
        }

        tracing::Span::current().record("task_id", req.id.as_str());
        tracing::Span::current().record("task_name", req.name.as_str());

        if !req.broadcast
            && let Some(ref target_id) = req.proplet_id
            && target_id != &self.config.entity_id
        {
            return Ok(());
        }

        info!("Received start command for task: {}", req.id);

        // Parse the policy before anything is fetched or spawned, so a
        // malformed one (bad TOML) fails the task immediately and is reported against it.
        let wasi_security = match req
            .metadata
            .as_ref()
            .and_then(|extra| extra.wasi_security.as_deref())
            .map(WasiSecurity::from_toml)
            .transpose()
        {
            Ok(policy) => policy,
            Err(e) => {
                error!("Invalid wasi_security policy for task {}: {:#}", req.id, e);
                self.publish_result(&req.id, Vec::new(), Some(format!("{e:#}")))
                    .await?;
                return Err(e);
            }
        };

        // Try loading alternative WASI security config from metadata.wasi_pep (external WASI security provider) if it is present instead of metadata.wasi_security
        let wasi_security: Option<WasiSecurity> = match req.metadata.as_ref() {
            None => None,
            Some(meta) => {
                match meta.wasi_pep.as_deref() {
                    // If wasi_pep metadata undefined, use the previously set wasi_security.
                    None => wasi_security,
                    Some(wasi_pep_conf) => {
                        if wasi_security.is_some() {
                            // wasi_security already set from metadata.wasi_security property. Cannot be overridden by wasi_pep.
                            let err = anyhow::anyhow!(
                                "Invalid Metadata: 'wasi_pep' conflicts with 'wasi_security' property. Only one of these properties is allowed in the metadata."
                            );
                            error!("Validation error for task {}: {}", req.id, err);
                            self.publish_result(&req.id, Vec::new(), Some(err.to_string()))
                                .await?;
                            return Err(err);
                        }
                        // Load the WASI PEP (security plugin) library from $PROPLET_PLUGIN_DIR/libWasiSecurityPlugin.so
                        let Some(ref plugin_dir) = self.config.plugin_dir else {
                            let err = anyhow::anyhow!(
                                "PROPLET_PLUGIN_DIR undefined but it is required by 'wasi_pep' metadata to find the WASI PEP library ($PROPLET_PLUGIN_DIR/libWasiSecurityPlugin.so)"
                            );
                            error!("Validation error for task {}: {}", req.id, err);
                            self.publish_result(&req.id, Vec::new(), Some(err.to_string()))
                                .await?;
                            return Err(err);
                        };
                        let plugin_path = std::path::Path::new(plugin_dir);
                        let wasi_pep_lib_path = plugin_path.join("libWasiSecurityPlugin.so");
                        let wasi_security_provider: Container<WasiSecurityProvider> = match unsafe {
                            Container::load(wasi_pep_lib_path.clone())
                        } {
                            Ok(container) => container,
                            Err(e) => {
                                let err = anyhow::anyhow!(
                                    "Could not open WASI security plugin library or load symbols from file '{}': {}",
                                    wasi_pep_lib_path.display(),
                                    e
                                );
                                error!(
                                    "Task {} - metadata.wasi_pep config loading error: {}",
                                    req.id, err
                                );
                                self.publish_result(&req.id, Vec::new(), Some(err.to_string()))
                                    .await?;
                                return Err(err);
                            }
                        };
                        let workload_meta = WasmWorkloadMetadata {
                            id: req.id.clone(),
                            name: req.name.clone(),
                            inputs: req.inputs.clone(),
                            env: req.env.clone(),
                            worker_node_id: req.proplet_id.clone(),
                        };
                        match wasi_security_provider
                            .get_wasi_security_instance(wasi_pep_conf, workload_meta)
                        {
                            Ok(new_wasi_security) => Some(new_wasi_security),
                            Err(e) => {
                                let err = anyhow::anyhow!(
                                    "Could not load the WASI security config from plugin library file '{}': {}",
                                    wasi_pep_lib_path.display(),
                                    e
                                );
                                error!(
                                    "Task {} - metadata.wasi_pep config loading error: {}",
                                    req.id, err
                                );
                                self.publish_result(&req.id, Vec::new(), Some(err.to_string()))
                                    .await?;
                                return Err(err);
                            }
                        }
                    }
                }
            }
        };

        let plugin_task_info = PluginTaskInfo {
            id: req.id.clone(),
            name: req.name.clone(),
            image_url: req.image_url.clone(),
            cli_args: req.cli_args.clone(),
            env: req
                .env
                .as_ref()
                .map(|e| e.iter().map(|(k, v)| (k.clone(), v.clone())).collect())
                .unwrap_or_default(),
            daemon: req.daemon,
            encrypted: req.encrypted,
        };

        if let Some(ref registry) = self.plugin_registry {
            let authorized = match registry.authorize(&plugin_task_info) {
                Ok(a) => a,
                Err(e) => {
                    error!("Plugin authorize failed for task {}: {:#}", req.id, e);
                    self.publish_result(&req.id, Vec::new(), Some(format!("{e:#}")))
                        .await?;
                    return Err(e);
                }
            };
            if let Some(reason) = authorized {
                error!("Plugin denied task {}: {}", req.id, reason);
                self.publish_result(&req.id, Vec::new(), Some(reason.clone()))
                    .await?;
                return Err(anyhow::anyhow!("task denied by plugin: {}", reason));
            }
        }

        let plugin_env_additions: Vec<(String, String)> =
            if let Some(ref registry) = self.plugin_registry {
                match registry.enrich(&plugin_task_info) {
                    Ok(e) => e,
                    Err(e) => {
                        error!("Plugin enrich failed for task {}: {:#}", req.id, e);
                        self.publish_result(&req.id, Vec::new(), Some(format!("{e:#}")))
                            .await?;
                        return Err(e);
                    }
                }
            } else {
                Vec::new()
            };

        let runtime = if req.encrypted {
            if let Some(ref tee_runtime) = self.tee_runtime {
                tee_runtime.clone()
            } else {
                error!("TEE runtime not available but encrypted workload requested");
                self.publish_result(
                    &req.id,
                    Vec::new(),
                    Some("TEE runtime not available".to_string()),
                )
                .await?;
                return Err(anyhow::anyhow!("TEE runtime not available"));
            }
        } else {
            self.runtime.clone()
        };

        {
            let mut tasks = self.running_tasks.lock().await;
            use std::collections::hash_map::Entry;
            if let Entry::Vacant(e) = tasks.entry(req.id.clone()) {
                e.insert(TaskState::Running);
                self.metrics.tasks_started.inc();
                self.metrics.tasks_running.inc();
            } else {
                warn!(
                    "Task {} is already running, ignoring duplicate start command",
                    req.id
                );
                return Ok(());
            }
        }

        let wasm_binary = if !req.file.is_empty() {
            use base64::{Engine, engine::general_purpose::STANDARD};
            match STANDARD.decode(&req.file) {
                Ok(decoded) => {
                    info!("Decoded wasm binary, size: {} bytes", decoded.len());
                    self.metrics.wasm_fetch_bytes.inc_by(decoded.len() as u64);
                    decoded
                }
                Err(e) => {
                    error!("Failed to decode base64 file for task {}: {}", req.id, e);
                    self.running_tasks.lock().await.remove(&req.id);
                    self.metrics.tasks_failed.inc();
                    self.metrics.tasks_running.dec();
                    self.publish_result(&req.id, Vec::new(), Some(e.to_string()))
                        .await?;
                    return Err(e.into());
                }
            }
        } else if !req.image_url.is_empty() {
            if req.encrypted {
                info!("Encrypted workload with image_url: {}", req.image_url);
                Vec::new()
            } else {
                let fetched = if req.image_url.starts_with("http://")
                    || req.image_url.starts_with("https://")
                {
                    self.fetch_from_http(&req.image_url).await
                } else {
                    self.fetch_from_registry(&req.image_url).await
                };

                match fetched {
                    Ok(binary) => binary,
                    Err(e) => {
                        error!("Failed to fetch wasm for task {}: {}", req.id, e);
                        self.running_tasks.lock().await.remove(&req.id);
                        self.metrics.tasks_failed.inc();
                        self.metrics.tasks_running.dec();
                        self.publish_result(&req.id, Vec::new(), Some(e.to_string()))
                            .await?;
                        return Err(e);
                    }
                }
            }
        } else {
            let err = anyhow::anyhow!("No wasm binary or image URL provided");
            error!("Validation error for task {}: {}", req.id, err);
            self.running_tasks.lock().await.remove(&req.id);
            self.metrics.tasks_failed.inc();
            self.metrics.tasks_running.dec();
            self.publish_result(&req.id, Vec::new(), Some(err.to_string()))
                .await?;
            return Err(err);
        };

        let monitoring_profile = req.monitoring_profile.clone().unwrap_or_else(|| {
            if req.daemon {
                MonitoringProfile::long_running_daemon()
            } else {
                MonitoringProfile::standard()
            }
        });

        let pubsub = self.pubsub.clone();
        let running_tasks = self.running_tasks.clone();
        let monitor = self.monitor.clone();
        let metrics = self.metrics.clone();
        let tenant_id = self.config.tenant_id.clone();
        let channel_id = self.config.channel_id.clone();
        let qos = self.config.qos();
        let proplet_id = self.config.entity_id.clone();
        let task_id = req.id.clone();
        let task_name = req.name.clone();
        let plugin_registry = self.plugin_registry.clone();
        let mut env = req.env.unwrap_or_default();
        if !env.is_empty() {
            info!(
                "Received {} environment variables for task {}",
                env.len(),
                task_id
            );
            for key in env.keys() {
                debug!("  env key: {}", key);
            }
        } else {
            warn!(
                "No environment variables in start request for task {}",
                task_id
            );
        }
        for (k, v) in plugin_env_additions {
            env.insert(k, v);
        }

        if req.latent {
            let mut latent_env = env;
            latent_env
                .entry("PROPLET_ID".to_string())
                .or_insert_with(|| proplet_id.clone());

            let config = StartConfig {
                id: task_id.clone(),
                function_name: task_name.clone(),
                daemon: false,
                wasm_binary,
                cli_args: req.cli_args.clone(),
                env: latent_env,
                args: req.inputs.clone(),
                mode: req.mode.clone(),
                hal_storage_path: req.hal_storage_path.clone(),
                wasi_security,
            };

            if let Err(e) = runtime.precompile(config).await {
                error!("Failed to precompile latent task {}: {:#}", task_id, e);
                self.running_tasks.lock().await.remove(&task_id);
                self.metrics.tasks_failed.inc();
                self.metrics.tasks_running.dec();
                self.publish_result(&task_id, Vec::new(), Some(e.to_string()))
                    .await?;

                return Err(e);
            }

            info!(
                "Latent task {} precompiled and ready for on-demand invocation",
                task_id
            );

            return Ok(());
        }

        let daemon = req.daemon;
        let encrypted = req.encrypted;
        let req_image_url = req.image_url.clone();
        let cli_args = req.cli_args.clone();
        let inputs = req.inputs.clone();
        let http_client = self.http_client.clone();

        let image_url = if encrypted && !req_image_url.is_empty() {
            Some(req_image_url.clone())
        } else {
            None
        };

        let export_metrics = monitoring_profile.enabled && monitoring_profile.export_to_mqtt;

        let execute_span =
            tracing::info_span!("task.execute", task_id = %task_id, task_name = %task_name);
        tokio::spawn(async move {
            let ctx = RuntimeContext {
                proplet_id: proplet_id.clone(),
            };

            info!("Executing task {} in spawned task", task_id);

            if !env.contains_key("PROPLET_ID") {
                env.insert("PROPLET_ID".to_string(), proplet_id.clone());
            }

            let mut cli_args = cli_args;
            if let Some(ref img_url) = image_url {
                cli_args.insert(0, img_url.clone());
            }

            // Note: We'll create config after fetching MODEL_DATA and DATASET_DATA
            // so they can be included in the environment variables
            let mut config = StartConfig {
                id: task_id.clone(),
                function_name: task_name.clone(),
                daemon,
                wasm_binary,
                cli_args,
                env: env.clone(), // Initial clone, will be updated after fetches
                args: inputs,
                mode: req.mode.clone(),
                hal_storage_path: req.hal_storage_path.clone(),
                wasi_security,
            };

            if export_metrics
                && let Err(e) = monitor
                    .start_monitoring(&task_id, monitoring_profile.clone())
                    .await
                {
                    error!("Failed to start monitoring for task {}: {}", task_id, e);
                }

            let monitor_handle = if export_metrics {
                let monitor_clone = monitor.clone();
                let runtime_clone = runtime.clone();
                let task_id_clone = task_id.clone();
                let pubsub_clone = pubsub.clone();
                let tenant_clone = tenant_id.clone();
                let channel_clone = channel_id.clone();
                let proplet_id_clone = proplet_id.clone();

                Some(tokio::spawn(async move {
                    tokio::time::sleep(tokio::time::Duration::from_millis(100)).await;

                    if let Ok(Some(pid)) = runtime_clone.get_pid(&task_id_clone).await {
                        let task_id_for_closure = task_id_clone.clone();
                        let proplet_id_for_closure = proplet_id_clone.clone();
                        monitor_clone
                            .attach_pid(&task_id_clone, pid, move |metrics, aggregated| {
                                let pubsub = pubsub_clone.clone();
                                let tenant = tenant_clone.clone();
                                let channel = channel_clone.clone();
                                let task_id = task_id_for_closure.clone();
                                let proplet_id = proplet_id_for_closure.clone();

                                tokio::spawn(async move {
                                    let metrics_msg = MetricsMessage {
                                        task_id,
                                        proplet_id,
                                        metrics,
                                        aggregated,
                                        timestamp: SystemTime::now(),
                                    };

                                    let topic = build_topic(
                                        &tenant,
                                        &channel,
                                        "control/proplet/task_metrics",
                                    );
                                    if let Err(e) = pubsub.publish(&topic, &metrics_msg, qos).await
                                    {
                                        debug!("Failed to publish task metrics: {}", e);
                                    }
                                });
                            })
                            .await;
                    } else {
                        debug!(
                            "No PID available for task {}, skipping monitoring",
                            task_id_clone
                        );
                    }
                }))
            } else {
                None
            };

            // Fetch model if MODEL_URI is present (FML task)
            // Use environment variables only - no fallbacks, must be set in .env file
            if let Some(model_uri) = env.get("MODEL_URI") {
                let model_registry_url = match env
                    .get("MODEL_REGISTRY_URL")
                    .cloned()
                    .or_else(|| std::env::var("MODEL_REGISTRY_URL").ok())
                {
                    Some(url) => url,
                    None => {
                        error!("MODEL_REGISTRY_URL not set. Must be provided via environment variable in .env file.");
                        let err_msg = "MODEL_REGISTRY_URL not set. Must be provided via environment variable in .env file."
                            .to_string();
                        let result_msg = ResultMessage {
                            task_id: task_id.clone(),
                            proplet_id: proplet_id.clone(),
                            results: String::new(),
                            error: Some(err_msg),
                        };
                        let topic =
                            build_topic(&tenant_id, &channel_id, "control/proplet/results");
                        if let Err(e) = pubsub.publish(&topic, &result_msg, qos).await {
                            error!("Failed to publish result for task {}: {}", task_id, e);
                        }
                        running_tasks.lock().await.remove(&task_id);
                        metrics.tasks_failed.inc();
                        metrics.tasks_running.dec();
                        return;
                    }
                };

                let model_version = extract_model_version_from_uri(model_uri);
                let model_url = format!("{}/models/{}", model_registry_url, model_version);

                info!("Fetching model from registry: {}", model_url);
                match http_client.get(&model_url).send().await {
                    Ok(response) if response.status().is_success() => {
                        if let Ok(model_json) = response.json::<serde_json::Value>().await
                            && let Ok(model_str) = serde_json::to_string(&model_json) {
                                env.insert("MODEL_DATA".to_string(), model_str);
                                info!(
                                    "Successfully fetched model v{} and passed to client",
                                    model_version
                                );
                            }
                    }
                    Ok(response) => {
                        warn!("Failed to fetch model: HTTP {}", response.status());
                    }
                    Err(e) => {
                        warn!("Failed to fetch model from registry: {}", e);
                    }
                }
            }

            // Fetch dataset if this is an FML task
            // Use environment variables only - no fallbacks, must be set in .env file
            let dataset_proplet_id = env.get("PROPLET_ID").cloned().unwrap_or_else(|| {
                warn!(
                    "PROPLET_ID not in environment, using proplet_id from config: {}",
                    proplet_id
                );
                proplet_id.clone()
            });

            let data_store_url = match env
                .get("DATA_STORE_URL")
                .cloned()
                .or_else(|| std::env::var("DATA_STORE_URL").ok())
            {
                Some(url) => url,
                None => {
                    warn!("DATA_STORE_URL not set. Dataset fetching will be skipped. Set it in .env file to enable dataset fetching.");
                    String::new() // Empty string to skip dataset fetching
                }
            };

            if !data_store_url.is_empty() {
                let dataset_url = format!("{}/datasets/{}", data_store_url, dataset_proplet_id);
                info!("Fetching dataset from Local Data Store: {}", dataset_url);
                match http_client.get(&dataset_url).send().await {
                    Ok(response) if response.status().is_success() => {
                        if let Ok(dataset_json) = response.json::<serde_json::Value>().await
                            && let Ok(dataset_str) = serde_json::to_string(&dataset_json) {
                                env.insert("DATASET_DATA".to_string(), dataset_str);
                                if let Some(size) =
                                    dataset_json.get("size").and_then(|s| s.as_u64())
                                {
                                    info!("Successfully fetched dataset with {} samples and passed to client", size);
                                } else {
                                    info!("Successfully fetched dataset and passed to client");
                                }
                            }
                    }
                    Ok(response) => {
                        warn!(
                            "Failed to fetch dataset: HTTP {} (will use synthetic data)",
                            response.status()
                        );
                    }
                    Err(e) => {
                        warn!("Failed to fetch dataset from Local Data Store: {} (will use synthetic data)", e);
                    }
                }
            }

            // Update config.env with the latest env (including MODEL_DATA and DATASET_DATA)
            config.env = env.clone();

            if let Some(ref registry) = plugin_registry {
                let plugin_task = PluginTaskInfo {
                    id: task_id.clone(),
                    name: task_name.clone(),
                    image_url: req_image_url.clone(),
                    cli_args: config.cli_args.clone(),
                    env: env.iter().map(|(k, v)| (k.clone(), v.clone())).collect(),
                    daemon,
                    encrypted,
                };
                PluginRegistry::notify_task_start(Arc::clone(registry), plugin_task);
            }

            let result = async {
                runtime.start_app(ctx, config).await
            }
            .instrument(tracing::info_span!("wasm.execute"))
            .await;

            if let Some(handle) = monitor_handle {
                let _ = handle.await;
            }

            // `start_app` returns as soon as a daemon workload has been
            // launched, not when it exits. Do not report that as a completed
            // task: keep the task registered and its monitoring active until
            // the manager stops it (or the runtime reports an error at start).
            if daemon && result.is_ok() {
                info!(
                    "Daemon task {} started successfully; leaving it running",
                    task_id
                );

                if let Ok(data) = &result {
                    let result_msg = ResultMessage {
                        task_id: task_id.clone(),
                        proplet_id: proplet_id.clone(),
                        results: String::from_utf8_lossy(data).to_string(),
                        error: None,
                    };
                    let topic =
                        build_topic(&tenant_id, &channel_id, "control/proplet/results");
                    if let Err(e) = pubsub.publish(&topic, &result_msg, qos).await {
                        error!(
                            "Failed to publish daemon start for task {}: {}",
                            task_id, e
                        );
                    }
                }

                return;
            }

            monitor.stop_monitoring(&task_id).await.ok();

            let (result_str, error) = match result {
                Ok(data) => {
                    let result_str = String::from_utf8_lossy(&data).to_string();
                    info!(
                        "Task {} completed successfully. Result: {}",
                        task_id, result_str
                    );
                    metrics.tasks_completed.inc();
                    (result_str, None)
                }
                Err(e) => {
                    error!("Task {} failed: {:#}", task_id, e);
                    metrics.tasks_failed.inc();
                    (String::new(), Some(e.to_string()))
                }
            };

            if let Some(ref registry) = plugin_registry {
                let plugin_result = PluginTaskResult {
                    task_id: task_id.clone(),
                    success: error.is_none(),
                    output: if result_str.is_empty() {
                        None
                    } else {
                        Some(result_str.clone())
                    },
                    error: error.clone(),
                };
                PluginRegistry::notify_task_complete(Arc::clone(registry), plugin_result);
            }

            if let Some(round_id) = env.get("ROUND_ID") {
                // MANAGER_COORDINATOR_URL is required for FML tasks (when ROUND_ID is present)
                // Use environment variables only - no fallbacks, must be set in .env file
                let coordinator_url = match env
                    .get("MANAGER_COORDINATOR_URL")
                    .cloned()
                    .or_else(|| std::env::var("MANAGER_COORDINATOR_URL").ok())
                {
                    Some(url) => url,
                    None => {
                        error!("MANAGER_COORDINATOR_URL not set. Must be provided via environment variable in .env file for FML tasks.");
                        let final_error = match error {
                            Some(e) => Some(e),
                            None => {
                                metrics.tasks_failed.inc();
                                Some(
                                    "MANAGER_COORDINATOR_URL not set. Must be provided via environment variable in .env file for FML tasks."
                                        .to_string(),
                                )
                            }
                        };
                        let result_msg = ResultMessage {
                            task_id: task_id.clone(),
                            proplet_id: proplet_id.clone(),
                            results: result_str.clone(),
                            error: final_error,
                        };
                        let topic =
                            build_topic(&tenant_id, &channel_id, "control/proplet/results");
                        if let Err(e) = pubsub.publish(&topic, &result_msg, qos).await {
                            error!("Failed to publish result for task {}: {}", task_id, e);
                        }
                        running_tasks.lock().await.remove(&task_id);
                        metrics.tasks_running.dec();
                        return;
                    }
                };

                if let Ok(update_json) = serde_json::from_str::<serde_json::Value>(&result_str) {
                    let update_url = format!("{}/update", coordinator_url);

                    match http_client
                        .post(&update_url)
                        .json(&update_json)
                        .send()
                        .await
                    {
                        Ok(response) if response.status().is_success() => {
                            info!(
                                "Successfully posted FL update to coordinator via HTTP: {}",
                                update_url
                            );
                        }
                        Ok(response) => {
                            warn!(
                                "Coordinator returned error status {} for update, falling back to MQTT",
                                response.status()
                            );
                            let fl_topic = format!("fl/rounds/{}/updates/{}", round_id, proplet_id);
                            if let Err(e) = pubsub.publish(&fl_topic, &update_json, qos).await {
                                error!("Failed to publish FL update to {}: {}", fl_topic, e);
                            }
                        }
                        Err(e) => {
                            warn!(
                                "Failed to POST update to coordinator via HTTP: {}, falling back to MQTT",
                                e
                            );
                            let fl_topic = format!("fl/rounds/{}/updates/{}", round_id, proplet_id);
                            if let Err(e) = pubsub.publish(&fl_topic, &update_json, qos).await {
                                error!("Failed to publish FL update to {}: {}", fl_topic, e);
                            } else {
                                info!(
                                    "Successfully published FL update to coordinator via MQTT: {}",
                                    fl_topic
                                );
                            }
                        }
                    }
                } else if error.is_none() {
                    warn!(
                        "Task {} output was not valid JSON, skipping FL update publish to coordinator",
                        task_id
                    );
                }
            }

            if env.contains_key("ROUND_ID") {
                let update_envelope =
                    build_fl_update_envelope(&task_id, &proplet_id, &result_str, &env);

                #[derive(serde::Serialize)]
                struct FLResultMessage {
                    task_id: String,
                    results: serde_json::Value,
                    error: Option<String>,
                }

                let fl_result = FLResultMessage {
                    task_id: task_id.clone(),
                    results: serde_json::to_value(&update_envelope).unwrap_or_default(),
                    error,
                };

                let topic = build_topic(&tenant_id, &channel_id, "control/proplet/results");
                info!("Publishing FL update for task {}", task_id);

                if let Err(e) = pubsub.publish(&topic, &fl_result, qos).await {
                    error!("Failed to publish FL result for task {}: {}", task_id, e);
                } else {
                    info!("Successfully published FL update for task {}", task_id);
                }
            } else {
                let result_msg = ResultMessage {
                    task_id: task_id.clone(),
                    proplet_id,
                    results: result_str,
                    error,
                };

                let topic = build_topic(&tenant_id, &channel_id, "control/proplet/results");

                info!("Publishing result for task {}", task_id);

                if let Err(e) = pubsub.publish(&topic, &result_msg, qos).await {
                    error!("Failed to publish result for task {}: {}", task_id, e);
                } else {
                    info!("Successfully published result for task {}", task_id);
                }
            }

            if running_tasks.lock().await.remove(&task_id).is_some() {
                metrics.tasks_running.dec();
            }
        }.instrument(execute_span));

        Ok(())
    }

    #[tracing::instrument(skip(self, msg), name = "task.invoke", fields(task_id))]
    async fn handle_invoke_command(&self, msg: MqttMessage) -> Result<()> {
        let req: InvokeRequest = msg.decode()?;
        req.validate()?;

        tracing::Span::current().record("task_id", req.id.as_str());

        if !req.broadcast
            && let Some(ref target_id) = req.proplet_id
            && target_id != &self.config.entity_id
        {
            return Ok(());
        }

        info!("Received invoke command for task: {}", req.id);

        let runtime = self.runtime.clone();
        let pubsub = self.pubsub.clone();
        let tenant_id = self.config.tenant_id.clone();
        let channel_id = self.config.channel_id.clone();
        let qos = self.config.qos();
        let proplet_id = self.config.entity_id.clone();
        let task_id = req.id.clone();
        let invocation_id = req.invocation_id.clone().unwrap_or_default();
        let inputs = req.inputs.clone();
        let env = req.env.unwrap_or_default();
        let metrics = self.metrics.clone();

        let invoke_span = tracing::info_span!("task.invoke.execute", task_id = %task_id);
        tokio::spawn(
            async move {
                metrics.tasks_started.inc();
                metrics.tasks_running.inc();

                let result = runtime.invoke(task_id.clone(), inputs, env).await;

                metrics.tasks_running.dec();

                let (results, error) = match result {
                    Ok(data) => {
                        let results = String::from_utf8_lossy(&data).to_string();
                        info!("Invocation of task {} completed: {}", task_id, results);
                        metrics.tasks_completed.inc();
                        (results, None)
                    }
                    Err(e) => {
                        error!("Invocation of task {} failed: {:#}", task_id, e);
                        metrics.tasks_failed.inc();
                        (String::new(), Some(e.to_string()))
                    }
                };

                let result_msg = InvokeResultMessage {
                    task_id: task_id.clone(),
                    invocation_id,
                    proplet_id,
                    results,
                    error,
                };

                let topic = build_topic(&tenant_id, &channel_id, "control/proplet/invoke_results");
                if let Err(e) = pubsub.publish(&topic, &result_msg, qos).await {
                    error!(
                        "Failed to publish invoke result for task {}: {}",
                        task_id, e
                    );
                } else {
                    info!("Published invoke result for task {}", task_id);
                }
            }
            .instrument(invoke_span),
        );

        Ok(())
    }

    #[tracing::instrument(skip(self, msg), name = "task.stop", fields(task_id))]
    async fn handle_stop_command(&self, msg: MqttMessage) -> Result<()> {
        let req: StopRequest = msg.decode()?;
        req.validate()?;

        tracing::Span::current().record("task_id", req.id.as_str());
        info!("Received stop command for task: {}", req.id);

        self.runtime.stop_app(req.id.clone()).await?;
        self.monitor.stop_monitoring(&req.id).await.ok();

        if self.running_tasks.lock().await.remove(&req.id).is_some() {
            self.metrics.tasks_running.dec();
        }

        Ok(())
    }

    async fn handle_chunk(&self, msg: MqttMessage) -> Result<()> {
        let chunk: Chunk = match msg.decode() {
            Ok(chunk) => chunk,
            Err(e) => {
                let Ok(reply) = msg.decode::<ArtifactNotModified>() else {
                    return Err(e);
                };
                if reply.not_modified {
                    self.not_modified
                        .lock()
                        .await
                        .insert(reply.app_name, (reply.digest, Instant::now()));
                    self.notify_chunk_waiters();
                }
                return Ok(());
            }
        };

        debug!(
            "Received chunk {}/{} for app '{}'",
            chunk.chunk_idx + 1,
            chunk.total_chunks,
            chunk.app_name
        );

        let mut assembly = self.chunk_assembly.lock().await;

        let state = assembly
            .entry((chunk.app_name.clone(), chunk.digest))
            .or_insert_with(|| ChunkAssemblyState::new(chunk.total_chunks));

        if state.total_chunks != chunk.total_chunks {
            warn!(
                "Chunk total_chunks mismatch for '{}': expected {}, got {}",
                chunk.app_name, state.total_chunks, chunk.total_chunks
            );
            return Err(anyhow::anyhow!(
                "Chunk total_chunks mismatch for '{}'",
                chunk.app_name
            ));
        }

        if let std::collections::btree_map::Entry::Vacant(e) = state.chunks.entry(chunk.chunk_idx) {
            e.insert(chunk.data);
            debug!(
                "Stored chunk {} for app '{}' ({}/{} chunks received)",
                chunk.chunk_idx,
                chunk.app_name,
                state.chunks.len(),
                state.total_chunks
            );
        } else {
            debug!(
                "Duplicate chunk {} for app '{}', ignoring",
                chunk.chunk_idx, chunk.app_name
            );
        }

        let complete = state.is_complete();
        drop(assembly);
        if complete {
            self.notify_chunk_waiters();
        }

        Ok(())
    }

    fn notify_chunk_waiters(&self) {
        self.chunk_ready_tx.send_modify(|version| {
            *version = version.wrapping_add(1);
        });
    }

    /// Requests an artifact, naming the version already held (if any) so the
    /// proxy can answer "not modified" instead of sending it again.
    async fn request_binary_from_registry(
        &self,
        app_name: &str,
        digest: Option<String>,
    ) -> Result<()> {
        let topic = build_topic(
            &self.config.tenant_id,
            &self.config.channel_id,
            "registry/proplet",
        );

        #[derive(serde::Serialize)]
        struct RegistryRequest {
            app_name: String,
            #[serde(skip_serializing_if = "Option::is_none")]
            digest: Option<String>,
        }

        let req = RegistryRequest {
            app_name: app_name.to_string(),
            digest,
        };
        self.pubsub.publish(&topic, &req, self.config.qos()).await?;

        debug!("Requested binary from registry for app: {}", app_name);
        Ok(())
    }

    async fn cached_artifact(&self, key: &str) -> Option<ArtifactVersion> {
        self.artifact_cache.lock().await.get(key)
    }

    /// Caches an artifact if it can be revalidated later and looks like Wasm,
    /// so that a bad download is not reused by the next attempt.
    async fn store_artifact(&self, key: &str, version: Option<String>, data: &Arc<Vec<u8>>) {
        if let Some(version) = version
            && data.starts_with(WASM_MAGIC)
        {
            self.artifact_cache.lock().await.put(
                key.to_string(),
                ArtifactVersion {
                    version,
                    data: data.clone(),
                },
            );
        }
    }

    async fn fetch_from_http(&self, url: &str) -> Result<Vec<u8>> {
        let cached = self.cached_artifact(url).await;
        let etag = cached.as_ref().map(|c| c.version.as_str());

        match (
            fetch_wasm_from_http(&self.http_client, url, etag).await?,
            cached,
        ) {
            (HttpFetch::NotModified, Some(cached)) => {
                info!("Using cached wasm artifact for {}", url);
                Ok(Arc::unwrap_or_clone(cached.data))
            }
            (HttpFetch::NotModified, None) => Err(anyhow::anyhow!(
                "unexpected HTTP 304 fetching wasm from {url}"
            )),
            (HttpFetch::Fetched { binary, etag }, _) => {
                self.metrics.wasm_fetch_bytes.inc_by(binary.len() as u64);
                let binary = Arc::new(binary);
                self.store_artifact(url, etag, &binary).await;
                Ok(Arc::unwrap_or_clone(binary))
            }
        }
    }

    async fn fetch_from_registry(&self, app_name: &str) -> Result<Vec<u8>> {
        let lock = self
            .fetch_locks
            .lock()
            .await
            .entry(app_name.to_string())
            .or_default()
            .clone();
        let _guard = lock.lock().await;

        // Chunks are broadcast, so a complete set requested by another proplet
        // may be buffered here. It may be outdated by now: keep it only as a
        // cache candidate, to be revalidated below.
        while let Some((digest, binary)) = self.take_assembled(app_name).await {
            self.store_artifact(app_name, digest, &Arc::new(binary))
                .await;
        }

        let cached = self.cached_artifact(app_name).await;
        let requested_at = Instant::now();

        info!("Requesting binary from registry: {}", app_name);
        self.request_binary_from_registry(app_name, cached.as_ref().map(|c| c.version.clone()))
            .await?;

        self.wait_for_binary(app_name, cached, requested_at).await
    }

    /// Waits until the proxy either confirms that `cached` is current or sends
    /// a complete set of chunks.
    async fn wait_for_binary(
        &self,
        app_name: &str,
        cached: Option<ArtifactVersion>,
        requested_at: Instant,
    ) -> Result<Vec<u8>> {
        let timeout = self.config.chunk_wait_timeout();
        let mut ready_rx = self.chunk_ready_tx.subscribe();

        loop {
            if let Some(cached) = &cached
                && self
                    .not_modified
                    .lock()
                    .await
                    .get(app_name)
                    .is_some_and(|(digest, at)| *digest == cached.version && *at >= requested_at)
            {
                info!("Using cached wasm artifact for {}", app_name);
                return Ok(cached.data.as_ref().clone());
            }

            if let Some((digest, binary)) = self.take_assembled(app_name).await {
                self.metrics.wasm_fetch_bytes.inc_by(binary.len() as u64);
                let binary = Arc::new(binary);
                self.store_artifact(app_name, digest, &binary).await;
                return Ok(Arc::unwrap_or_clone(binary));
            }

            // The sender lives as long as self, so changed() cannot fail here.
            let remaining = timeout.saturating_sub(requested_at.elapsed());
            if tokio::time::timeout(remaining, ready_rx.changed())
                .await
                .is_err()
            {
                return Err(anyhow::anyhow!("Timeout waiting for binary chunks"));
            }
        }
    }

    /// Removes a complete set of chunks for the app and returns its digest and
    /// contents.
    async fn take_assembled(&self, app_name: &str) -> Option<(Option<String>, Vec<u8>)> {
        let ((_, digest), state) = {
            let mut assembly = self.chunk_assembly.lock().await;
            let key = assembly
                .iter()
                .find(|((name, _), state)| name == app_name && state.is_complete())
                .map(|(key, _)| key.clone())?;
            assembly.remove_entry(&key)?
        };

        let binary = state.assemble();
        info!(
            "Assembled binary for app '{}', size: {} bytes from {} chunks",
            app_name,
            binary.len(),
            state.total_chunks
        );

        Some((digest, binary))
    }

    async fn publish_result(
        &self,
        task_id: &str,
        results: Vec<u8>,
        error: Option<String>,
    ) -> Result<()> {
        let proplet_id = self.config.entity_id.clone();
        let result_str = String::from_utf8_lossy(&results).to_string();

        let result_msg = ResultMessage {
            task_id: task_id.to_string(),
            proplet_id,
            results: result_str,
            error,
        };

        let topic = build_topic(
            &self.config.tenant_id,
            &self.config.channel_id,
            "control/proplet/results",
        );

        self.pubsub
            .publish(&topic, &result_msg, self.config.qos())
            .await?;
        Ok(())
    }

    #[allow(dead_code)]
    fn parse_http_requests_from_stderr(stderr: &str) -> Vec<HttpRequest> {
        let mut requests = Vec::new();

        for line in stderr.lines() {
            if let Some(json_str) = line.strip_prefix("MODEL_REQUEST:") {
                if let Ok(req) = serde_json::from_str::<serde_json::Value>(json_str.trim())
                    && let Some(url) = req.get("url").and_then(|u| u.as_str())
                {
                    requests.push(HttpRequest {
                        action: "get_model".to_string(),
                        url: url.to_string(),
                        data: None,
                    });
                }
            } else if let Some(json_str) = line.strip_prefix("UPDATE_REQUEST:") {
                if let Ok(req) = serde_json::from_str::<serde_json::Value>(json_str.trim())
                    && let Some(url) = req.get("url").and_then(|u| u.as_str())
                {
                    let data = req.get("data").cloned();
                    requests.push(HttpRequest {
                        action: "post_update".to_string(),
                        url: url.to_string(),
                        data,
                    });
                }
            } else if let Some(json_str) = line.strip_prefix("TASK_REQUEST:")
                && let Ok(req) = serde_json::from_str::<serde_json::Value>(json_str.trim())
                && let Some(url) = req.get("url").and_then(|u| u.as_str())
            {
                requests.push(HttpRequest {
                    action: "get_task".to_string(),
                    url: url.to_string(),
                    data: None,
                });
            }
        }

        requests
    }

    #[allow(dead_code)]
    async fn fetch_model_from_registry(&self, url: &str) -> Result<serde_json::Value> {
        info!("Fetching model from registry: {}", url);
        let response = self
            .http_client
            .get(url)
            .send()
            .await
            .context("Failed to send GET request to model registry")?;

        if !response.status().is_success() {
            return Err(anyhow::anyhow!(
                "Model registry returned error: {}",
                response.status()
            ));
        }

        let model: serde_json::Value = response
            .json()
            .await
            .context("Failed to parse model JSON from registry")?;

        info!("Successfully fetched model from registry");
        Ok(model)
    }

    #[allow(dead_code)]
    async fn post_update_to_coordinator(
        &self,
        url: &str,
        update_data: &serde_json::Value,
    ) -> Result<()> {
        info!("Posting update to coordinator: {}", url);
        let response = self
            .http_client
            .post(url)
            .json(update_data)
            .send()
            .await
            .context("Failed to send POST request to coordinator")?;

        if !response.status().is_success() {
            return Err(anyhow::anyhow!(
                "Coordinator returned error: {}",
                response.status()
            ));
        }

        info!("Successfully posted update to coordinator");
        Ok(())
    }

    #[allow(dead_code)]
    async fn get_task_from_coordinator(&self, url: &str) -> Result<serde_json::Value> {
        info!("Getting task from coordinator: {}", url);
        let response = self
            .http_client
            .get(url)
            .send()
            .await
            .context("Failed to send GET request to coordinator")?;

        if !response.status().is_success() {
            return Err(anyhow::anyhow!(
                "Coordinator returned error: {}",
                response.status()
            ));
        }

        let task: serde_json::Value = response
            .json()
            .await
            .context("Failed to parse task JSON from coordinator")?;

        info!("Successfully got task from coordinator");
        Ok(task)
    }
}

#[allow(dead_code)]
#[derive(Debug)]
struct HttpRequest {
    action: String,
    url: String,
    data: Option<serde_json::Value>,
}

fn extract_model_version_from_uri(uri: &str) -> i32 {
    if let Some(last_part) = uri.split('/').next_back() {
        if let Some(v_part) = last_part.strip_prefix("global_model_v")
            && let Ok(version) = v_part.parse::<i32>()
        {
            return version;
        }
        if let Ok(num_str) = last_part
            .chars()
            .rev()
            .take_while(|c| c.is_ascii_digit())
            .collect::<String>()
            .chars()
            .rev()
            .collect::<String>()
            .parse::<i32>()
        {
            return num_str;
        }
    }
    0
}

fn build_fl_update_envelope(
    task_id: &str,
    proplet_id: &str,
    result_str: &str,
    env: &HashMap<String, String>,
) -> serde_json::Value {
    use base64::{Engine, engine::general_purpose::STANDARD};

    let num_samples = env
        .get("FL_NUM_SAMPLES")
        .and_then(|s| s.parse::<u64>().ok())
        .unwrap_or(1);

    let update_format = env
        .get("FL_FORMAT")
        .cloned()
        .unwrap_or_else(|| "f32-delta".to_string());

    let round_id = env.get("ROUND_ID").cloned().unwrap_or_default();

    let update_b64 = STANDARD.encode(result_str.as_bytes());

    serde_json::json!({
        "task_id": task_id,
        "round_id": round_id,
        "proplet_id": proplet_id,
        "num_samples": num_samples,
        "update_b64": update_b64,
        "format": update_format,
        "metrics": {}
    })
}

fn build_http_client(ca_cert_path: Option<&str>, insecure_skip_verify: bool) -> HttpClient {
    let mut builder = HttpClient::builder().timeout(std::time::Duration::from_secs(30));

    if insecure_skip_verify {
        builder = builder.danger_accept_invalid_certs(true);
    }

    if let Some(path) = ca_cert_path {
        match std::fs::read(path) {
            Ok(pem_bytes) => match reqwest::Certificate::from_pem(&pem_bytes) {
                Ok(cert) => {
                    builder = builder.add_root_certificate(cert);
                }
                Err(e) => {
                    warn!("Failed to parse CA certificate '{}': {}", path, e);
                }
            },
            Err(e) => {
                warn!("Failed to read CA certificate '{}': {}", path, e);
            }
        }
    }

    builder.build().unwrap_or_else(|e| {
        warn!("Failed to create HTTP client, using default: {}", e);
        HttpClient::new()
    })
}

#[derive(Debug)]
enum HttpFetch {
    /// The server confirmed that the given `ETag` is still current.
    NotModified,
    Fetched {
        binary: Vec<u8>,
        etag: Option<String>,
    },
}

async fn fetch_wasm_from_http(
    client: &HttpClient,
    url: &str,
    known_etag: Option<&str>,
) -> Result<HttpFetch> {
    use futures_util::StreamExt;

    let mut request = client.get(url);
    if let Some(etag) = known_etag {
        request = request.header(reqwest::header::IF_NONE_MATCH, etag);
    }
    let response = request
        .send()
        .await
        .with_context(|| format!("Failed to connect to {}", url))?;

    let status = response.status();
    if status.is_client_error() || status.is_server_error() {
        return Err(anyhow::anyhow!(
            "HTTP {} fetching wasm from {}",
            status,
            url
        ));
    }

    if status == reqwest::StatusCode::NOT_MODIFIED {
        return Ok(HttpFetch::NotModified);
    }

    let etag = response
        .headers()
        .get(reqwest::header::ETAG)
        .and_then(|v| v.to_str().ok())
        .map(str::to_string);

    let content_type = response
        .headers()
        .get(reqwest::header::CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("");
    if !content_type.is_empty()
        && !content_type.contains("application/wasm")
        && !content_type.contains("application/octet-stream")
    {
        return Err(anyhow::anyhow!(
            "unexpected content type '{}' fetching wasm from {} (expected application/wasm or application/octet-stream)",
            content_type,
            url
        ));
    }

    if let Some(content_length) = response.content_length()
        && content_length as usize > WASM_FETCH_MAX_BYTES
    {
        return Err(anyhow::anyhow!(
            "wasm response from {} exceeds size limit ({} > {} bytes)",
            url,
            content_length,
            WASM_FETCH_MAX_BYTES
        ));
    }

    let mut binary = Vec::new();
    let mut stream = response.bytes_stream();
    while let Some(chunk) = stream.next().await {
        let chunk = chunk.with_context(|| format!("Failed to read response body from {}", url))?;
        if binary.len() + chunk.len() > WASM_FETCH_MAX_BYTES {
            return Err(anyhow::anyhow!(
                "wasm response from {} exceeds size limit ({} bytes)",
                url,
                WASM_FETCH_MAX_BYTES
            ));
        }
        binary.extend_from_slice(&chunk);
    }

    debug!("Fetched wasm from {}, size: {} bytes", url, binary.len());
    Ok(HttpFetch::Fetched { binary, etag })
}

#[cfg(test)]
mod tests {
    use super::*;
    use wiremock::matchers::method;
    use wiremock::{Mock, MockServer, ResponseTemplate};

    fn make_client() -> HttpClient {
        HttpClient::new()
    }

    #[tokio::test]
    async fn test_fetch_wasm_from_http() {
        let wasm = b"\x00asm\x01\x00\x00\x00".to_vec();

        struct Case {
            desc: &'static str,
            status: u16,
            content_type: Option<&'static str>,
            body: Vec<u8>,
            expect_ok: bool,
            expect_err_contains: Option<&'static str>,
        }

        let cases = vec![
            Case {
                desc: "200 with no content-type succeeds",
                status: 200,
                content_type: None,
                body: wasm.clone(),
                expect_ok: true,
                expect_err_contains: None,
            },
            Case {
                desc: "200 with application/wasm content-type succeeds",
                status: 200,
                content_type: Some("application/wasm"),
                body: wasm.clone(),
                expect_ok: true,
                expect_err_contains: None,
            },
            Case {
                desc: "200 with application/octet-stream content-type succeeds",
                status: 200,
                content_type: Some("application/octet-stream"),
                body: wasm.clone(),
                expect_ok: true,
                expect_err_contains: None,
            },
            Case {
                desc: "200 with text/html content-type is rejected",
                status: 200,
                content_type: Some("text/html; charset=utf-8"),
                body: b"<html>error page</html>".to_vec(),
                expect_ok: false,
                expect_err_contains: Some("content type"),
            },
            Case {
                desc: "404 not found is rejected",
                status: 404,
                content_type: None,
                body: vec![],
                expect_ok: false,
                expect_err_contains: Some("404"),
            },
            Case {
                desc: "500 server error is rejected",
                status: 500,
                content_type: None,
                body: vec![],
                expect_ok: false,
                expect_err_contains: Some("500"),
            },
            Case {
                desc: "chunked encoding without content-length succeeds",
                status: 200,
                content_type: None,
                body: wasm.clone(),
                expect_ok: true,
                expect_err_contains: None,
            },
        ];

        for c in &cases {
            let server = MockServer::start().await;
            let mut template = ResponseTemplate::new(c.status).set_body_bytes(c.body.clone());
            if let Some(ct) = c.content_type {
                template = template.insert_header("Content-Type", ct);
            }
            Mock::given(method("GET"))
                .respond_with(template)
                .mount(&server)
                .await;

            let result = fetch_wasm_from_http(&make_client(), &server.uri(), None).await;
            if c.expect_ok {
                assert!(result.is_ok(), "case '{}': expected ok", c.desc);
                let HttpFetch::Fetched { binary, .. } = result.unwrap() else {
                    panic!("case '{}': expected a body", c.desc);
                };
                assert_eq!(binary, c.body, "case '{}': body mismatch", c.desc);
            } else {
                assert!(result.is_err(), "case '{}': expected error", c.desc);
                if let Some(msg) = c.expect_err_contains {
                    assert!(
                        result.unwrap_err().to_string().contains(msg),
                        "case '{}': error should contain '{}'",
                        c.desc,
                        msg
                    );
                }
            }
        }
    }

    #[tokio::test]
    async fn test_fetch_wasm_streaming_exceeds_limit() {
        let server = MockServer::start().await;
        let over_limit_body = vec![0u8; WASM_FETCH_MAX_BYTES + 1];

        Mock::given(method("GET"))
            .respond_with(ResponseTemplate::new(200).set_body_bytes(over_limit_body))
            .mount(&server)
            .await;

        let result = fetch_wasm_from_http(&make_client(), &server.uri(), None).await;
        assert!(result.is_err());
        assert!(result.unwrap_err().to_string().contains("size limit"));
    }

    fn artifact(version: &str, data: &[u8]) -> ArtifactVersion {
        ArtifactVersion {
            version: version.to_string(),
            data: Arc::new(data.to_vec()),
        }
    }

    #[test]
    fn test_artifact_cache_lru_and_size_limit() {
        let mut cache = ArtifactCache::new(true, 8, Duration::from_secs(60));
        let (a, b, c) = (
            artifact("1", &[1; 4]),
            artifact("1", &[2; 4]),
            artifact("1", &[3; 4]),
        );
        cache.put("a".to_string(), a.clone());
        cache.put("b".to_string(), b);
        assert_eq!(cache.get("a"), Some(a.clone()));
        assert_eq!(cache.total_bytes, 8);

        // "a" was just used, so "b" is the least recently used entry and is evicted.
        cache.put("c".to_string(), c.clone());
        assert_eq!(cache.get("b"), None);
        assert_eq!(cache.get("a"), Some(a));
        assert_eq!(cache.get("c"), Some(c));
        assert_eq!(cache.total_bytes, 8);

        // Entries larger than the configured budget are not cached.
        cache.put("too-big".to_string(), artifact("1", &[0; 9]));
        assert_eq!(cache.get("too-big"), None);
        assert_eq!(cache.total_bytes, 8);
    }

    #[tokio::test]
    async fn test_artifact_cache_frees_expired_entries_without_access() {
        let mut cache = ArtifactCache::new(true, 1024, Duration::from_millis(10));
        cache.put("a".to_string(), artifact("1", &[1, 2, 3]));
        cache.remove_expired();
        assert_eq!(cache.total_bytes, 3);

        tokio::time::sleep(Duration::from_millis(25)).await;
        cache.remove_expired();
        assert_eq!(cache.total_bytes, 0);
        assert!(cache.entries.is_empty() && cache.order.is_empty());
    }

    #[test]
    fn test_artifact_cache_disabled() {
        let mut cache = ArtifactCache::new(false, 1024, Duration::from_secs(60));
        cache.put("a".to_string(), artifact("1", &[1, 2, 3]));
        assert_eq!(cache.get("a"), None);
        assert_eq!(cache.total_bytes, 0);
    }

    struct TestRuntime;

    #[async_trait::async_trait]
    impl Runtime for TestRuntime {
        async fn start_app(&self, _ctx: RuntimeContext, _config: StartConfig) -> Result<Vec<u8>> {
            Ok(Vec::new())
        }

        async fn stop_app(&self, _id: String) -> Result<()> {
            Ok(())
        }

        async fn get_pid(&self, _id: &str) -> Result<Option<u32>> {
            Ok(None)
        }
    }

    async fn make_test_service(
        mut config: PropletConfig,
    ) -> (Arc<PropletService>, rumqttc::EventLoop) {
        config.tenant_id = "tenant".to_string();
        config.channel_id = "channel".to_string();
        config.entity_id = "proplet".to_string();
        config.api_key = "key".to_string();
        config.collect_system_info = false;
        let mqtt_config = crate::mqtt::MqttConfig {
            address: "tcp://127.0.0.1:1883".to_string(),
            entity_id: "test".to_string(),
            timeout: Duration::from_secs(1),
            qos: rumqttc::QoS::AtMostOnce,
            keep_alive: Duration::from_secs(30),
            max_packet_size: 1024,
            inflight: 10,
            request_channel_capacity: 10,
            username: "user".to_string(),
            password: "pass".to_string(),
            tls_ca_cert: None,
            tls_client_cert: None,
            tls_client_key: None,
            tls_insecure_skip_verify: false,
        };
        let (pubsub, eventloop) = PubSub::new(mqtt_config).await.unwrap();
        let metrics = Arc::new(PropletMetrics::new().unwrap());
        let service = Arc::new(PropletService::new(
            config,
            pubsub,
            Arc::new(TestRuntime),
            None,
            metrics,
        ));
        // Publishing fails once the event loop is dropped, so tests keep it.
        (service, eventloop)
    }

    const V1: &[u8] = b"\0asm version one";
    const V2: &[u8] = b"\0asm version two";

    async fn send_registry_message(svc: &PropletService, message: serde_json::Value) {
        svc.handle_chunk(MqttMessage {
            topic: "m/tenant/c/channel/registry/server".to_string(),
            payload: message.to_string().into_bytes(),
            is_reconnect: false,
        })
        .await
        .unwrap();
    }

    async fn send_chunks(svc: &PropletService, digest: Option<&str>, data: &[u8]) {
        use base64::{Engine, engine::general_purpose::STANDARD};

        let (first, second) = data.split_at(data.len() / 2);
        for (idx, part) in [first, second].into_iter().enumerate() {
            let mut message = serde_json::json!({
                "app_name": "app",
                "chunk_idx": idx,
                "total_chunks": 2,
                "data": STANDARD.encode(part),
            });
            if let Some(digest) = digest {
                message["digest"] = digest.into();
            }
            send_registry_message(svc, message).await;
        }
    }

    async fn send_not_modified(svc: &PropletService, digest: &str) {
        send_registry_message(
            svc,
            serde_json::json!({"app_name": "app", "digest": digest, "not_modified": true}),
        )
        .await;
    }

    /// Starts a fetch and gives it time to send its request and start waiting.
    async fn start_fetch(svc: &Arc<PropletService>) -> tokio::task::JoinHandle<Result<Vec<u8>>> {
        let svc = svc.clone();
        let fetch = tokio::spawn(async move { svc.fetch_from_registry("app").await });
        tokio::time::sleep(Duration::from_millis(20)).await;
        fetch
    }

    async fn finish(fetch: tokio::task::JoinHandle<Result<Vec<u8>>>) -> Vec<u8> {
        tokio::time::timeout(Duration::from_millis(500), fetch)
            .await
            .expect("fetch should finish as soon as the reply arrives")
            .unwrap()
            .unwrap()
    }

    #[tokio::test]
    async fn test_registry_fetch_revalidates_cached_artifact() {
        let (svc, _eventloop) = make_test_service(PropletConfig::default()).await;

        let fetch = start_fetch(&svc).await;
        send_chunks(&svc, Some("v1"), V1).await;
        assert_eq!(finish(fetch).await, V1);

        // The cached copy is not used until the proxy confirms it.
        let fetch = start_fetch(&svc).await;
        assert!(!fetch.is_finished());
        send_not_modified(&svc, "v1").await;
        assert_eq!(finish(fetch).await, V1);

        // An earlier confirmation does not count, and a new build replaces it.
        let fetch = start_fetch(&svc).await;
        assert!(!fetch.is_finished());
        send_chunks(&svc, Some("v2"), V2).await;
        assert_eq!(finish(fetch).await, V2);
        assert_eq!(svc.cached_artifact("app").await.unwrap().version, "v2");
    }

    #[tokio::test]
    async fn test_registry_fetch_does_not_run_outdated_broadcast_chunks() {
        let (svc, _eventloop) = make_test_service(PropletConfig::default()).await;

        // Another proplet requested the old build.
        send_chunks(&svc, Some("v1"), V1).await;

        let fetch = start_fetch(&svc).await;
        assert!(!fetch.is_finished());
        send_chunks(&svc, Some("v2"), V2).await;
        assert_eq!(finish(fetch).await, V2);
    }

    #[tokio::test]
    async fn test_registry_fetch_without_digest_is_not_cached() {
        let (svc, _eventloop) = make_test_service(PropletConfig::default()).await;

        let fetch = start_fetch(&svc).await;
        send_chunks(&svc, None, V1).await;
        assert_eq!(finish(fetch).await, V1);
        assert_eq!(svc.cached_artifact("app").await, None);
    }

    #[tokio::test]
    async fn test_invalid_wasm_is_not_cached() {
        let (svc, _eventloop) = make_test_service(PropletConfig::default()).await;
        svc.store_artifact("app", Some("v1".to_string()), &Arc::new(b"oops".to_vec()))
            .await;
        assert_eq!(svc.cached_artifact("app").await, None);
    }

    #[tokio::test]
    async fn test_parallel_registry_fetches_both_finish() {
        let (svc, _eventloop) = make_test_service(PropletConfig {
            artifact_cache_enabled: false,
            ..Default::default()
        })
        .await;

        let first = start_fetch(&svc).await;
        let second = start_fetch(&svc).await;
        send_chunks(&svc, Some("v1"), V1).await;
        assert_eq!(finish(first).await, V1);

        tokio::time::sleep(Duration::from_millis(20)).await;
        send_chunks(&svc, Some("v1"), V1).await;
        assert_eq!(finish(second).await, V1);
    }

    #[tokio::test]
    async fn test_http_fetch_revalidates_with_etag() {
        use wiremock::matchers::header;

        let server = MockServer::start().await;
        let (svc, _eventloop) = make_test_service(PropletConfig::default()).await;
        let respond = |etag: &str, body: &[u8]| {
            ResponseTemplate::new(200)
                .insert_header("etag", etag)
                .set_body_bytes(body)
        };

        Mock::given(method("GET"))
            .respond_with(respond("\"1\"", V1))
            .up_to_n_times(1)
            .expect(1)
            .mount(&server)
            .await;
        assert_eq!(svc.fetch_from_http(&server.uri()).await.unwrap(), V1);

        let not_modified = Mock::given(method("GET"))
            .and(header("if-none-match", "\"1\""))
            .respond_with(ResponseTemplate::new(304))
            .expect(1)
            .mount_as_scoped(&server)
            .await;
        assert_eq!(svc.fetch_from_http(&server.uri()).await.unwrap(), V1);
        drop(not_modified);

        Mock::given(method("GET"))
            .respond_with(respond("\"2\"", V2))
            .mount(&server)
            .await;
        assert_eq!(svc.fetch_from_http(&server.uri()).await.unwrap(), V2);
    }
}
