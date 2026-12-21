use std::collections::HashMap;
use std::time::Duration;
use tokio::time::Instant;
use tracing::info;

#[derive(Debug)]
struct Entry<V> {
    value: V,
    size: usize,
    last_used: Instant,
}

/// In-memory cache bounded by total size. The least recently used entries are
/// evicted first, and entries unused for longer than the TTL expire.
#[derive(Debug)]
pub struct LruCache<V> {
    name: &'static str,
    max_bytes: usize,
    ttl: Duration,
    entries: HashMap<String, Entry<V>>,
    total_bytes: usize,
}

impl<V: Clone> LruCache<V> {
    /// A `max_bytes` of zero disables the cache; a zero `ttl` disables expiry.
    pub fn new(name: &'static str, max_bytes: usize, ttl: Duration) -> Self {
        Self {
            name,
            max_bytes,
            ttl,
            entries: HashMap::new(),
            total_bytes: 0,
        }
    }

    pub fn is_enabled(&self) -> bool {
        self.max_bytes > 0
    }

    fn is_expired(&self, entry: &Entry<V>) -> bool {
        !self.ttl.is_zero() && entry.last_used.elapsed() > self.ttl
    }

    fn remove(&mut self, key: &str) {
        if let Some(entry) = self.entries.remove(key) {
            self.total_bytes -= entry.size;
        }
    }

    pub fn get(&mut self, key: &str) -> Option<V> {
        if self.is_expired(self.entries.get(key)?) {
            self.remove(key);
            return None;
        }
        let entry = self.entries.get_mut(key)?;
        entry.last_used = Instant::now();
        Some(entry.value.clone())
    }

    /// Frees expired entries, which would otherwise stay in memory until their
    /// key is requested again.
    pub fn remove_expired(&mut self) {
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

    pub fn put(&mut self, key: String, value: V, size: usize) {
        if !self.is_enabled() {
            return;
        }
        self.remove(&key);
        if size > self.max_bytes {
            info!(
                "Not caching {} '{}': {} bytes exceeds the {} byte limit",
                self.name, key, size, self.max_bytes
            );
            return;
        }
        while self.total_bytes + size > self.max_bytes {
            let Some(oldest) = self
                .entries
                .iter()
                .min_by_key(|(_, entry)| entry.last_used)
                .map(|(key, _)| key.clone())
            else {
                break;
            };
            self.remove(&oldest);
        }
        self.total_bytes += size;
        self.entries.insert(
            key,
            Entry {
                value,
                size,
                last_used: Instant::now(),
            },
        );
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_evicts_least_recently_used_within_size_limit() {
        let mut cache = LruCache::new("test", 8, Duration::from_secs(60));
        cache.put("a".to_string(), 1, 4);
        cache.put("b".to_string(), 2, 4);
        assert_eq!(cache.get("a"), Some(1));

        cache.put("c".to_string(), 3, 4);
        assert_eq!(cache.get("b"), None);
        assert_eq!(cache.get("a"), Some(1));
        assert_eq!(cache.get("c"), Some(3));
        assert_eq!(cache.total_bytes, 8);

        // An oversized value is not cached and evicts nothing.
        cache.put("too-big".to_string(), 4, 9);
        assert_eq!(cache.get("too-big"), None);
        assert_eq!(cache.total_bytes, 8);

        // Replacing a value does not count it twice.
        cache.put("a".to_string(), 5, 2);
        assert_eq!(cache.get("a"), Some(5));
        assert_eq!(cache.total_bytes, 6);
    }

    #[tokio::test(start_paused = true)]
    async fn test_expires_unused_entries() {
        let mut cache = LruCache::new("test", 8, Duration::from_secs(10));
        cache.put("used".to_string(), 1, 4);
        cache.put("idle".to_string(), 2, 4);

        tokio::time::advance(Duration::from_secs(6)).await;
        assert_eq!(cache.get("used"), Some(1));
        tokio::time::advance(Duration::from_secs(6)).await;

        cache.remove_expired();
        assert_eq!(cache.total_bytes, 4);
        assert_eq!(cache.get("used"), Some(1));

        tokio::time::advance(Duration::from_secs(11)).await;
        assert_eq!(cache.get("used"), None);
        assert_eq!(cache.total_bytes, 0);
    }

    #[test]
    fn test_zero_limit_disables_cache() {
        let mut cache = LruCache::new("test", 0, Duration::from_secs(60));
        cache.put("a".to_string(), 1, 0);
        assert_eq!(cache.get("a"), None);
    }
}
