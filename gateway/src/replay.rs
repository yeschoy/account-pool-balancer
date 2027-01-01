use std::collections::{HashMap, HashSet, VecDeque};
use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, RwLock};
use std::time::{Duration, Instant};

use bytes::Bytes;
use http::header::{AUTHORIZATION, CONTENT_LENGTH, CONTENT_TYPE, HeaderName, HeaderValue};
use http::{HeaderMap, Method, Request, Uri};
use http_body_util::{BodyExt, Full};
use hyper_util::client::legacy::Client;
use hyper_util::client::legacy::connect::HttpConnector;
use hyper_util::rt::TokioExecutor;
use rand::Rng;
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use tokio::sync::{Semaphore, mpsc};

use crate::state::{GatewayState, Slot};

const DEFAULT_MAX_BODY_BYTES: usize = 4 * 1024 * 1024;
const DEFAULT_MAX_CONCURRENCY: usize = 4;
const DEFAULT_TIMEOUT_SEC: u64 = 120;
const WORKER_QUEUE_CAP: usize = 1024;

#[derive(Debug, Clone, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ReplayConfig {
    #[serde(default)]
    pub rules: Vec<ReplayRuleConfig>,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ReplayRuleConfig {
    pub id: String,
    #[serde(default = "default_true")]
    pub enabled: bool,
    /// Pre-hashed SHA-256 hex strings of source client keys.
    #[serde(default)]
    pub source_key_hashes: Vec<String>,
    /// Optional raw source client keys; hashed immediately in memory and never exposed in status/logs.
    #[serde(default)]
    pub source_keys: Vec<String>,
    /// Optional path prefixes (e.g. "/v1/chat/completions"). Empty means all /v1/ and /v1beta/ POST paths.
    #[serde(default)]
    pub source_paths: Vec<String>,
    /// Optional source JSON "model" allowlist. Empty matches any model.
    #[serde(default)]
    pub source_models: Vec<String>,
    /// Sampling ratio in [0.0, 1.0].
    #[serde(default = "default_sample_rate")]
    pub sample_rate: f64,
    /// Max mirrored requests per minute (0 = unlimited).
    #[serde(default)]
    pub max_rpm: usize,
    /// Max concurrent in-flight mirrored requests for this rule.
    #[serde(default = "default_max_concurrency")]
    pub max_concurrency: usize,
    /// Max request body size buffered for mirroring (bytes). Larger requests bypass mirroring untouched.
    #[serde(default = "default_max_body_bytes")]
    pub max_body_bytes: usize,
    /// Timeout per mirrored request in seconds.
    #[serde(default = "default_timeout_sec")]
    pub timeout_sec: u64,
    /// Target selector: "active" | "standby" | "blue" | "green" | "url".
    #[serde(default = "default_target")]
    pub target: String,
    /// Explicit base URL when target == "url" (e.g. "http://tokenhub-balancer:8790").
    #[serde(default)]
    pub target_url: String,
    /// Header used to carry targetApiKey (default: "Authorization").
    #[serde(default = "default_auth_header")]
    pub target_auth_header: String,
    /// Prefix prepended to targetApiKey (default: "Bearer " when Authorization, "" otherwise).
    #[serde(default)]
    pub target_auth_prefix: Option<String>,
    /// Target pool downstream API key (optional: omit to keep original auth header, e.g. when mirroring to standby slot).
    #[serde(default)]
    pub target_api_key: String,
    /// Optional source-model -> target-model mapping applied to top-level JSON "model".
    #[serde(default)]
    pub model_map: HashMap<String, String>,
    /// Fallback target model if not present in model_map (empty = keep original model).
    #[serde(default)]
    pub default_target_model: String,
    /// Headers to remove from the mirrored copy (case-insensitive).
    #[serde(default)]
    pub strip_headers: Vec<String>,
    /// Extra headers to set on the mirrored copy (default adds X-APB-Replay: 1).
    #[serde(default)]
    pub extra_headers: HashMap<String, String>,
}

fn default_true() -> bool { true }
fn default_sample_rate() -> f64 { 1.0 }
fn default_max_concurrency() -> usize { DEFAULT_MAX_CONCURRENCY }
fn default_max_body_bytes() -> usize { DEFAULT_MAX_BODY_BYTES }
fn default_timeout_sec() -> u64 { DEFAULT_TIMEOUT_SEC }
fn default_target() -> String { "active".to_string() }
fn default_auth_header() -> String { "Authorization".to_string() }

#[derive(Debug, Clone)]
enum ReplayTarget {
    Active,
    Standby,
    Slot(Slot),
    Url(String),
}

impl ReplayTarget {
    fn label(&self) -> String {
        match self {
            ReplayTarget::Active => "active".to_string(),
            ReplayTarget::Standby => "standby".to_string(),
            ReplayTarget::Slot(s) => s.as_str().to_string(),
            ReplayTarget::Url(u) => u.clone(),
        }
    }
}

struct RpmWindow {
    limit: usize,
    stamps: Mutex<VecDeque<Instant>>,
}

impl RpmWindow {
    fn new(limit: usize) -> Self {
        Self {
            limit,
            stamps: Mutex::new(VecDeque::new()),
        }
    }

    fn allow(&self) -> bool {
        if self.limit == 0 {
            return true;
        }
        let now = Instant::now();
        let cutoff = now.checked_sub(Duration::from_secs(60)).unwrap_or(now);
        let mut q = self.stamps.lock().unwrap_or_else(|e| e.into_inner());
        while let Some(&front) = q.front() {
            if front < cutoff {
                q.pop_front();
            } else {
                break;
            }
        }
        if q.len() >= self.limit {
            return false;
        }
        q.push_back(now);
        true
    }
}

#[derive(Default)]
struct RuleMetrics {
    matched: AtomicU64,
    sampled: AtomicU64,
    sent: AtomicU64,
    dropped_queue: AtomicU64,
    dropped_rpm: AtomicU64,
    dropped_concurrency: AtomicU64,
    dropped_size: AtomicU64,
    status_2xx: AtomicU64,
    status_4xx: AtomicU64,
    status_5xx: AtomicU64,
    errors: AtomicU64,
    total_latency_ms: AtomicU64,
    in_flight: AtomicUsize,
}

impl RuleMetrics {
    fn snapshot(&self) -> RuleMetricsSnapshot {
        let sent = self.sent.load(Ordering::Relaxed);
        let total_ms = self.total_latency_ms.load(Ordering::Relaxed);
        let completed = self.status_2xx.load(Ordering::Relaxed)
            + self.status_4xx.load(Ordering::Relaxed)
            + self.status_5xx.load(Ordering::Relaxed);
        RuleMetricsSnapshot {
            matched: self.matched.load(Ordering::Relaxed),
            sampled: self.sampled.load(Ordering::Relaxed),
            sent,
            dropped_queue: self.dropped_queue.load(Ordering::Relaxed),
            dropped_rpm: self.dropped_rpm.load(Ordering::Relaxed),
            dropped_concurrency: self.dropped_concurrency.load(Ordering::Relaxed),
            dropped_size: self.dropped_size.load(Ordering::Relaxed),
            status_2xx: self.status_2xx.load(Ordering::Relaxed),
            status_4xx: self.status_4xx.load(Ordering::Relaxed),
            status_5xx: self.status_5xx.load(Ordering::Relaxed),
            errors: self.errors.load(Ordering::Relaxed),
            avg_latency_ms: if completed > 0 { total_ms / completed } else { 0 },
            in_flight: self.in_flight.load(Ordering::Relaxed),
        }
    }

    fn reset(&self) {
        self.matched.store(0, Ordering::Relaxed);
        self.sampled.store(0, Ordering::Relaxed);
        self.sent.store(0, Ordering::Relaxed);
        self.dropped_queue.store(0, Ordering::Relaxed);
        self.dropped_rpm.store(0, Ordering::Relaxed);
        self.dropped_concurrency.store(0, Ordering::Relaxed);
        self.dropped_size.store(0, Ordering::Relaxed);
        self.status_2xx.store(0, Ordering::Relaxed);
        self.status_4xx.store(0, Ordering::Relaxed);
        self.status_5xx.store(0, Ordering::Relaxed);
        self.errors.store(0, Ordering::Relaxed);
        self.total_latency_ms.store(0, Ordering::Relaxed);
    }
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct RuleMetricsSnapshot {
    pub matched: u64,
    pub sampled: u64,
    pub sent: u64,
    pub dropped_queue: u64,
    pub dropped_rpm: u64,
    pub dropped_concurrency: u64,
    pub dropped_size: u64,
    pub status_2xx: u64,
    pub status_4xx: u64,
    pub status_5xx: u64,
    pub errors: u64,
    pub avg_latency_ms: u64,
    pub in_flight: usize,
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct RuleStatusSnapshot {
    pub id: String,
    pub enabled: bool,
    pub source_key_hash_prefixes: Vec<String>,
    pub source_paths: Vec<String>,
    pub source_models: Vec<String>,
    pub sample_rate: f64,
    pub max_rpm: usize,
    pub max_concurrency: usize,
    pub max_body_bytes: usize,
    pub timeout_sec: u64,
    pub target: String,
    pub has_target_api_key: bool,
    pub target_auth_header: String,
    pub model_map: HashMap<String, String>,
    pub default_target_model: String,
    pub metrics: RuleMetricsSnapshot,
}

struct CompiledRule {
    id: String,
    enabled: bool,
    source_key_hashes: HashSet<String>,
    source_paths: Vec<String>,
    source_models: HashSet<String>,
    sample_rate: f64,
    rpm: RpmWindow,
    max_concurrency: usize,
    sem: Arc<Semaphore>,
    max_body_bytes: usize,
    timeout: Duration,
    target: ReplayTarget,
    target_auth_header: HeaderName,
    target_auth_value: Option<HeaderValue>,
    model_map: HashMap<String, String>,
    default_target_model: String,
    strip_headers: HashSet<String>,
    extra_headers: Vec<(HeaderName, HeaderValue)>,
    metrics: Arc<RuleMetrics>,
}

impl CompiledRule {
    fn compile(cfg: ReplayRuleConfig) -> Result<Arc<Self>, String> {
        let id = cfg.id.trim().to_string();
        if id.is_empty() {
            return Err("replay rule id must not be empty".to_string());
        }
        let mut hashes = HashSet::new();
        for h in cfg.source_key_hashes {
            let clean = h.trim().to_ascii_lowercase();
            if !clean.is_empty() {
                hashes.insert(clean);
            }
        }
        for raw in cfg.source_keys {
            let trimmed = raw.trim();
            if !trimmed.is_empty() {
                hashes.insert(hash_key(trimmed));
            }
        }
        let source_paths: Vec<String> = cfg
            .source_paths
            .into_iter()
            .map(|p| p.trim().to_string())
            .filter(|p| !p.is_empty())
            .collect();
        let source_models: HashSet<String> = cfg
            .source_models
            .into_iter()
            .map(|m| m.trim().to_string())
            .filter(|m| !m.is_empty())
            .collect();

        let target = match cfg.target.trim().to_ascii_lowercase().as_str() {
            "" | "active" => ReplayTarget::Active,
            "standby" => ReplayTarget::Standby,
            "blue" => ReplayTarget::Slot(Slot::Blue),
            "green" => ReplayTarget::Slot(Slot::Green),
            "url" => {
                let u = cfg.target_url.trim().trim_end_matches('/').to_string();
                if !u.starts_with("http://") {
                    return Err(format!(
                        "rule '{id}': targetUrl must start with http:// (got '{u}')"
                    ));
                }
                ReplayTarget::Url(u)
            }
            other => {
                if other.starts_with("http://") {
                    ReplayTarget::Url(cfg.target.trim().trim_end_matches('/').to_string())
                } else {
                    return Err(format!("rule '{id}': unsupported target '{other}'"));
                }
            }
        };

        let header_name_str = if cfg.target_auth_header.trim().is_empty() {
            "Authorization"
        } else {
            cfg.target_auth_header.trim()
        };
        let target_auth_header = HeaderName::from_bytes(header_name_str.as_bytes())
            .map_err(|e| format!("rule '{id}': invalid targetAuthHeader '{header_name_str}': {e}"))?;

        let target_auth_value = if !cfg.target_api_key.trim().is_empty() {
            let prefix = match cfg.target_auth_prefix {
                Some(p) => p,
                None if target_auth_header == AUTHORIZATION => "Bearer ".to_string(),
                None => String::new(),
            };
            let full = format!("{prefix}{}", cfg.target_api_key.trim());
            let val = HeaderValue::from_str(&full)
                .map_err(|e| format!("rule '{id}': invalid targetApiKey header value: {e}"))?;
            Some(val)
        } else {
            None
        };

        let strip_headers: HashSet<String> = cfg
            .strip_headers
            .into_iter()
            .map(|h| h.trim().to_ascii_lowercase())
            .filter(|h| !h.is_empty())
            .collect();

        let mut extra_headers = Vec::new();
        let mut has_replay_marker = false;
        for (k, v) in cfg.extra_headers {
            let name = HeaderName::from_bytes(k.trim().as_bytes())
                .map_err(|e| format!("rule '{id}': invalid extraHeader name '{k}': {e}"))?;
            if name.as_str().eq_ignore_ascii_case("x-apb-replay") {
                has_replay_marker = true;
            }
            let val = HeaderValue::from_str(v.trim())
                .map_err(|e| format!("rule '{id}': invalid extraHeader value for '{k}': {e}"))?;
            extra_headers.push((name, val));
        }
        if !has_replay_marker {
            extra_headers.push((
                HeaderName::from_static("x-apb-replay"),
                HeaderValue::from_static("1"),
            ));
        }

        let max_concurrency = cfg.max_concurrency.clamp(1, 256);
        let max_body_bytes = if cfg.max_body_bytes == 0 {
            DEFAULT_MAX_BODY_BYTES
        } else {
            cfg.max_body_bytes.min(32 * 1024 * 1024)
        };
        let timeout = Duration::from_secs(if cfg.timeout_sec == 0 {
            DEFAULT_TIMEOUT_SEC
        } else {
            cfg.timeout_sec.clamp(1, 600)
        });

        Ok(Arc::new(Self {
            id,
            enabled: cfg.enabled,
            source_key_hashes: hashes,
            source_paths,
            source_models,
            sample_rate: cfg.sample_rate.clamp(0.0, 1.0),
            rpm: RpmWindow::new(cfg.max_rpm),
            max_concurrency,
            sem: Arc::new(Semaphore::new(max_concurrency)),
            max_body_bytes,
            timeout,
            target,
            target_auth_header,
            target_auth_value,
            model_map: cfg.model_map,
            default_target_model: cfg.default_target_model.trim().to_string(),
            strip_headers,
            extra_headers,
            metrics: Arc::new(RuleMetrics::default()),
        }))
    }

    fn matches_preflight(&self, path: &str, key_hash: Option<&str>) -> bool {
        if !self.enabled || self.sample_rate <= 0.0 {
            return false;
        }
        if !self.source_paths.is_empty() {
            if !self.source_paths.iter().any(|p| path.starts_with(p)) {
                return false;
            }
        } else if !path.starts_with("/v1/") && !path.starts_with("/v1beta/") {
            return false;
        }
        if !self.source_key_hashes.is_empty() {
            match key_hash {
                Some(h) if self.source_key_hashes.contains(h) => {}
                _ => return false,
            }
        }
        true
    }

    fn status_snapshot(&self) -> RuleStatusSnapshot {
        let mut prefixes: Vec<String> = self
            .source_key_hashes
            .iter()
            .map(|h| h.chars().take(12).collect())
            .collect();
        prefixes.sort();
        let mut models: Vec<String> = self.source_models.iter().cloned().collect();
        models.sort();
        RuleStatusSnapshot {
            id: self.id.clone(),
            enabled: self.enabled,
            source_key_hash_prefixes: prefixes,
            source_paths: self.source_paths.clone(),
            source_models: models,
            sample_rate: self.sample_rate,
            max_rpm: self.rpm.limit,
            max_concurrency: self.max_concurrency,
            max_body_bytes: self.max_body_bytes,
            timeout_sec: self.timeout.as_secs(),
            target: self.target.label(),
            has_target_api_key: self.target_auth_value.is_some(),
            target_auth_header: self.target_auth_header.as_str().to_string(),
            model_map: self.model_map.clone(),
            default_target_model: self.default_target_model.clone(),
            metrics: self.metrics.snapshot(),
        }
    }
}

pub struct PreflightMatch {
    rules: Vec<Arc<CompiledRule>>,
    pub max_body_bytes: usize,
}

impl PreflightMatch {
    pub fn record_dropped_size(&self) {
        for r in &self.rules {
            r.metrics.dropped_size.fetch_add(1, Ordering::Relaxed);
        }
    }
}

struct ReplayTask {
    rule: Arc<CompiledRule>,
    method: Method,
    path_and_query: String,
    headers: HeaderMap,
    body: Bytes,
}

pub struct ReplayEngine {
    rules_path: Option<PathBuf>,
    rules: RwLock<Arc<Vec<Arc<CompiledRule>>>>,
    tx: mpsc::Sender<ReplayTask>,
}

impl ReplayEngine {
    pub fn new(
        rules_path: Option<PathBuf>,
        initial: ReplayConfig,
        gw_state: Arc<GatewayState>,
    ) -> Result<Arc<Self>, String> {
        let compiled = compile_rules(initial)?;
        let (tx, rx) = mpsc::channel::<ReplayTask>(WORKER_QUEUE_CAP);

        let mut connector = HttpConnector::new();
        connector.set_nodelay(true);
        let client: Client<HttpConnector, Full<Bytes>> =
            Client::builder(TokioExecutor::new()).build(connector);

        tokio::spawn(run_dispatcher(rx, gw_state, client));

        Ok(Arc::new(Self {
            rules_path,
            rules: RwLock::new(Arc::new(compiled)),
            tx,
        }))
    }

    pub fn load_file(path: &PathBuf) -> Result<ReplayConfig, String> {
        match std::fs::read(path) {
            Ok(raw) => serde_json::from_slice(&raw)
                .map_err(|e| format!("parse replay rules {}: {e}", path.display())),
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(ReplayConfig::default()),
            Err(e) => Err(format!("read replay rules {}: {e}", path.display())),
        }
    }

    pub fn reload_from_disk(&self) -> Result<usize, String> {
        let Some(ref path) = self.rules_path else {
            return Ok(self.rules.read().unwrap().len());
        };
        let cfg = Self::load_file(path)?;
        self.replace_config(cfg)
    }

    pub fn replace_config(&self, cfg: ReplayConfig) -> Result<usize, String> {
        let compiled = compile_rules(cfg)?;
        let count = compiled.len();
        let mut guard = self.rules.write().unwrap_or_else(|e| e.into_inner());
        *guard = Arc::new(compiled);
        Ok(count)
    }

    pub fn status_snapshots(&self) -> Vec<RuleStatusSnapshot> {
        let rules = Arc::clone(&self.rules.read().unwrap_or_else(|e| e.into_inner()));
        rules.iter().map(|r| r.status_snapshot()).collect()
    }

    pub fn reset_stats(&self) {
        let rules = Arc::clone(&self.rules.read().unwrap_or_else(|e| e.into_inner()));
        for r in rules.iter() {
            r.metrics.reset();
        }
    }

    /// Fast preflight check before reading request body.
    /// Avoids buffering when no rule matches or when the request is already a replay loop.
    pub fn preflight(&self, method: &Method, path: &str, headers: &HeaderMap) -> Option<PreflightMatch> {
        if method != Method::POST {
            return None;
        }
        // Prevent infinite replay loops when target == "active" or chained gateways.
        if headers.contains_key("x-apb-replay") {
            return None;
        }
        let rules = Arc::clone(&self.rules.read().unwrap_or_else(|e| e.into_inner()));
        if rules.is_empty() {
            return None;
        }
        let key_hash = extract_client_key_hash(headers);
        let mut matched = Vec::new();
        let mut max_body = 0usize;
        for r in rules.iter() {
            if r.matches_preflight(path, key_hash.as_deref()) {
                if r.max_body_bytes > max_body {
                    max_body = r.max_body_bytes;
                }
                matched.push(Arc::clone(r));
            }
        }
        if matched.is_empty() {
            None
        } else {
            Some(PreflightMatch {
                rules: matched,
                max_body_bytes: max_body,
            })
        }
    }

    /// Non-blocking dispatch of mirrored request copies for matched rules.
    pub fn dispatch(
        &self,
        preflight: PreflightMatch,
        method: Method,
        path_and_query: String,
        headers: HeaderMap,
        body: Bytes,
    ) {
        let parsed_model = extract_json_model(&body);
        let mut rng = rand::rng();

        for rule in preflight.rules {
            if body.len() > rule.max_body_bytes {
                rule.metrics.dropped_size.fetch_add(1, Ordering::Relaxed);
                continue;
            }
            if !rule.source_models.is_empty() {
                match parsed_model.as_deref() {
                    Some(m) if rule.source_models.contains(m) => {}
                    _ => continue,
                }
            }
            rule.metrics.matched.fetch_add(1, Ordering::Relaxed);

            if rule.sample_rate < 1.0 && rng.random::<f64>() >= rule.sample_rate {
                continue;
            }
            rule.metrics.sampled.fetch_add(1, Ordering::Relaxed);

            if !rule.rpm.allow() {
                rule.metrics.dropped_rpm.fetch_add(1, Ordering::Relaxed);
                continue;
            }

            let task = ReplayTask {
                rule: Arc::clone(&rule),
                method: method.clone(),
                path_and_query: path_and_query.clone(),
                headers: headers.clone(),
                body: body.clone(),
            };
            if self.tx.try_send(task).is_err() {
                rule.metrics.dropped_queue.fetch_add(1, Ordering::Relaxed);
            }
        }
    }
}

fn compile_rules(cfg: ReplayConfig) -> Result<Vec<Arc<CompiledRule>>, String> {
    let mut seen = HashSet::new();
    let mut out = Vec::with_capacity(cfg.rules.len());
    for r in cfg.rules {
        let c = CompiledRule::compile(r)?;
        if !seen.insert(c.id.clone()) {
            return Err(format!("duplicate replay rule id '{}'", c.id));
        }
        out.push(c);
    }
    Ok(out)
}

async fn run_dispatcher(
    mut rx: mpsc::Receiver<ReplayTask>,
    gw_state: Arc<GatewayState>,
    client: Client<HttpConnector, Full<Bytes>>,
) {
    while let Some(task) = rx.recv().await {
        let Ok(permit) = Arc::clone(&task.rule.sem).try_acquire_owned() else {
            task.rule
                .metrics
                .dropped_concurrency
                .fetch_add(1, Ordering::Relaxed);
            continue;
        };
        let state = Arc::clone(&gw_state);
        let cli = client.clone();
        tokio::spawn(async move {
            let _permit = permit;
            execute_replay(task, state, cli).await;
        });
    }
}

async fn execute_replay(
    task: ReplayTask,
    gw_state: Arc<GatewayState>,
    client: Client<HttpConnector, Full<Bytes>>,
) {
    let rule = task.rule;
    rule.metrics.in_flight.fetch_add(1, Ordering::Relaxed);
    rule.metrics.sent.fetch_add(1, Ordering::Relaxed);
    let started = Instant::now();

    let base_url = match &rule.target {
        ReplayTarget::Active => gw_state.url_for(gw_state.active_slot()).to_string(),
        ReplayTarget::Standby => gw_state.url_for(gw_state.active_slot().other()).to_string(),
        ReplayTarget::Slot(s) => gw_state.url_for(*s).to_string(),
        ReplayTarget::Url(u) => u.clone(),
    };
    let full_uri = format!("{base_url}{}", task.path_and_query);
    let uri = match full_uri.parse::<Uri>() {
        Ok(u) => u,
        Err(_) => {
            rule.metrics.errors.fetch_add(1, Ordering::Relaxed);
            rule.metrics.in_flight.fetch_sub(1, Ordering::Relaxed);
            return;
        }
    };

    let body = rewrite_json_model(&task.body, &rule.model_map, &rule.default_target_model);

    let mut req_builder = Request::builder().method(task.method).uri(uri);
    if let Some(hdrs) = req_builder.headers_mut() {
        for (name, val) in &task.headers {
            let lower = name.as_str().to_ascii_lowercase();
            if is_hop_by_hop(&lower)
                || lower == "host"
                || lower == "content-length"
                || rule.strip_headers.contains(&lower)
            {
                continue;
            }
            if rule.target_auth_value.is_some()
                && (lower == "authorization" || lower == "x-api-key" || lower == "x-goog-api-key")
            {
                continue;
            }
            hdrs.append(name.clone(), val.clone());
        }
        if let Some(ref auth_val) = rule.target_auth_value {
            hdrs.insert(rule.target_auth_header.clone(), auth_val.clone());
        }
        for (k, v) in &rule.extra_headers {
            hdrs.insert(k.clone(), v.clone());
        }
        if let Ok(len_val) = HeaderValue::from_str(&body.len().to_string()) {
            hdrs.insert(CONTENT_LENGTH, len_val);
        }
        if !hdrs.contains_key(CONTENT_TYPE) {
            hdrs.insert(CONTENT_TYPE, HeaderValue::from_static("application/json"));
        }
    }

    let req = match req_builder.body(Full::new(body)) {
        Ok(r) => r,
        Err(_) => {
            rule.metrics.errors.fetch_add(1, Ordering::Relaxed);
            rule.metrics.in_flight.fetch_sub(1, Ordering::Relaxed);
            return;
        }
    };

    let res = tokio::time::timeout(rule.timeout, async {
        let resp = client.request(req).await.map_err(|e| e.to_string())?;
        let status = resp.status().as_u16();
        // Drain response body completely so the keep-alive connection can be reused cleanly.
        let mut body = resp.into_body();
        while let Some(frame) = body.frame().await {
            if frame.is_err() {
                break;
            }
        }
        Ok::<u16, String>(status)
    })
    .await;

    let elapsed_ms = started.elapsed().as_millis() as u64;
    match res {
        Ok(Ok(status)) => {
            rule.metrics
                .total_latency_ms
                .fetch_add(elapsed_ms, Ordering::Relaxed);
            match status {
                200..=299 => {
                    rule.metrics.status_2xx.fetch_add(1, Ordering::Relaxed);
                }
                400..=499 => {
                    rule.metrics.status_4xx.fetch_add(1, Ordering::Relaxed);
                }
                _ => {
                    rule.metrics.status_5xx.fetch_add(1, Ordering::Relaxed);
                }
            }
        }
        _ => {
            rule.metrics.errors.fetch_add(1, Ordering::Relaxed);
        }
    }
    rule.metrics.in_flight.fetch_sub(1, Ordering::Relaxed);
}

pub fn hash_key(raw: &str) -> String {
    let mut h = Sha256::new();
    h.update(raw.as_bytes());
    hex::encode(h.finalize())
}

/// Extracts the downstream client API key using the exact same header priority
/// as internal/server/proxy.go:clientKeyFrom, returning only its SHA-256 hex digest.
pub fn extract_client_key_hash(headers: &HeaderMap) -> Option<String> {
    if let Some(v) = headers.get(AUTHORIZATION).and_then(|v| v.to_str().ok()) {
        if v.len() > 7 && v[..7].eq_ignore_ascii_case("bearer ") {
            let token = v[7..].trim();
            if !token.is_empty() {
                return Some(hash_key(token));
            }
        }
    }
    if let Some(v) = headers.get("x-api-key").and_then(|v| v.to_str().ok()) {
        let token = v.trim();
        if !token.is_empty() {
            return Some(hash_key(token));
        }
    }
    if let Some(v) = headers.get("x-goog-api-key").and_then(|v| v.to_str().ok()) {
        let token = v.trim();
        if !token.is_empty() {
            return Some(hash_key(token));
        }
    }
    None
}

fn extract_json_model(body: &[u8]) -> Option<String> {
    #[derive(Deserialize)]
    struct ModelOnly {
        model: Option<String>,
    }
    serde_json::from_slice::<ModelOnly>(body)
        .ok()
        .and_then(|m| m.model)
}

fn rewrite_json_model(
    body: &Bytes,
    model_map: &HashMap<String, String>,
    default_target: &str,
) -> Bytes {
    if model_map.is_empty() && default_target.is_empty() {
        return body.clone();
    }
    let Ok(mut obj) = serde_json::from_slice::<serde_json::Map<String, serde_json::Value>>(body)
    else {
        return body.clone();
    };
    let current = obj
        .get("model")
        .and_then(|v| v.as_str())
        .map(|s| s.to_string());
    let replacement = match current {
        Some(ref m) => model_map
            .get(m)
            .cloned()
            .or_else(|| {
                if default_target.is_empty() {
                    None
                } else {
                    Some(default_target.to_string())
                }
            }),
        None => None,
    };
    if let Some(new_model) = replacement {
        obj.insert("model".to_string(), serde_json::Value::String(new_model));
        if let Ok(encoded) = serde_json::to_vec(&obj) {
            return Bytes::from(encoded);
        }
    }
    body.clone()
}

pub fn is_hop_by_hop(lower_name: &str) -> bool {
    matches!(
        lower_name,
        "connection"
            | "keep-alive"
            | "proxy-authenticate"
            | "proxy-authorization"
            | "te"
            | "trailers"
            | "transfer-encoding"
            | "upgrade"
    )
}
