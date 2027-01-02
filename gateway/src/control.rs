use std::net::SocketAddr;
use std::sync::Arc;

use bytes::Bytes;
use http::header::AUTHORIZATION;
use http::{Method, Request, Response, StatusCode};
use http_body_util::{BodyExt, Full};
use hyper::body::Incoming;
use serde::{Deserialize, Serialize};

use crate::replay::{ReplayEngine, ReplayRuleUpsert};
use crate::state::{GatewayState, Slot};

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct SwitchRequest {
    slot: String,
    #[serde(default)]
    skip_probe: bool,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct FailoverRequest {
    enabled: bool,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct ToggleRuleRequest {
    id: String,
    enabled: bool,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct DeleteRuleRequest {
    id: String,
}

pub async fn handle_control(
    req: Request<Incoming>,
    peer_addr: SocketAddr,
    state: Arc<GatewayState>,
    replay: Arc<ReplayEngine>,
) -> Result<Response<Full<Bytes>>, std::convert::Infallible> {
    let auth_hdr = req
        .headers()
        .get(AUTHORIZATION)
        .and_then(|v| v.to_str().ok());
    if !state.authorize_control(peer_addr, auth_hdr) {
        return Ok(err_resp(StatusCode::UNAUTHORIZED, "unauthorized"));
    }
    let method = req.method().clone();
    let path = req.uri().path().to_string();

    let resp = match (method, path.as_str()) {
        (Method::GET, "/_gateway/healthz") => {
            json_resp(StatusCode::OK, &serde_json::json!({"ok": true}))
        }
        (Method::GET, "/_gateway/status") => {
            let st = state.status().await;
            json_resp(StatusCode::OK, &st)
        }
        (Method::POST, "/_gateway/switch") => {
            let body = match collect_limited(req.into_body(), 64 * 1024).await {
                Ok(b) => b,
                Err(e) => return Ok(err_resp(StatusCode::BAD_REQUEST, &e)),
            };
            let parsed: SwitchRequest = match serde_json::from_slice(&body) {
                Ok(v) => v,
                Err(e) => return Ok(err_resp(StatusCode::BAD_REQUEST, &format!("invalid json: {e}"))),
            };
            let Some(slot) = Slot::parse(&parsed.slot) else {
                return Ok(err_resp(
                    StatusCode::BAD_REQUEST,
                    "slot must be 'blue' or 'green'",
                ));
            };
            match state.switch_to(slot, parsed.skip_probe).await {
                Ok(res) => json_resp(StatusCode::OK, &res),
                Err(e) => err_resp(StatusCode::CONFLICT, &e),
            }
        }
        (Method::POST, "/_gateway/auto-failover") => {
            let body = match collect_limited(req.into_body(), 16 * 1024).await {
                Ok(b) => b,
                Err(e) => return Ok(err_resp(StatusCode::BAD_REQUEST, &e)),
            };
            let parsed: FailoverRequest = match serde_json::from_slice(&body) {
                Ok(v) => v,
                Err(e) => return Ok(err_resp(StatusCode::BAD_REQUEST, &format!("invalid json: {e}"))),
            };
            state.set_auto_failover(parsed.enabled);
            json_resp(
                StatusCode::OK,
                &serde_json::json!({"ok": true, "auto_failover": parsed.enabled}),
            )
        }
        (Method::GET, "/_gateway/replay/rules") => {
            let rules = replay.status_snapshots();
            json_resp(StatusCode::OK, &serde_json::json!({"rules": rules}))
        }
        (Method::POST, "/_gateway/replay/rules") => {
            let body = match collect_limited(req.into_body(), 256 * 1024).await {
                Ok(b) => b,
                Err(e) => return Ok(err_resp(StatusCode::BAD_REQUEST, &e)),
            };
            let parsed: ReplayRuleUpsert = match serde_json::from_slice(&body) {
                Ok(v) => v,
                Err(e) => return Ok(err_resp(StatusCode::BAD_REQUEST, &format!("invalid json: {e}"))),
            };
            match replay.upsert_rule(parsed) {
                Ok(rule) => json_resp(
                    StatusCode::OK,
                    &serde_json::json!({"ok": true, "rule": rule, "rules": replay.status_snapshots()}),
                ),
                Err(e) => err_resp(StatusCode::BAD_REQUEST, &e),
            }
        }
        (Method::POST, "/_gateway/replay/rules/toggle") => {
            let body = match collect_limited(req.into_body(), 16 * 1024).await {
                Ok(b) => b,
                Err(e) => return Ok(err_resp(StatusCode::BAD_REQUEST, &e)),
            };
            let parsed: ToggleRuleRequest = match serde_json::from_slice(&body) {
                Ok(v) => v,
                Err(e) => return Ok(err_resp(StatusCode::BAD_REQUEST, &format!("invalid json: {e}"))),
            };
            match replay.toggle_rule(&parsed.id, parsed.enabled) {
                Ok(rule) => json_resp(
                    StatusCode::OK,
                    &serde_json::json!({"ok": true, "rule": rule, "rules": replay.status_snapshots()}),
                ),
                Err(e) => err_resp(StatusCode::BAD_REQUEST, &e),
            }
        }
        (Method::POST, "/_gateway/replay/rules/delete") => {
            let body = match collect_limited(req.into_body(), 16 * 1024).await {
                Ok(b) => b,
                Err(e) => return Ok(err_resp(StatusCode::BAD_REQUEST, &e)),
            };
            let parsed: DeleteRuleRequest = match serde_json::from_slice(&body) {
                Ok(v) => v,
                Err(e) => return Ok(err_resp(StatusCode::BAD_REQUEST, &format!("invalid json: {e}"))),
            };
            match replay.delete_rule(&parsed.id) {
                Ok(n) => json_resp(
                    StatusCode::OK,
                    &serde_json::json!({"ok": true, "count": n, "rules": replay.status_snapshots()}),
                ),
                Err(e) => err_resp(StatusCode::BAD_REQUEST, &e),
            }
        }
        (Method::POST, "/_gateway/replay/reload") => match replay.reload_from_disk() {
            Ok(n) => json_resp(StatusCode::OK, &serde_json::json!({"ok": true, "rules": n})),
            Err(e) => err_resp(StatusCode::BAD_REQUEST, &e),
        },
        (Method::POST, "/_gateway/replay/reset-stats") => {
            replay.reset_stats();
            json_resp(StatusCode::OK, &serde_json::json!({"ok": true}))
        }
        _ => err_resp(StatusCode::NOT_FOUND, "not found"),
    };
    Ok(resp)
}

async fn collect_limited(mut body: Incoming, max_bytes: usize) -> Result<Bytes, String> {
    let mut out = Vec::new();
    while let Some(frame) = body.frame().await {
        let frame = frame.map_err(|e| format!("read body: {e}"))?;
        if let Ok(data) = frame.into_data() {
            if out.len().saturating_add(data.len()) > max_bytes {
                return Err("request body too large".to_string());
            }
            out.extend_from_slice(&data);
        }
    }
    Ok(Bytes::from(out))
}

fn json_resp<T: Serialize>(status: StatusCode, payload: &T) -> Response<Full<Bytes>> {
    let bytes = serde_json::to_vec(payload).unwrap_or_else(|_| b"{}".to_vec());
    Response::builder()
        .status(status)
        .header(http::header::CONTENT_TYPE, "application/json")
        .body(Full::new(Bytes::from(bytes)))
        .unwrap()
}

fn err_resp(status: StatusCode, msg: &str) -> Response<Full<Bytes>> {
    json_resp(status, &serde_json::json!({"ok": false, "error": msg}))
}
