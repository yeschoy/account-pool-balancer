use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicU8, AtomicU64, AtomicUsize, Ordering};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use bytes::Bytes;
use http::Request;
use http_body_util::{BodyExt, Full};
use hyper_util::client::legacy::Client;
use hyper_util::client::legacy::connect::HttpConnector;
use hyper_util::rt::TokioExecutor;
use rand::RngCore;
use serde::{Deserialize, Serialize};
use tokio::sync::RwLock;

pub type HttpClient = Client<HttpConnector, Full<Bytes>>;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Slot {
    Blue,
    Green,
}

impl Slot {
    pub fn as_str(self) -> &'static str {
        match self {
            Slot::Blue => "blue",
            Slot::Green => "green",
        }
    }

    pub fn other(self) -> Self {
        match self {
            Slot::Blue => Slot::Green,
            Slot::Green => Slot::Blue,
        }
    }

    fn to_u8(self) -> u8 {
        match self {
            Slot::Blue => 0,
            Slot::Green => 1,
        }
    }

    fn from_u8(v: u8) -> Self {
        if v == 1 { Slot::Green } else { Slot::Blue }
    }

    pub fn parse(s: &str) -> Option<Self> {
        match s.trim().to_ascii_lowercase().as_str() {
            "blue" => Some(Slot::Blue),
            "green" => Some(Slot::Green),
            _ => None,
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
struct PersistedState {
    active_slot: Slot,
    updated_at_unix: u64,
}

#[derive(Debug, Clone, Serialize)]
pub struct SlotHealthSnapshot {
    pub healthy: bool,
    pub consecutive_failures: u32,
    pub last_status_code: Option<u16>,
    pub last_error: Option<String>,
    pub last_checked_unix: u64,
}

impl Default for SlotHealthSnapshot {
    fn default() -> Self {
        Self {
            healthy: false,
            consecutive_failures: 0,
            last_status_code: None,
            last_error: None,
            last_checked_unix: 0,
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SlotRuntimeInfo {
    #[serde(default)]
    pub slot: String,
    #[serde(default)]
    pub revision: String,
    #[serde(default)]
    pub standby: bool,
    #[serde(default)]
    pub started_at: String,
    #[serde(default)]
    pub uptime_sec: i64,
    #[serde(default)]
    pub config_revision: i64,
    #[serde(default)]
    pub accounts: usize,
}

#[derive(Debug, Clone)]
pub struct GatewayConfig {
    pub blue_url: String,
    pub green_url: String,
    pub default_slot: Slot,
    pub state_file: Option<PathBuf>,
    pub control_token: Option<String>,
    pub auto_failover: bool,
    pub probe_interval: Duration,
    pub probe_timeout: Duration,
    pub fail_threshold: u32,
}

#[derive(Debug, Clone, Serialize)]
pub struct SlotStatus {
    pub slot: Slot,
    pub url: String,
    pub active: bool,
    pub in_flight: usize,
    pub health: SlotHealthSnapshot,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub info: Option<SlotRuntimeInfo>,
}

#[derive(Debug, Clone, Serialize)]
pub struct GatewayStatus {
    pub active_slot: Slot,
    pub standby_slot: Slot,
    pub uptime_sec: u64,
    pub auto_failover: bool,
    pub fail_threshold: u32,
    pub switch_count: u64,
    pub failover_count: u64,
    pub blue: SlotStatus,
    pub green: SlotStatus,
}

#[derive(Debug, Clone, Serialize)]
pub struct SwitchResult {
    pub previous_slot: Slot,
    pub active_slot: Slot,
    pub switched: bool,
    pub handoff_demoted_prev: bool,
    pub handoff_promoted_target: bool,
}

pub struct GatewayState {
    blue_url: String,
    green_url: String,
    state_file: Option<PathBuf>,
    control_token: Option<String>,
    active: AtomicU8,
    auto_failover: AtomicBool,
    fail_threshold: u32,
    probe_interval: Duration,
    probe_timeout: Duration,
    blue_in_flight: Arc<AtomicUsize>,
    green_in_flight: Arc<AtomicUsize>,
    blue_health: RwLock<SlotHealthSnapshot>,
    green_health: RwLock<SlotHealthSnapshot>,
    blue_info: RwLock<Option<SlotRuntimeInfo>>,
    green_info: RwLock<Option<SlotRuntimeInfo>>,
    switch_count: AtomicU64,
    failover_count: AtomicU64,
    started_at: Instant,
    probe_client: HttpClient,
}

impl GatewayState {
    pub fn new(cfg: GatewayConfig) -> Arc<Self> {
        let mut initial = cfg.default_slot;
        if let Some(ref p) = cfg.state_file {
            if let Ok(raw) = std::fs::read(p) {
                if let Ok(ps) = serde_json::from_slice::<PersistedState>(&raw) {
                    initial = ps.active_slot;
                }
            }
        }
        let mut connector = HttpConnector::new();
        connector.set_nodelay(true);
        let probe_client = Client::builder(TokioExecutor::new()).build(connector);

        Arc::new(Self {
            blue_url: cfg.blue_url.trim_end_matches('/').to_string(),
            green_url: cfg.green_url.trim_end_matches('/').to_string(),
            state_file: cfg.state_file,
            control_token: cfg.control_token.filter(|s| !s.trim().is_empty()),
            active: AtomicU8::new(initial.to_u8()),
            auto_failover: AtomicBool::new(cfg.auto_failover),
            fail_threshold: cfg.fail_threshold.max(1),
            probe_interval: cfg.probe_interval.max(Duration::from_secs(1)),
            probe_timeout: cfg.probe_timeout.max(Duration::from_millis(200)),
            blue_in_flight: Arc::new(AtomicUsize::new(0)),
            green_in_flight: Arc::new(AtomicUsize::new(0)),
            blue_health: RwLock::new(SlotHealthSnapshot::default()),
            green_health: RwLock::new(SlotHealthSnapshot::default()),
            blue_info: RwLock::new(None),
            green_info: RwLock::new(None),
            switch_count: AtomicU64::new(0),
            failover_count: AtomicU64::new(0),
            started_at: Instant::now(),
            probe_client,
        })
    }

    pub fn authorize_control(&self, peer: SocketAddr, auth_header: Option<&str>) -> bool {
        if peer.ip().is_loopback() {
            return true;
        }
        let Some(ref expected) = self.control_token else {
            return false;
        };
        let Some(raw) = auth_header else {
            return false;
        };
        let trimmed = raw.trim();
        let Some(got) = trimmed.strip_prefix("Bearer ").map(str::trim) else {
            return false;
        };
        constant_time_eq(got.as_bytes(), expected.as_bytes())
    }

    pub fn active_slot(&self) -> Slot {
        Slot::from_u8(self.active.load(Ordering::Acquire))
    }

    pub fn url_for(&self, slot: Slot) -> &str {
        match slot {
            Slot::Blue => &self.blue_url,
            Slot::Green => &self.green_url,
        }
    }

    pub fn in_flight_counter(&self, slot: Slot) -> Arc<AtomicUsize> {
        match slot {
            Slot::Blue => Arc::clone(&self.blue_in_flight),
            Slot::Green => Arc::clone(&self.green_in_flight),
        }
    }

    pub fn active_target(&self) -> (Slot, &str, Arc<AtomicUsize>) {
        let slot = self.active_slot();
        (slot, self.url_for(slot), self.in_flight_counter(slot))
    }

    pub fn set_auto_failover(&self, enabled: bool) {
        self.auto_failover.store(enabled, Ordering::Release);
    }

    async fn fetch_slot_info(&self, slot: Slot) -> Option<SlotRuntimeInfo> {
        let tok = self.control_token.as_deref()?;
        let url = format!("{}/_internal/slot-info", self.url_for(slot));
        let req = Request::builder()
            .method("GET")
            .uri(&url)
            .header(http::header::AUTHORIZATION, format!("Bearer {tok}"))
            .body(Full::new(Bytes::new()))
            .ok()?;
        let resp = tokio::time::timeout(self.probe_timeout, self.probe_client.request(req))
            .await
            .ok()?
            .ok()?;
        if !resp.status().is_success() {
            return None;
        }
        let body = resp.into_body().collect().await.ok()?.to_bytes();
        serde_json::from_slice::<SlotRuntimeInfo>(&body).ok()
    }

    async fn send_slot_handoff(&self, slot: Slot, mode: &str, timeout: Duration) -> bool {
        let Some(tok) = self.control_token.as_deref() else {
            return false;
        };
        let url = format!("{}/_internal/handoff", self.url_for(slot));
        let body = format!(r#"{{"mode":"{mode}"}}"#);
        let Ok(req) = Request::builder()
            .method("POST")
            .uri(&url)
            .header(http::header::AUTHORIZATION, format!("Bearer {tok}"))
            .header(http::header::CONTENT_TYPE, "application/json")
            .body(Full::new(Bytes::from(body)))
        else {
            return false;
        };
        match tokio::time::timeout(timeout, self.probe_client.request(req)).await {
            Ok(Ok(resp)) => resp.status().is_success(),
            _ => false,
        }
    }

    pub async fn probe_slot(&self, slot: Slot) -> Result<(), String> {
        let url = format!("{}/healthz", self.url_for(slot));
        let req = Request::builder()
            .method("GET")
            .uri(&url)
            .body(Full::new(Bytes::new()))
            .map_err(|e| format!("build probe request: {e}"))?;

        let now_unix = unix_now();
        let res = tokio::time::timeout(self.probe_timeout, self.probe_client.request(req)).await;
        let outcome = match res {
            Err(_) => Err((None, format!("probe timeout after {:?}", self.probe_timeout))),
            Ok(Err(e)) => Err((None, format!("connect/request error: {e}"))),
            Ok(Ok(resp)) => {
                let code = resp.status().as_u16();
                match resp.into_body().collect().await {
                    Err(e) => Err((Some(code), format!("read healthz body: {e}"))),
                    Ok(collected) => {
                        let body = collected.to_bytes();
                        let ok = code == 200
                            && std::str::from_utf8(&body)
                                .map(|s| s.contains("\"ok\":true"))
                                .unwrap_or(false);
                        if ok {
                            Ok(code)
                        } else {
                            Err((Some(code), format!("unhealthy response (status={code})")))
                        }
                    }
                }
            }
        };

        let lock = match slot {
            Slot::Blue => &self.blue_health,
            Slot::Green => &self.green_health,
        };
        let mut h = lock.write().await;
        h.last_checked_unix = now_unix;
        let info_lock = match slot {
            Slot::Blue => &self.blue_info,
            Slot::Green => &self.green_info,
        };
        match outcome {
            Ok(code) => {
                h.healthy = true;
                h.consecutive_failures = 0;
                h.last_status_code = Some(code);
                h.last_error = None;
                drop(h);
                let info = self.fetch_slot_info(slot).await;
                *info_lock.write().await = info;
                Ok(())
            }
            Err((code, msg)) => {
                h.healthy = false;
                h.consecutive_failures = h.consecutive_failures.saturating_add(1);
                h.last_status_code = code;
                h.last_error = Some(msg.clone());
                drop(h);
                *info_lock.write().await = None;
                Err(msg)
            }
        }
    }

    pub async fn switch_to(&self, target: Slot, skip_probe: bool) -> Result<SwitchResult, String> {
        if !skip_probe {
            self.probe_slot(target)
                .await
                .map_err(|e| format!("target slot {} failed health probe: {e}", target.as_str()))?;
        }
        let current = self.active_slot();
        let mut demoted_prev = false;
        let mut promoted_target = false;
        if current != target && self.control_token.is_some() {
            // Best-effort coordinated handoff so the outgoing slot flushes metadata
            // and freezes writes into warm standby before the incoming slot reloads
            // latest config/metadata/sessions and resumes active polling.
            demoted_prev = self
                .send_slot_handoff(current, "standby", Duration::from_secs(2))
                .await;
            promoted_target = self
                .send_slot_handoff(target, "active", Duration::from_secs(3))
                .await;
        }
        let prev = Slot::from_u8(self.active.swap(target.to_u8(), Ordering::AcqRel));
        let switched = prev != target;
        if switched {
            self.switch_count.fetch_add(1, Ordering::Relaxed);
        }
        if let Some(ref path) = self.state_file {
            persist_state(path, target)?;
        }
        if switched && self.control_token.is_some() {
            let prev_info = self.fetch_slot_info(prev).await;
            let target_info = self.fetch_slot_info(target).await;
            match prev {
                Slot::Blue => *self.blue_info.write().await = prev_info,
                Slot::Green => *self.green_info.write().await = prev_info,
            }
            match target {
                Slot::Blue => *self.blue_info.write().await = target_info,
                Slot::Green => *self.green_info.write().await = target_info,
            }
        }
        Ok(SwitchResult {
            previous_slot: prev,
            active_slot: target,
            switched,
            handoff_demoted_prev: demoted_prev,
            handoff_promoted_target: promoted_target,
        })
    }

    pub async fn status(&self) -> GatewayStatus {
        let active = self.active_slot();
        let blue_health = self.blue_health.read().await.clone();
        let green_health = self.green_health.read().await.clone();
        let blue_info = self.blue_info.read().await.clone();
        let green_info = self.green_info.read().await.clone();
        GatewayStatus {
            active_slot: active,
            standby_slot: active.other(),
            uptime_sec: self.started_at.elapsed().as_secs(),
            auto_failover: self.auto_failover.load(Ordering::Acquire),
            fail_threshold: self.fail_threshold,
            switch_count: self.switch_count.load(Ordering::Relaxed),
            failover_count: self.failover_count.load(Ordering::Relaxed),
            blue: SlotStatus {
                slot: Slot::Blue,
                url: self.blue_url.clone(),
                active: active == Slot::Blue,
                in_flight: self.blue_in_flight.load(Ordering::Relaxed),
                health: blue_health,
                info: blue_info,
            },
            green: SlotStatus {
                slot: Slot::Green,
                url: self.green_url.clone(),
                active: active == Slot::Green,
                in_flight: self.green_in_flight.load(Ordering::Relaxed),
                health: green_health,
                info: green_info,
            },
        }
    }

    pub async fn run_health_loop(self: Arc<Self>, mut shutdown: tokio::sync::watch::Receiver<bool>) {
        let mut ticker = tokio::time::interval(self.probe_interval);
        ticker.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
        loop {
            tokio::select! {
                _ = shutdown.changed() => {
                    if *shutdown.borrow() {
                        break;
                    }
                }
                _ = ticker.tick() => {
                    let _ = self.probe_slot(Slot::Blue).await;
                    let _ = self.probe_slot(Slot::Green).await;
                    if !self.auto_failover.load(Ordering::Acquire) {
                        continue;
                    }
                    let active = self.active_slot();
                    let standby = active.other();
                    let active_fails = match active {
                        Slot::Blue => self.blue_health.read().await.consecutive_failures,
                        Slot::Green => self.green_health.read().await.consecutive_failures,
                    };
                    let standby_ok = match standby {
                        Slot::Blue => self.blue_health.read().await.healthy,
                        Slot::Green => self.green_health.read().await.healthy,
                    };
                    if active_fails >= self.fail_threshold && standby_ok {
                        match self.switch_to(standby, true).await {
                            Ok(r) if r.switched => {
                                self.failover_count.fetch_add(1, Ordering::Relaxed);
                                eprintln!(
                                    "[gateway] auto-failover: {} -> {} after {} consecutive failures",
                                    r.previous_slot.as_str(),
                                    r.active_slot.as_str(),
                                    active_fails
                                );
                            }
                            Ok(_) => {}
                            Err(e) => eprintln!("[gateway] auto-failover persist error: {e}"),
                        }
                    }
                }
            }
        }
    }
}

fn persist_state(path: &Path, active_slot: Slot) -> Result<(), String> {
    if let Some(parent) = path.parent() {
        if !parent.as_os_str().is_empty() {
            std::fs::create_dir_all(parent)
                .map_err(|e| format!("create state dir {}: {e}", parent.display()))?;
        }
    }
    let body = serde_json::to_vec_pretty(&PersistedState {
        active_slot,
        updated_at_unix: unix_now(),
    })
    .map_err(|e| format!("marshal state: {e}"))?;

    let tmp = path.with_extension("json.tmp");
    #[cfg(unix)]
    {
        use std::io::Write;
        use std::os::unix::fs::OpenOptionsExt;
        let mut f = std::fs::OpenOptions::new()
            .create(true)
            .write(true)
            .truncate(true)
            .mode(0o600)
            .open(&tmp)
            .map_err(|e| format!("open {}: {e}", tmp.display()))?;
        f.write_all(&body)
            .and_then(|_| f.sync_all())
            .map_err(|e| format!("write {}: {e}", tmp.display()))?;
    }
    #[cfg(not(unix))]
    {
        std::fs::write(&tmp, &body).map_err(|e| format!("write {}: {e}", tmp.display()))?;
    }
    std::fs::rename(&tmp, path)
        .map_err(|e| format!("rename {} -> {}: {e}", tmp.display(), path.display()))
}

pub fn load_or_create_control_token(path: &Path) -> Result<String, String> {
    if let Ok(raw) = std::fs::read_to_string(path) {
        let tok = raw.trim().to_string();
        if tok.len() >= 32 {
            return Ok(tok);
        }
    }
    if let Some(parent) = path.parent() {
        if !parent.as_os_str().is_empty() {
            std::fs::create_dir_all(parent)
                .map_err(|e| format!("create token dir {}: {e}", parent.display()))?;
        }
    }
    let mut bytes = [0u8; 32];
    rand::rng().fill_bytes(&mut bytes);
    let token = hex::encode(bytes);
    let tmp = path.with_extension("token.tmp");
    #[cfg(unix)]
    {
        use std::io::Write;
        use std::os::unix::fs::OpenOptionsExt;
        let mut f = std::fs::OpenOptions::new()
            .create(true)
            .write(true)
            .truncate(true)
            .mode(0o600)
            .open(&tmp)
            .map_err(|e| format!("open {}: {e}", tmp.display()))?;
        f.write_all(token.as_bytes())
            .and_then(|_| f.write_all(b"
"))
            .and_then(|_| f.sync_all())
            .map_err(|e| format!("write {}: {e}", tmp.display()))?;
    }
    #[cfg(not(unix))]
    {
        std::fs::write(&tmp, format!("{token}
"))
            .map_err(|e| format!("write {}: {e}", tmp.display()))?;
    }
    std::fs::rename(&tmp, path)
        .map_err(|e| format!("rename {} -> {}: {e}", tmp.display(), path.display()))?;
    Ok(token)
}

fn constant_time_eq(a: &[u8], b: &[u8]) -> bool {
    if a.len() != b.len() {
        return false;
    }
    let mut diff = 0u8;
    for (x, y) in a.iter().zip(b.iter()) {
        diff |= x ^ y;
    }
    diff == 0
}

fn unix_now() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs())
        .unwrap_or(0)
}
