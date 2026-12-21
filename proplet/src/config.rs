use crate::tee_detection;
use rumqttc::QoS;
use serde::Deserialize;
use std::collections::HashMap;
use std::env;
use std::fs;
use std::path::Path;
use std::time::Duration;

const DEFAULT_CONFIG_PATH: &str = "config.toml";
const DEFAULT_CONFIG_SECTION: &str = "proplet";

fn is_truthy(s: &str) -> bool {
    s == "1"
        || s.eq_ignore_ascii_case("true")
        || s.eq_ignore_ascii_case("yes")
        || s.eq_ignore_ascii_case("on")
}

fn is_falsy(s: &str) -> bool {
    s == "0"
        || s.eq_ignore_ascii_case("false")
        || s.eq_ignore_ascii_case("no")
        || s.eq_ignore_ascii_case("off")
}

/// Configuration fields that can be loaded from TOML file
#[derive(Debug, Clone, Deserialize)]
pub struct PropletFileConfig {
    pub tenant_id: String,
    pub entity_id: String,
    pub api_key: String,
    pub channel_id: String,
}

#[derive(Debug, Clone)]
pub struct PropletConfig {
    pub log_level: String,
    pub mqtt_address: String,
    pub mqtt_timeout: u64,
    pub mqtt_qos: u8,
    pub mqtt_keep_alive: u64,
    pub mqtt_max_packet_size: usize,
    pub mqtt_inflight: u16,
    pub mqtt_request_channel_capacity: usize,
    pub mqtt_tls_ca_cert: Option<String>,
    pub mqtt_tls_client_cert: Option<String>,
    pub mqtt_tls_client_key: Option<String>,
    pub mqtt_tls_insecure_skip_verify: bool,
    pub http_tls_ca_cert: Option<String>,
    pub http_tls_insecure_skip_verify: bool,
    pub liveliness_interval: u64,
    pub metrics_interval: u64,
    pub tenant_id: String,
    pub channel_id: String,
    pub entity_id: String,
    pub api_key: String,
    pub k8s_namespace: Option<String>,
    pub external_wasm_runtime: Option<String>,
    pub enable_monitoring: bool,
    pub tee_enabled: bool,
    pub kbs_uri: Option<String>,
    pub aa_config_path: Option<String>,
    pub layer_store_path: String,
    pub pull_concurrent_limit: usize,
    pub chunk_wait_timeout: u64,
    pub artifact_cache_enabled: bool,
    pub artifact_cache_max_bytes: usize,
    pub artifact_cache_ttl: u64,
    pub module_cache_max_bytes: usize,
    pub hal_enabled: bool,
    pub http_enabled: bool,
    pub usb_enabled: bool,
    pub preopened_dirs: Vec<String>,
    pub wasi_features: Vec<String>,
    pub http_proxy_port: u16,
    pub description: Option<String>,
    pub tags: Vec<String>,
    pub location: Option<String>,
    pub collect_system_info: bool,
    pub plugin_dir: Option<String>,
    pub metrics_port: u16,
    pub metrics_enabled: bool,
    pub otel_url: Option<String>,
    pub trace_ratio: f64,
}

impl Default for PropletConfig {
    fn default() -> Self {
        Self {
            log_level: "info".to_string(),
            mqtt_address: "tcp://localhost:1883".to_string(),
            mqtt_timeout: 30,
            mqtt_qos: 2,
            mqtt_keep_alive: 30,
            mqtt_max_packet_size: 10 * 1024 * 1024, // 10MB
            mqtt_inflight: 10,
            mqtt_request_channel_capacity: 128,
            mqtt_tls_ca_cert: None,
            mqtt_tls_client_cert: None,
            mqtt_tls_client_key: None,
            mqtt_tls_insecure_skip_verify: false,
            http_tls_ca_cert: None,
            http_tls_insecure_skip_verify: false,
            liveliness_interval: 10,
            metrics_interval: 10,
            tenant_id: String::new(),
            channel_id: String::new(),
            entity_id: String::new(),
            api_key: String::new(),
            k8s_namespace: None,
            external_wasm_runtime: None,
            enable_monitoring: true,
            tee_enabled: false,
            kbs_uri: None,
            aa_config_path: None,
            layer_store_path: "/tmp/proplet/layers".to_string(),
            pull_concurrent_limit: 4,
            chunk_wait_timeout: 60,
            artifact_cache_enabled: true,
            artifact_cache_max_bytes: 32 * 1024 * 1024,
            artifact_cache_ttl: 300,
            module_cache_max_bytes: 32 * 1024 * 1024,
            hal_enabled: true,
            http_enabled: false,
            usb_enabled: false,
            preopened_dirs: Vec::new(),
            wasi_features: Vec::new(),
            http_proxy_port: 8222,
            description: None,
            tags: Vec::new(),
            location: None,
            collect_system_info: true,
            plugin_dir: None,
            metrics_port: 9092,
            metrics_enabled: true,
            otel_url: None,
            trace_ratio: 0.0,
        }
    }
}

impl PropletConfig {
    pub fn load() -> Result<Self, Box<dyn std::error::Error>> {
        let mut config = Self::from_env();

        if config.tenant_id.is_empty()
            || config.entity_id.is_empty()
            || config.api_key.is_empty()
            || config.channel_id.is_empty()
        {
            let config_path =
                env::var("PROPLET_CONFIG_FILE").unwrap_or_else(|_| DEFAULT_CONFIG_PATH.to_string());

            match fs::metadata(&config_path) {
                Ok(_) => {
                    let file_config = Self::from_file(&config_path)?;

                    if config.entity_id.is_empty() {
                        config.entity_id = file_config.entity_id;
                    }
                    if config.api_key.is_empty() {
                        config.api_key = file_config.api_key;
                    }
                    if config.channel_id.is_empty() {
                        config.channel_id = file_config.channel_id;
                    }
                    if config.tenant_id.is_empty() {
                        config.tenant_id = file_config.tenant_id;
                    }
                }
                Err(e) => {
                    return Err(format!("config file '{config_path}' not accessible: {e}").into());
                }
            }
        }

        let mut missing = Vec::new();
        if config.tenant_id.is_empty() {
            missing.push("tenant_id/PROPLET_TENANT_ID");
        }
        if config.channel_id.is_empty() {
            missing.push("channel_id/PROPLET_CHANNEL_ID");
        }
        if config.entity_id.is_empty() {
            missing.push("entity_id/PROPLET_ENTITY_ID");
        }
        if config.api_key.is_empty() {
            missing.push("api_key/PROPLET_API_KEY");
        }
        if !missing.is_empty() {
            return Err(format!(
                "missing required proplet configuration: {}",
                missing.join(", ")
            )
            .into());
        }

        {
            let tee_detection = tee_detection::detect_tee();
            config.tee_enabled = tee_detection.is_tee();

            // Detection relies on device files, /proc/cpuinfo, EFI variables
            // and kernel logs, none of which are guaranteed on every
            // confidential platform — Azure CVMs hide all of them behind a
            // paravisor. An explicit override is provided so an operator can
            // force the TEE runtime on when detection cannot see the guest.
            if let Ok(val) = env::var("PROPLET_TEE_ENABLED")
                && !val.is_empty()
            {
                let forced = is_truthy(&val);
                if forced != config.tee_enabled {
                    tracing::info!(
                        "PROPLET_TEE_ENABLED={} overrides TEE detection ({})",
                        val,
                        tee_detection.detection_method
                    );
                }
                config.tee_enabled = forced;
            }

            tracing::info!(
                "TEE detection: type={:?} method={} enabled={}",
                tee_detection.tee_type,
                tee_detection.detection_method,
                config.tee_enabled
            );

            if config.tee_enabled && config.kbs_uri.is_none() {
                return Err("KBS URI must be configured when TEE is enabled. Set PROPLET_KBS_URI environment variable.".into());
            }
        }

        Ok(config)
    }

    fn from_file<P: AsRef<Path>>(path: P) -> Result<PropletFileConfig, Box<dyn std::error::Error>> {
        let contents = fs::read_to_string(path)?;

        let config: HashMap<String, toml::Value> = toml::from_str(&contents)?;

        let section = env::var("PROPLET_CONFIG_SECTION")
            .unwrap_or_else(|_| DEFAULT_CONFIG_SECTION.to_string());

        let section_value = config
            .get(&section)
            .ok_or_else(|| format!("config section '{section}' not found in TOML file"))?;

        let proplet_config: PropletFileConfig = section_value
            .clone()
            .try_into()
            .map_err(|e| format!("failed to parse config section '{section}': {e}"))?;

        Ok(proplet_config)
    }

    pub fn from_env() -> Self {
        let mut config = Self::default();

        if let Ok(val) = env::var("PROPLET_LOG_LEVEL")
            && !val.is_empty()
        {
            config.log_level = val;
        }

        if let Ok(val) = env::var("PROPLET_MQTT_ADDRESS")
            && !val.is_empty()
        {
            config.mqtt_address = val;
        }

        if let Ok(val) = env::var("PROPLET_MQTT_TIMEOUT")
            && let Ok(timeout) = val.parse()
        {
            config.mqtt_timeout = timeout;
        }

        if let Ok(val) = env::var("PROPLET_MQTT_QOS")
            && let Ok(qos) = val.parse()
        {
            config.mqtt_qos = qos;
        }

        if let Ok(val) = env::var("PROPLET_MQTT_KEEP_ALIVE")
            && let Ok(keep_alive) = val.parse()
        {
            config.mqtt_keep_alive = keep_alive;
        }

        if let Ok(val) = env::var("PROPLET_MQTT_MAX_PACKET_SIZE")
            && let Ok(max_packet_size) = val.parse()
        {
            config.mqtt_max_packet_size = max_packet_size;
        }

        if let Ok(val) = env::var("PROPLET_MQTT_INFLIGHT")
            && let Ok(inflight) = val.parse()
        {
            config.mqtt_inflight = inflight;
        }

        if let Ok(val) = env::var("PROPLET_MQTT_REQUEST_CHANNEL_CAPACITY")
            && let Ok(capacity) = val.parse()
        {
            config.mqtt_request_channel_capacity = capacity;
        }

        if let Ok(val) = env::var("PROPLET_MQTT_TLS_CA_CERT")
            && !val.is_empty()
        {
            config.mqtt_tls_ca_cert = Some(val);
        }

        if let Ok(val) = env::var("PROPLET_MQTT_TLS_CLIENT_CERT")
            && !val.is_empty()
        {
            config.mqtt_tls_client_cert = Some(val);
        }

        if let Ok(val) = env::var("PROPLET_MQTT_TLS_CLIENT_KEY")
            && !val.is_empty()
        {
            config.mqtt_tls_client_key = Some(val);
        }

        if let Ok(val) = env::var("PROPLET_MQTT_TLS_INSECURE_SKIP_VERIFY") {
            config.mqtt_tls_insecure_skip_verify = is_truthy(&val);
        }

        if let Ok(val) = env::var("PROPLET_HTTP_TLS_CA_CERT")
            && !val.is_empty()
        {
            config.http_tls_ca_cert = Some(val);
        }

        if let Ok(val) = env::var("PROPLET_HTTP_TLS_INSECURE_SKIP_VERIFY") {
            config.http_tls_insecure_skip_verify = is_truthy(&val);
        }

        if let Ok(val) = env::var("PROPLET_LIVELINESS_INTERVAL")
            && let Ok(interval) = val.parse()
        {
            config.liveliness_interval = interval;
        }

        if let Ok(val) = env::var("PROPLET_TENANT_ID")
            && !val.is_empty()
        {
            config.tenant_id = val;
        }

        if let Ok(val) = env::var("PROPLET_CHANNEL_ID")
            && !val.is_empty()
        {
            config.channel_id = val;
        }

        if let Ok(val) = env::var("PROPLET_ENTITY_ID")
            && !val.is_empty()
        {
            config.entity_id = val;
        }

        if let Ok(val) = env::var("PROPLET_API_KEY")
            && !val.is_empty()
        {
            config.api_key = val;
        }

        if let Ok(val) = env::var("PROPLET_MANAGER_K8S_NAMESPACE")
            && !val.is_empty()
        {
            config.k8s_namespace = Some(val);
        }

        if let Ok(val) = env::var("PROPLET_EXTERNAL_WASM_RUNTIME")
            && !val.is_empty()
        {
            config.external_wasm_runtime = Some(val);
        }

        if let Ok(val) = env::var("PROPLET_METRICS_INTERVAL")
            && let Ok(interval) = val.parse()
        {
            config.metrics_interval = interval;
        }

        if let Ok(val) = env::var("PROPLET_ENABLE_MONITORING") {
            config.enable_monitoring = is_truthy(&val);
        }

        {
            if let Ok(val) = env::var("PROPLET_KBS_URI") {
                config.kbs_uri = if val.is_empty() { None } else { Some(val) };
            }

            if let Ok(val) = env::var("PROPLET_AA_CONFIG_PATH") {
                config.aa_config_path = if val.is_empty() { None } else { Some(val) };
            }

            if let Ok(val) = env::var("PROPLET_LAYER_STORE_PATH") {
                config.layer_store_path = val;
            }

            if let Ok(val) = env::var("PROPLET_PULL_CONCURRENT_LIMIT")
                && let Ok(limit) = val.parse()
            {
                config.pull_concurrent_limit = limit;
            }

            if let Ok(val) = env::var("PROPLET_CHUNK_WAIT_TIMEOUT")
                && let Ok(timeout) = val.parse()
            {
                config.chunk_wait_timeout = timeout;
            }

            if let Ok(val) = env::var("PROPLET_ARTIFACT_CACHE_ENABLED") {
                config.artifact_cache_enabled = !is_falsy(&val);
            }

            if let Ok(val) = env::var("PROPLET_ARTIFACT_CACHE_MAX_BYTES")
                && let Ok(max_bytes) = val.parse()
            {
                config.artifact_cache_max_bytes = max_bytes;
            }

            if let Ok(val) = env::var("PROPLET_ARTIFACT_CACHE_TTL")
                && let Ok(ttl) = val.parse()
            {
                config.artifact_cache_ttl = ttl;
            }

            if let Ok(val) = env::var("PROPLET_MODULE_CACHE_MAX_BYTES")
                && let Ok(max_bytes) = val.parse()
            {
                config.module_cache_max_bytes = max_bytes;
            }

            if let Ok(val) = env::var("PROPLET_HAL_ENABLED") {
                config.hal_enabled = is_truthy(&val);
            }

            if let Ok(val) = env::var("PROPLET_HTTP_ENABLED") {
                config.http_enabled = is_truthy(&val);
            }

            if let Ok(val) = env::var("PROPLET_USB_ENABLED") {
                config.usb_enabled = is_truthy(&val);
            }

            if let Ok(val) = env::var("PROPLET_HTTP_PROXY_PORT")
                && let Ok(port) = val.parse()
            {
                config.http_proxy_port = port;
            }

            if let Ok(val) = env::var("PROPLET_WASI_FEATURES") {
                config.wasi_features = val
                    .split(',')
                    .map(|s| s.trim().to_string())
                    .filter(|s| !s.is_empty())
                    .collect();
            }

            if let Ok(val) = env::var("PROPLET_DIRS") {
                config.preopened_dirs = val
                    .split(':')
                    .filter(|s| !s.is_empty())
                    .map(|s| s.to_string())
                    .collect();
            }
        }

        if let Ok(val) = env::var("PROPLET_DESCRIPTION")
            && !val.is_empty()
        {
            config.description = Some(val);
        }

        if let Ok(val) = env::var("PROPLET_TAGS")
            && !val.is_empty()
        {
            config.tags = val
                .split(',')
                .map(|s| s.trim().to_string())
                .filter(|s| !s.is_empty())
                .collect();
        }

        if let Ok(val) = env::var("PROPLET_LOCATION")
            && !val.is_empty()
        {
            config.location = Some(val);
        }

        if let Ok(val) = env::var("PROPLET_COLLECT_SYSTEM_INFO") {
            config.collect_system_info = !is_falsy(&val);
        }

        if let Ok(val) = env::var("PROPLET_PLUGIN_DIR")
            && !val.is_empty()
        {
            config.plugin_dir = Some(val);
        }

        if let Ok(val) = env::var("PROPLET_METRICS_PORT") {
            match val.parse::<u16>() {
                Ok(0) | Err(_) => eprintln!(
                    "warn: invalid PROPLET_METRICS_PORT '{}', using default {}",
                    val, config.metrics_port
                ),
                Ok(port) => config.metrics_port = port,
            }
        }

        if let Ok(val) = env::var("PROPLET_METRICS_ENABLED") {
            config.metrics_enabled = is_truthy(&val);
        }

        if let Ok(val) = env::var("PROPLET_OTEL_URL")
            && !val.is_empty()
        {
            config.otel_url = Some(val);
        }

        if let Ok(val) = env::var("PROPLET_TRACE_RATIO")
            && let Ok(ratio) = val.parse::<f64>()
        {
            config.trace_ratio = ratio.clamp(0.0, 1.0);
        }

        config
    }

    pub fn qos(&self) -> QoS {
        match self.mqtt_qos {
            0 => QoS::AtMostOnce,
            1 => QoS::AtLeastOnce,
            _ => QoS::ExactlyOnce,
        }
    }

    pub fn mqtt_timeout(&self) -> Duration {
        Duration::from_secs(self.mqtt_timeout)
    }

    pub fn mqtt_keep_alive(&self) -> Duration {
        Duration::from_secs(self.mqtt_keep_alive)
    }

    pub fn liveliness_interval(&self) -> Duration {
        Duration::from_secs(self.liveliness_interval)
    }

    pub fn metrics_interval(&self) -> Duration {
        Duration::from_secs(self.metrics_interval)
    }

    pub fn chunk_wait_timeout(&self) -> Duration {
        Duration::from_secs(self.chunk_wait_timeout)
    }

    pub fn artifact_cache_ttl(&self) -> Duration {
        Duration::from_secs(self.artifact_cache_ttl)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::env;
    use std::sync::{Mutex, OnceLock};

    static ENV_MUTEX: OnceLock<Mutex<()>> = OnceLock::new();

    fn env_lock() -> std::sync::MutexGuard<'static, ()> {
        ENV_MUTEX.get_or_init(|| Mutex::new(())).lock().unwrap()
    }

    // Since Rust 2024, mutating the process environment is `unsafe` because
    // other threads may read it concurrently. Every test that mutates the
    // environment holds `ENV_MUTEX` (via `env_lock()`) for the whole mutation,
    // and none of these tests spawn threads that read the environment, so no
    // concurrent reader can observe a partially updated value.
    fn set_env_var(key: &str, value: &str) {
        // SAFETY: calls are serialized by `ENV_MUTEX`; see comment above.
        unsafe { env::set_var(key, value) };
    }

    fn remove_env_var(key: &str) {
        // SAFETY: calls are serialized by `ENV_MUTEX`; see comment above.
        unsafe { env::remove_var(key) };
    }

    #[test]
    fn test_proplet_config_default() {
        let config = PropletConfig::default();

        assert_eq!(config.log_level, "info");
        assert_eq!(config.mqtt_address, "tcp://localhost:1883");
        assert_eq!(config.mqtt_timeout, 30);
        assert_eq!(config.mqtt_qos, 2);
        assert_eq!(config.liveliness_interval, 10);
        assert_eq!(config.chunk_wait_timeout, 60);
        assert!(config.artifact_cache_enabled);
        assert_eq!(config.artifact_cache_max_bytes, 32 * 1024 * 1024);
        assert_eq!(config.artifact_cache_ttl, 300);
        assert_eq!(config.module_cache_max_bytes, 32 * 1024 * 1024);
        assert!(config.tenant_id.is_empty());
        assert!(config.channel_id.is_empty());
        assert!(config.entity_id.is_empty());
        assert!(config.api_key.is_empty());
        assert!(config.k8s_namespace.is_none());
        assert!(config.external_wasm_runtime.is_none());

        {
            assert!(!config.tee_enabled);
            assert!(config.kbs_uri.is_none());
            assert!(config.aa_config_path.is_none());
            assert_eq!(config.layer_store_path, "/tmp/proplet/layers");
        }
    }

    #[test]
    fn test_proplet_config_qos_at_most_once() {
        let config = PropletConfig {
            mqtt_qos: 0,
            ..Default::default()
        };

        assert!(matches!(config.qos(), QoS::AtMostOnce));
    }

    #[test]
    fn test_proplet_config_qos_at_least_once() {
        let config = PropletConfig {
            mqtt_qos: 1,
            ..Default::default()
        };

        assert!(matches!(config.qos(), QoS::AtLeastOnce));
    }

    #[test]
    fn test_proplet_config_qos_exactly_once() {
        let config = PropletConfig {
            mqtt_qos: 2,
            ..Default::default()
        };

        assert!(matches!(config.qos(), QoS::ExactlyOnce));
    }

    #[test]
    fn test_proplet_config_qos_invalid_defaults_to_exactly_once() {
        let config = PropletConfig {
            mqtt_qos: 99,
            ..Default::default()
        };

        assert!(matches!(config.qos(), QoS::ExactlyOnce));
    }

    #[test]
    fn test_proplet_config_mqtt_timeout() {
        let config = PropletConfig {
            mqtt_timeout: 60,
            ..Default::default()
        };

        assert_eq!(config.mqtt_timeout(), Duration::from_secs(60));
    }

    #[test]
    fn test_proplet_config_liveliness_interval() {
        let config = PropletConfig {
            liveliness_interval: 30,
            ..Default::default()
        };

        assert_eq!(config.liveliness_interval(), Duration::from_secs(30));
    }

    #[test]
    fn test_proplet_config_from_env_log_level() {
        let _lock = env_lock();
        set_env_var("PROPLET_LOG_LEVEL", "debug");
        let config = PropletConfig::from_env();
        remove_env_var("PROPLET_LOG_LEVEL");

        assert_eq!(config.log_level, "debug");
    }

    #[test]
    fn test_proplet_config_from_env_mqtt_address() {
        let _lock = env_lock();
        set_env_var("PROPLET_MQTT_ADDRESS", "tcp://mqtt.example.com:1883");
        let config = PropletConfig::from_env();
        remove_env_var("PROPLET_MQTT_ADDRESS");

        assert_eq!(config.mqtt_address, "tcp://mqtt.example.com:1883");
    }

    #[test]
    fn test_proplet_config_from_env_mqtt_timeout() {
        let _lock = env_lock();
        set_env_var("PROPLET_MQTT_TIMEOUT", "120");
        let config = PropletConfig::from_env();
        remove_env_var("PROPLET_MQTT_TIMEOUT");

        assert_eq!(config.mqtt_timeout, 120);
    }

    #[test]
    fn test_proplet_config_from_env_mqtt_qos() {
        let _lock = env_lock();
        set_env_var("PROPLET_MQTT_QOS", "1");
        let config = PropletConfig::from_env();
        remove_env_var("PROPLET_MQTT_QOS");

        assert_eq!(config.mqtt_qos, 1);
    }

    #[test]
    fn test_proplet_config_from_env_liveliness_interval() {
        let _lock = env_lock();
        set_env_var("PROPLET_LIVELINESS_INTERVAL", "20");
        let config = PropletConfig::from_env();
        remove_env_var("PROPLET_LIVELINESS_INTERVAL");

        assert_eq!(config.liveliness_interval, 20);
    }

    #[test]
    fn test_proplet_config_from_env_tenant_id() {
        let _lock = env_lock();
        set_env_var("PROPLET_TENANT_ID", "tenant-123");
        let config = PropletConfig::from_env();
        remove_env_var("PROPLET_TENANT_ID");

        assert_eq!(config.tenant_id, "tenant-123");
    }

    #[test]
    fn test_proplet_config_from_env_channel_id() {
        let _lock = env_lock();
        set_env_var("PROPLET_CHANNEL_ID", "channel-456");
        let config = PropletConfig::from_env();
        remove_env_var("PROPLET_CHANNEL_ID");

        assert_eq!(config.channel_id, "channel-456");
    }

    #[test]
    fn test_proplet_config_from_env_entity_id() {
        let _lock = env_lock();
        set_env_var("PROPLET_ENTITY_ID", "entity-789");
        let config = PropletConfig::from_env();
        remove_env_var("PROPLET_ENTITY_ID");

        assert_eq!(config.entity_id, "entity-789");
    }

    #[test]
    fn test_proplet_config_from_env_api_key() {
        let _lock = env_lock();
        set_env_var("PROPLET_API_KEY", "secret-key");
        let config = PropletConfig::from_env();
        remove_env_var("PROPLET_API_KEY");

        assert_eq!(config.api_key, "secret-key");
    }

    #[test]
    fn test_proplet_config_from_env_k8s_namespace() {
        let _lock = env_lock();
        set_env_var("PROPLET_MANAGER_K8S_NAMESPACE", "production");
        let config = PropletConfig::from_env();
        remove_env_var("PROPLET_MANAGER_K8S_NAMESPACE");

        assert_eq!(config.k8s_namespace, Some("production".to_string()));
    }

    #[test]
    fn test_proplet_config_from_env_external_runtime() {
        let _lock = env_lock();
        set_env_var("PROPLET_EXTERNAL_WASM_RUNTIME", "/usr/local/bin/wasmtime");
        let config = PropletConfig::from_env();
        remove_env_var("PROPLET_EXTERNAL_WASM_RUNTIME");

        assert_eq!(
            config.external_wasm_runtime,
            Some("/usr/local/bin/wasmtime".to_string())
        );
    }

    #[test]
    fn test_proplet_config_from_env_benchmark_tuning() {
        let _lock = env_lock();
        set_env_var("PROPLET_CHUNK_WAIT_TIMEOUT", "5");
        set_env_var("PROPLET_ARTIFACT_CACHE_ENABLED", "false");
        set_env_var("PROPLET_ARTIFACT_CACHE_MAX_BYTES", "1048576");
        set_env_var("PROPLET_ARTIFACT_CACHE_TTL", "30");
        set_env_var("PROPLET_MODULE_CACHE_MAX_BYTES", "0");
        let config = PropletConfig::from_env();
        remove_env_var("PROPLET_CHUNK_WAIT_TIMEOUT");
        remove_env_var("PROPLET_ARTIFACT_CACHE_ENABLED");
        remove_env_var("PROPLET_ARTIFACT_CACHE_MAX_BYTES");
        remove_env_var("PROPLET_ARTIFACT_CACHE_TTL");
        remove_env_var("PROPLET_MODULE_CACHE_MAX_BYTES");

        assert_eq!(config.chunk_wait_timeout(), Duration::from_secs(5));
        assert!(!config.artifact_cache_enabled);
        assert_eq!(config.artifact_cache_max_bytes, 1_048_576);
        assert_eq!(config.artifact_cache_ttl(), Duration::from_secs(30));
        assert_eq!(config.module_cache_max_bytes, 0);
    }

    #[test]
    fn test_proplet_config_from_env_mqtt_timeout_invalid() {
        let _lock = env_lock();
        set_env_var("PROPLET_MQTT_TIMEOUT", "not-a-number");
        let config = PropletConfig::from_env();
        remove_env_var("PROPLET_MQTT_TIMEOUT");

        assert_eq!(config.mqtt_timeout, 30);
    }

    #[test]
    fn test_proplet_config_from_env_mqtt_qos_invalid() {
        let _lock = env_lock();
        set_env_var("PROPLET_MQTT_QOS", "invalid");
        let config = PropletConfig::from_env();
        remove_env_var("PROPLET_MQTT_QOS");

        assert_eq!(config.mqtt_qos, 2);
    }

    #[test]
    fn test_proplet_config_from_env_no_env_vars() {
        let _lock = env_lock();
        let vars_to_clear = vec![
            "PROPLET_LOG_LEVEL",
            "PROPLET_MQTT_ADDRESS",
            "PROPLET_MQTT_TIMEOUT",
            "PROPLET_MQTT_QOS",
            "PROPLET_LIVELINESS_INTERVAL",
            "PROPLET_TENANT_ID",
            "PROPLET_CHANNEL_ID",
            "PROPLET_ENTITY_ID",
            "PROPLET_API_KEY",
            "PROPLET_MANAGER_K8S_NAMESPACE",
            "PROPLET_EXTERNAL_WASM_RUNTIME",
            "PROPLET_CHUNK_WAIT_TIMEOUT",
            "PROPLET_ARTIFACT_CACHE_ENABLED",
            "PROPLET_ARTIFACT_CACHE_MAX_BYTES",
            "PROPLET_ARTIFACT_CACHE_TTL",
            "PROPLET_MODULE_CACHE_MAX_BYTES",
        ];

        for var in &vars_to_clear {
            remove_env_var(var);
        }

        let config = PropletConfig::from_env();

        assert_eq!(config.log_level, "info");
        assert_eq!(config.mqtt_address, "tcp://localhost:1883");
        assert_eq!(config.mqtt_timeout, 30);
    }

    #[test]
    fn test_proplet_config_timeout_conversion() {
        let config = PropletConfig {
            mqtt_timeout: 45,
            ..PropletConfig::default()
        };

        let timeout = config.mqtt_timeout();
        assert_eq!(timeout.as_secs(), 45);
    }

    #[test]
    fn test_proplet_config_liveliness_interval_conversion() {
        let config = PropletConfig {
            liveliness_interval: 15,
            ..PropletConfig::default()
        };

        let interval = config.liveliness_interval();
        assert_eq!(interval.as_secs(), 15);
    }
}
