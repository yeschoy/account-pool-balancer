use std::collections::HashMap;
use std::net::SocketAddr;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use bytes::Bytes;
use http::header::{AUTHORIZATION, CONNECTION, CONTENT_TYPE, UPGRADE};
use http::{Request, Response, StatusCode};
use http_body_util::{BodyExt, Full};
use hyper::body::{Frame, Incoming};
use hyper::service::service_fn;
use hyper_util::client::legacy::Client;
use hyper_util::client::legacy::connect::HttpConnector;
use hyper_util::rt::{TokioExecutor, TokioIo};
use hyper_util::server::conn::auto::Builder as AutoServerBuilder;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;
use tokio::sync::mpsc;

use apb_gateway::control::handle_control;
use apb_gateway::proxy::{handle_proxy, new_proxy_client};
use apb_gateway::replay::{ReplayConfig, ReplayEngine, ReplayRuleConfig, hash_key};
use apb_gateway::state::{GatewayConfig, GatewayState, Slot};

#[derive(Debug, Clone)]
struct CapturedReq {
    path: String,
    auth: Option<String>,
    replay_hdr: Option<String>,
    stripped_hdr: Option<String>,
    body: String,
}

async fn spawn_mock_backend(
    label: &'static str,
    healthy: bool,
    status_override: Option<StatusCode>,
    captured: Arc<Mutex<Vec<CapturedReq>>>,
    slow_stream_release: Option<Arc<tokio::sync::Notify>>,
) -> SocketAddr {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let cap = Arc::clone(&captured);
            let rel = slow_stream_release.clone();
            tokio::spawn(async move {
                let io = TokioIo::new(stream);
                let svc = service_fn(move |mut req: Request<Incoming>| {
                    let cap = Arc::clone(&cap);
                    let rel = rel.clone();
                    async move {
                        let path = req.uri().path().to_string();
                        if path == "/healthz" {
                            let resp = if healthy {
                                Response::builder()
                                    .status(StatusCode::OK)
                                    .body(Full::new(Bytes::from_static(br#"{"ok":true}"#)).map_err(|n| match n {}).boxed())
                                    .unwrap()
                            } else {
                                Response::builder()
                                    .status(StatusCode::SERVICE_UNAVAILABLE)
                                    .body(Full::new(Bytes::from_static(br#"{"ok":false}"#)).map_err(|n| match n {}).boxed())
                                    .unwrap()
                            };
                            return Ok::<_, std::convert::Infallible>(resp);
                        }

                        // Echo upgrade tunnel for /v1/responses/ws
                        if path == "/v1/responses/ws" && req.headers().contains_key(UPGRADE) {
                            tokio::spawn(async move {
                                if let Ok(upgraded) = hyper::upgrade::on(&mut req).await {
                                    let mut io = TokioIo::new(upgraded);
                                    let mut buf = [0u8; 64];
                                    if let Ok(n) = io.read(&mut buf).await {
                                        let _ = io.write_all(b"echo:").await;
                                        let _ = io.write_all(&buf[..n]).await;
                                        let _ = io.flush().await;
                                    }
                                }
                            });
                            let resp = Response::builder()
                                .status(StatusCode::SWITCHING_PROTOCOLS)
                                .header(CONNECTION, "upgrade")
                                .header(UPGRADE, "websocket")
                                .body(Full::new(Bytes::new()).map_err(|n| match n {}).boxed())
                                .unwrap();
                            return Ok(resp);
                        }

                        // Slow chunked SSE stream for zero-drop switchover verification
                        if path == "/v1/slow-stream" {
                            let (tx, rx) = mpsc::channel::<Result<Frame<Bytes>, std::convert::Infallible>>(4);
                            let notify = rel.clone();
                            tokio::spawn(async move {
                                let _ = tx
                                    .send(Ok(Frame::data(Bytes::from(format!("data: {label}-chunk1\n\n")))))
                                    .await;
                                if let Some(n) = notify {
                                    n.notified().await;
                                } else {
                                    tokio::time::sleep(Duration::from_millis(150)).await;
                                }
                                let _ = tx
                                    .send(Ok(Frame::data(Bytes::from(format!("data: {label}-chunk2\n\n")))))
                                    .await;
                            });
                            let resp = Response::builder()
                                .status(StatusCode::OK)
                                .header(CONTENT_TYPE, "text/event-stream")
                                .body(ChannelBody(rx).map_err(|n| match n {}).boxed())
                                .unwrap();
                            return Ok(resp);
                        }

                        let auth = req
                            .headers()
                            .get(AUTHORIZATION)
                            .and_then(|v| v.to_str().ok())
                            .map(|s| s.to_string());
                        let replay_hdr = req
                            .headers()
                            .get("x-apb-replay")
                            .and_then(|v| v.to_str().ok())
                            .map(|s| s.to_string());
                        let stripped_hdr = req
                            .headers()
                            .get("x-opencode-session")
                            .and_then(|v| v.to_str().ok())
                            .map(|s| s.to_string());
                        let bytes = req.into_body().collect().await.unwrap().to_bytes();
                        let body_str = String::from_utf8_lossy(&bytes).to_string();
                        cap.lock().unwrap().push(CapturedReq {
                            path: path.clone(),
                            auth,
                            replay_hdr,
                            stripped_hdr,
                            body: body_str.clone(),
                        });

                        let st = status_override.unwrap_or(StatusCode::OK);
                        let resp_body = format!(r#"{{"backend":"{label}","len":{}}}"#, bytes.len());
                        let resp = Response::builder()
                            .status(st)
                            .header(CONTENT_TYPE, "application/json")
                            .body(Full::new(Bytes::from(resp_body)).map_err(|n| match n {}).boxed())
                            .unwrap();
                        Ok(resp)
                    }
                });
                let _ = AutoServerBuilder::new(TokioExecutor::new())
                    .serve_connection_with_upgrades(io, svc)
                    .await;
            });
        }
    });
    addr
}

// Minimal channel-backed http_body::Body for streaming SSE in tests.
struct ChannelBody(mpsc::Receiver<Result<Frame<Bytes>, std::convert::Infallible>>);

impl http_body::Body for ChannelBody {
    type Data = Bytes;
    type Error = std::convert::Infallible;
    fn poll_frame(
        mut self: std::pin::Pin<&mut Self>,
        cx: &mut std::task::Context<'_>,
    ) -> std::task::Poll<Option<Result<Frame<Self::Data>, Self::Error>>> {
        self.0.poll_recv(cx)
    }
}

async fn spawn_gateway(
    blue: SocketAddr,
    green: SocketAddr,
    replay_cfg: ReplayConfig,
) -> (SocketAddr, SocketAddr, Arc<GatewayState>, Arc<ReplayEngine>) {
    let gw_state = GatewayState::new(GatewayConfig {
        blue_url: format!("http://{blue}"),
        green_url: format!("http://{green}"),
        default_slot: Slot::Blue,
        state_file: None,
        control_token: None,
        auto_failover: false,
        probe_interval: Duration::from_secs(30),
        probe_timeout: Duration::from_secs(2),
        fail_threshold: 3,
    });
    let replay = ReplayEngine::new(None, replay_cfg, Arc::clone(&gw_state)).unwrap();

    let proxy_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let proxy_addr = proxy_listener.local_addr().unwrap();
    let ctrl_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let ctrl_addr = ctrl_listener.local_addr().unwrap();

    let p_state = Arc::clone(&gw_state);
    let p_replay = Arc::clone(&replay);
    let p_client = new_proxy_client();
    tokio::spawn(async move {
        loop {
            let Ok((stream, peer)) = proxy_listener.accept().await else {
                break;
            };
            let st = Arc::clone(&p_state);
            let rp = Arc::clone(&p_replay);
            let cli = p_client.clone();
            tokio::spawn(async move {
                let io = TokioIo::new(stream);
                let svc = service_fn(move |req| {
                    handle_proxy(req, peer, Arc::clone(&st), Arc::clone(&rp), cli.clone())
                });
                let _ = AutoServerBuilder::new(TokioExecutor::new())
                    .serve_connection_with_upgrades(io, svc)
                    .await;
            });
        }
    });

    let c_state = Arc::clone(&gw_state);
    let c_replay = Arc::clone(&replay);
    tokio::spawn(async move {
        loop {
            let Ok((stream, peer)) = ctrl_listener.accept().await else {
                break;
            };
            let st = Arc::clone(&c_state);
            let rp = Arc::clone(&c_replay);
            tokio::spawn(async move {
                let io = TokioIo::new(stream);
                let svc = service_fn(move |req| handle_control(req, peer, Arc::clone(&st), Arc::clone(&rp)));
                let _ = AutoServerBuilder::new(TokioExecutor::new())
                    .serve_connection(io, svc)
                    .await;
            });
        }
    });

    (proxy_addr, ctrl_addr, gw_state, replay)
}

fn test_client() -> Client<HttpConnector, Full<Bytes>> {
    Client::builder(TokioExecutor::new()).build(HttpConnector::new())
}

#[tokio::test]
async fn zero_drop_blue_green_switch_during_active_sse_stream() {
    let release = Arc::new(tokio::sync::Notify::new());
    let blue_cap = Arc::new(Mutex::new(Vec::new()));
    let green_cap = Arc::new(Mutex::new(Vec::new()));
    let blue = spawn_mock_backend("blue", true, None, Arc::clone(&blue_cap), Some(Arc::clone(&release))).await;
    let green = spawn_mock_backend("green", true, None, Arc::clone(&green_cap), None).await;
    let (proxy_addr, ctrl_addr, gw_state, _) =
        spawn_gateway(blue, green, ReplayConfig::default()).await;

    let cli = test_client();

    // 1. Start a live SSE stream on Blue; read chunk 1 while stream stays open.
    let sse_req = Request::builder()
        .method("GET")
        .uri(format!("http://{proxy_addr}/v1/slow-stream"))
        .body(Full::new(Bytes::new()))
        .unwrap();
    let mut sse_resp = cli.request(sse_req).await.unwrap();
    assert_eq!(sse_resp.status(), StatusCode::OK);
    let first = sse_resp.body_mut().frame().await.unwrap().unwrap().into_data().unwrap();
    assert_eq!(first, Bytes::from_static(b"data: blue-chunk1\n\n"));

    // Confirm Blue in_flight == 1 mid-stream.
    assert_eq!(gw_state.status().await.blue.in_flight, 1);

    // 2. Atomically switch active slot blue -> green via control API.
    let sw_req = Request::builder()
        .method("POST")
        .uri(format!("http://{ctrl_addr}/_gateway/switch"))
        .header(CONTENT_TYPE, "application/json")
        .body(Full::new(Bytes::from_static(br#"{"slot":"green"}"#)))
        .unwrap();
    let sw_resp = cli.request(sw_req).await.unwrap();
    assert_eq!(sw_resp.status(), StatusCode::OK);

    // 3. New traffic goes immediately to Green with zero error.
    let new_req = Request::builder()
        .method("POST")
        .uri(format!("http://{proxy_addr}/v1/chat/completions"))
        .body(Full::new(Bytes::from_static(br#"{"model":"m"}"#)))
        .unwrap();
    let new_resp = cli.request(new_req).await.unwrap();
    assert_eq!(new_resp.status(), StatusCode::OK);
    let new_body = new_resp.into_body().collect().await.unwrap().to_bytes();
    assert!(String::from_utf8_lossy(&new_body).contains(r#""backend":"green""#));

    // 4. Release chunk 2 on Blue -> original SSE stream finishes intact!
    release.notify_one();
    let second = sse_resp.body_mut().frame().await.unwrap().unwrap().into_data().unwrap();
    assert_eq!(second, Bytes::from_static(b"data: blue-chunk2\n\n"));
    drop(sse_resp);
    tokio::time::sleep(Duration::from_millis(30)).await;
    assert_eq!(gw_state.status().await.blue.in_flight, 0);
}

#[tokio::test]
async fn switch_to_unhealthy_slot_is_rejected() {
    let blue = spawn_mock_backend("blue", true, None, Arc::new(Mutex::new(Vec::new())), None).await;
    let green = spawn_mock_backend("green", false, None, Arc::new(Mutex::new(Vec::new())), None).await;
    let (_proxy, ctrl_addr, gw_state, _) = spawn_gateway(blue, green, ReplayConfig::default()).await;

    let cli = test_client();
    let sw_req = Request::builder()
        .method("POST")
        .uri(format!("http://{ctrl_addr}/_gateway/switch"))
        .header(CONTENT_TYPE, "application/json")
        .body(Full::new(Bytes::from_static(br#"{"slot":"green"}"#)))
        .unwrap();
    let sw_resp = cli.request(sw_req).await.unwrap();
    assert_eq!(sw_resp.status(), StatusCode::CONFLICT);
    assert_eq!(gw_state.active_slot(), Slot::Blue);
}

#[tokio::test]
async fn live_traffic_mirroring_pool_a_to_pool_b_and_isolation() {
    let blue_cap = Arc::new(Mutex::new(Vec::new()));
    let pool_b_cap = Arc::new(Mutex::new(Vec::new()));
    let blue = spawn_mock_backend("pool-a", true, None, Arc::clone(&blue_cap), None).await;
    let green = spawn_mock_backend("green", true, None, Arc::new(Mutex::new(Vec::new())), None).await;
    // Pool B returns 500 to also prove live Pool A response is completely unaffected!
    let pool_b = spawn_mock_backend(
        "pool-b",
        true,
        Some(StatusCode::INTERNAL_SERVER_ERROR),
        Arc::clone(&pool_b_cap),
        None,
    )
    .await;

    let mut model_map = HashMap::new();
    model_map.insert("deepseek-v4-1-flash-1017".to_string(), "zai-glm-5-3".to_string());

    let replay_cfg = ReplayConfig {
        rules: vec![ReplayRuleConfig {
            id: "mistral-to-opencode".to_string(),
            enabled: true,
            source_key_hashes: vec![hash_key("sk-pool-a-secret")],
            source_keys: vec![],
            source_paths: vec!["/v1/chat/completions".to_string()],
            source_models: vec!["deepseek-v4-1-flash-1017".to_string()],
            sample_rate: 1.0,
            max_rpm: 100,
            max_concurrency: 4,
            max_body_bytes: 256,
            timeout_sec: 10,
            target: "url".to_string(),
            target_url: format!("http://{pool_b}"),
            target_auth_header: "Authorization".to_string(),
            target_auth_prefix: None,
            target_api_key: "sk-pool-b-secret".to_string(),
            model_map,
            default_target_model: String::new(),
            strip_headers: vec!["X-Opencode-Session".to_string()],
            extra_headers: HashMap::new(),
        }],
    };

    let (proxy_addr, ctrl_addr, _state, replay) = spawn_gateway(blue, green, replay_cfg).await;
    let cli = test_client();

    // 1. Matching Pool A request -> live gets 200 OK; Pool B gets rewritten copy.
    let req1 = Request::builder()
        .method("POST")
        .uri(format!("http://{proxy_addr}/v1/chat/completions"))
        .header(AUTHORIZATION, "Bearer sk-pool-a-secret")
        .header("x-opencode-session", "sess-123")
        .header(CONTENT_TYPE, "application/json")
        .body(Full::new(Bytes::from_static(
            br#"{"model":"deepseek-v4-1-flash-1017","messages":[{"role":"user","content":"hi"}]}"#,
        )))
        .unwrap();
    let resp1 = cli.request(req1).await.unwrap();
    assert_eq!(resp1.status(), StatusCode::OK);

    // 2. Non-matching Pool C key -> NOT mirrored.
    let req2 = Request::builder()
        .method("POST")
        .uri(format!("http://{proxy_addr}/v1/chat/completions"))
        .header(AUTHORIZATION, "Bearer sk-pool-c-other")
        .body(Full::new(Bytes::from_static(
            br#"{"model":"deepseek-v4-1-flash-1017"}"#,
        )))
        .unwrap();
    assert_eq!(cli.request(req2).await.unwrap().status(), StatusCode::OK);

    // 3. Loop prevention: request carrying X-APB-Replay is NOT mirrored again.
    let req3 = Request::builder()
        .method("POST")
        .uri(format!("http://{proxy_addr}/v1/chat/completions"))
        .header(AUTHORIZATION, "Bearer sk-pool-a-secret")
        .header("x-apb-replay", "1")
        .body(Full::new(Bytes::from_static(
            br#"{"model":"deepseek-v4-1-flash-1017"}"#,
        )))
        .unwrap();
    assert_eq!(cli.request(req3).await.unwrap().status(), StatusCode::OK);

    // 4. Oversized body (> 256 bytes): live backend STILL receives the full body intact,
    //    while replay skips it safely and increments dropped_size.
    let big_payload = format!(
        r#"{{"model":"deepseek-v4-1-flash-1017","pad":"{}"}}"#,
        "x".repeat(400)
    );
    let big_len = big_payload.len();
    let req4 = Request::builder()
        .method("POST")
        .uri(format!("http://{proxy_addr}/v1/chat/completions"))
        .header(AUTHORIZATION, "Bearer sk-pool-a-secret")
        .body(Full::new(Bytes::from(big_payload)))
        .unwrap();
    let resp4 = cli.request(req4).await.unwrap();
    assert_eq!(resp4.status(), StatusCode::OK);
    let resp4_body = resp4.into_body().collect().await.unwrap().to_bytes();
    assert!(
        String::from_utf8_lossy(&resp4_body).contains(&format!(r#""len":{big_len}"#)),
        "live oversized body was truncated: {}",
        String::from_utf8_lossy(&resp4_body)
    );

    // Wait briefly for async replay worker to finish.
    tokio::time::sleep(Duration::from_millis(120)).await;

    let mirrored = pool_b_cap.lock().unwrap().clone();
    assert_eq!(mirrored.len(), 1, "expected exactly 1 mirrored request, got {mirrored:?}");
    let m = &mirrored[0];
    assert_eq!(m.path, "/v1/chat/completions");
    assert_eq!(m.auth.as_deref(), Some("Bearer sk-pool-b-secret"));
    assert_eq!(m.replay_hdr.as_deref(), Some("1"));
    assert_eq!(m.stripped_hdr, None);
    let parsed: serde_json::Value = serde_json::from_str(&m.body).unwrap();
    assert_eq!(parsed["model"], "zai-glm-5-3");
    assert_eq!(parsed["messages"][0]["content"], "hi");

    // Verify metrics & secret sanitization on control API.
    let rules_req = Request::builder()
        .method("GET")
        .uri(format!("http://{ctrl_addr}/_gateway/replay/rules"))
        .body(Full::new(Bytes::new()))
        .unwrap();
    let rules_resp = cli.request(rules_req).await.unwrap();
    assert_eq!(rules_resp.status(), StatusCode::OK);
    let raw_json = String::from_utf8(
        rules_resp.into_body().collect().await.unwrap().to_bytes().to_vec(),
    )
    .unwrap();
    assert!(!raw_json.contains("sk-pool-a-secret"), "leaked source key");
    assert!(!raw_json.contains("sk-pool-b-secret"), "leaked target key");

    let snaps = replay.status_snapshots();
    assert_eq!(snaps[0].metrics.matched, 1);
    assert_eq!(snaps[0].metrics.sent, 1);
    assert_eq!(snaps[0].metrics.status_5xx, 1);
    assert_eq!(snaps[0].metrics.dropped_size, 1);
}

#[tokio::test]
async fn websocket_upgrade_passthrough_works() {
    let blue = spawn_mock_backend("blue", true, None, Arc::new(Mutex::new(Vec::new())), None).await;
    let green = spawn_mock_backend("green", true, None, Arc::new(Mutex::new(Vec::new())), None).await;
    let (proxy_addr, _ctrl, _state, _) = spawn_gateway(blue, green, ReplayConfig::default()).await;

    let stream = tokio::net::TcpStream::connect(proxy_addr).await.unwrap();
    let (mut sender, conn) = hyper::client::conn::http1::handshake(TokioIo::new(stream))
        .await
        .unwrap();
    tokio::spawn(async move {
        let _ = conn.with_upgrades().await;
    });

    let req = Request::builder()
        .method("GET")
        .uri("/v1/responses/ws")
        .header(CONNECTION, "upgrade")
        .header(UPGRADE, "websocket")
        .body(http_body_util::Empty::<Bytes>::new())
        .unwrap();
    let mut resp = sender.send_request(req).await.unwrap();
    assert_eq!(resp.status(), StatusCode::SWITCHING_PROTOCOLS);

    let upgraded = hyper::upgrade::on(&mut resp).await.unwrap();
    let mut io = TokioIo::new(upgraded);
    io.write_all(b"ping-ws").await.unwrap();
    io.flush().await.unwrap();

    let mut out = [0u8; 32];
    let n = io.read(&mut out).await.unwrap();
    assert_eq!(&out[..n], b"echo:ping-ws");
}
#[tokio::test]
async fn internal_paths_blocked_and_coordinated_switch_handoff_runs() {
    let blue_cap = Arc::new(Mutex::new(Vec::new()));
    let green_cap = Arc::new(Mutex::new(Vec::new()));
    let blue = spawn_mock_backend("blue", true, None, Arc::clone(&blue_cap), None).await;
    let green = spawn_mock_backend("green", true, None, Arc::clone(&green_cap), None).await;

    let gw_state = GatewayState::new(GatewayConfig {
        blue_url: format!("http://{blue}"),
        green_url: format!("http://{green}"),
        default_slot: Slot::Blue,
        state_file: None,
        control_token: Some("test-control-token-abcdef0123456789".to_string()),
        auto_failover: false,
        probe_interval: Duration::from_secs(30),
        probe_timeout: Duration::from_secs(2),
        fail_threshold: 3,
    });
    let replay = ReplayEngine::new(None, ReplayConfig::default(), Arc::clone(&gw_state)).unwrap();

    // Non-loopback control authorization check:
    let non_loopback: SocketAddr = "172.18.0.5:54321".parse().unwrap();
    let loopback: SocketAddr = "127.0.0.1:54321".parse().unwrap();
    assert!(gw_state.authorize_control(loopback, None));
    assert!(!gw_state.authorize_control(non_loopback, None));
    assert!(!gw_state.authorize_control(non_loopback, Some("Bearer wrong-token")));
    assert!(gw_state.authorize_control(
        non_loopback,
        Some("Bearer test-control-token-abcdef0123456789")
    ));

    // Spawn proxy listener to verify /_internal/* is strictly blocked (404).
    let proxy_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let proxy_addr = proxy_listener.local_addr().unwrap();
    let p_state = Arc::clone(&gw_state);
    let p_replay = Arc::clone(&replay);
    let p_client = new_proxy_client();
    tokio::spawn(async move {
        loop {
            let Ok((stream, peer)) = proxy_listener.accept().await else {
                break;
            };
            let st = Arc::clone(&p_state);
            let rp = Arc::clone(&p_replay);
            let cli = p_client.clone();
            tokio::spawn(async move {
                let io = TokioIo::new(stream);
                let svc = service_fn(move |req| {
                    handle_proxy(req, peer, Arc::clone(&st), Arc::clone(&rp), cli.clone())
                });
                let _ = AutoServerBuilder::new(TokioExecutor::new())
                    .serve_connection_with_upgrades(io, svc)
                    .await;
            });
        }
    });

    let cli = test_client();
    let blocked = cli
        .request(
            Request::builder()
                .method("GET")
                .uri(format!("http://{proxy_addr}/_internal/slot-info"))
                .body(Full::new(Bytes::new()))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(blocked.status(), StatusCode::NOT_FOUND);
    assert!(blue_cap.lock().unwrap().is_empty(), "/_internal/* leaked to backend");

    // Coordinated switch blue -> green must call standby on blue and active on green.
    let res = gw_state.switch_to(Slot::Green, false).await.unwrap();
    assert!(res.switched);
    assert!(res.handoff_demoted_prev);
    assert!(res.handoff_promoted_target);
    assert_eq!(gw_state.active_slot(), Slot::Green);

    let blue_reqs = blue_cap.lock().unwrap().clone();
    let green_reqs = green_cap.lock().unwrap().clone();
    assert!(blue_reqs.iter().any(|r| r.path == "/_internal/handoff" && r.body.contains("standby")));
    assert!(green_reqs.iter().any(|r| r.path == "/_internal/handoff" && r.body.contains("active")));
}

#[tokio::test]
async fn replay_rule_crud_persists_atomically_and_preserves_secrets() {
    let blue = spawn_mock_backend("blue", true, None, Arc::new(Mutex::new(Vec::new())), None).await;
    let green = spawn_mock_backend("green", true, None, Arc::new(Mutex::new(Vec::new())), None).await;
    let tokenhub_cap = Arc::new(Mutex::new(Vec::new()));
    let tokenhub = spawn_mock_backend("tokenhub", true, None, Arc::clone(&tokenhub_cap), None).await;

    let tmp_dir = std::env::temp_dir().join(format!(
        "apb-gw-replay-crud-{}",
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos()
    ));
    let rules_file = tmp_dir.join("replay-rules.json");

    let gw_state = GatewayState::new(GatewayConfig {
        blue_url: format!("http://{blue}"),
        green_url: format!("http://{green}"),
        default_slot: Slot::Blue,
        state_file: None,
        control_token: None,
        auto_failover: false,
        probe_interval: Duration::from_secs(30),
        probe_timeout: Duration::from_secs(2),
        fail_threshold: 3,
    });
    let replay =
        ReplayEngine::new(Some(rules_file.clone()), ReplayConfig::default(), Arc::clone(&gw_state))
            .unwrap();

    let proxy_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let proxy_addr = proxy_listener.local_addr().unwrap();
    let ctrl_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let ctrl_addr = ctrl_listener.local_addr().unwrap();

    let p_state = Arc::clone(&gw_state);
    let p_replay = Arc::clone(&replay);
    let p_client = new_proxy_client();
    tokio::spawn(async move {
        loop {
            let Ok((stream, peer)) = proxy_listener.accept().await else {
                break;
            };
            let st = Arc::clone(&p_state);
            let rp = Arc::clone(&p_replay);
            let cli = p_client.clone();
            tokio::spawn(async move {
                let io = TokioIo::new(stream);
                let svc = service_fn(move |req| {
                    handle_proxy(req, peer, Arc::clone(&st), Arc::clone(&rp), cli.clone())
                });
                let _ = AutoServerBuilder::new(TokioExecutor::new())
                    .serve_connection_with_upgrades(io, svc)
                    .await;
            });
        }
    });

    let c_state = Arc::clone(&gw_state);
    let c_replay = Arc::clone(&replay);
    tokio::spawn(async move {
        loop {
            let Ok((stream, peer)) = ctrl_listener.accept().await else {
                break;
            };
            let st = Arc::clone(&c_state);
            let rp = Arc::clone(&c_replay);
            tokio::spawn(async move {
                let io = TokioIo::new(stream);
                let svc = service_fn(move |req| {
                    handle_control(req, peer, Arc::clone(&st), Arc::clone(&rp))
                });
                let _ = AutoServerBuilder::new(TokioExecutor::new())
                    .serve_connection(io, svc)
                    .await;
            });
        }
    });

    let cli = test_client();

    // 1. Create rule via control API (passing raw sourceKeys -> must be hashed before disk persist).
    let create_payload = serde_json::json!({
        "id": "opencode-to-tokenhub",
        "enabled": true,
        "sourceKeys": ["sk-opencode-live-key"],
        "sourcePaths": ["/v1/chat/completions"],
        "sourceModels": ["kimi-k2.5"],
        "sampleRate": 1.0,
        "maxRpm": 60,
        "maxConcurrency": 4,
        "maxBodyBytes": 4194304,
        "timeoutSec": 30,
        "target": "url",
        "targetUrl": format!("http://{tokenhub}"),
        "targetAuthHeader": "Authorization",
        "targetApiKey": "sk-tokenhub-secret",
        "modelMap": {"kimi-k2.5": "hy4-flash"},
        "stripHeaders": [],
        "extraHeaders": {"X-APB-Replay": "1"}
    });
    let resp = cli
        .request(
            Request::builder()
                .method("POST")
                .uri(format!("http://{ctrl_addr}/_gateway/replay/rules"))
                .header(CONTENT_TYPE, "application/json")
                .body(Full::new(Bytes::from(serde_json::to_vec(&create_payload).unwrap())))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    let body = String::from_utf8(resp.into_body().collect().await.unwrap().to_bytes().to_vec()).unwrap();
    assert!(!body.contains("sk-opencode-live-key"), "source key leaked in response");
    assert!(!body.contains("sk-tokenhub-secret"), "target key leaked in response");

    // Disk file must exist and must NOT contain raw source key plaintext.
    let disk = std::fs::read_to_string(&rules_file).unwrap();
    assert!(!disk.contains("sk-opencode-live-key"), "raw source key persisted on disk");
    assert!(disk.contains(&hash_key("sk-opencode-live-key")));

    // 2. Duplicate create without originalId must be rejected.
    let dup_resp = cli
        .request(
            Request::builder()
                .method("POST")
                .uri(format!("http://{ctrl_addr}/_gateway/replay/rules"))
                .header(CONTENT_TYPE, "application/json")
                .body(Full::new(Bytes::from(serde_json::to_vec(&create_payload).unwrap())))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(dup_resp.status(), StatusCode::BAD_REQUEST);

    // 3. Edit rule with originalId and empty targetApiKey -> preserves existing targetApiKey.
    let edit_payload = serde_json::json!({
        "originalId": "opencode-to-tokenhub",
        "preserveTargetApiKey": true,
        "id": "opencode-to-tokenhub",
        "enabled": true,
        "sourceKeyHashes": [hash_key("sk-opencode-live-key")],
        "sourcePaths": ["/v1/chat/completions"],
        "sourceModels": ["kimi-k2.5"],
        "sampleRate": 1.0,
        "maxRpm": 30,
        "maxConcurrency": 4,
        "maxBodyBytes": 4194304,
        "timeoutSec": 30,
        "target": "url",
        "targetUrl": format!("http://{tokenhub}"),
        "targetAuthHeader": "Authorization",
        "targetApiKey": "",
        "modelMap": {"kimi-k2.5": "hy4-pro"},
        "stripHeaders": [],
        "extraHeaders": {"X-APB-Replay": "1"}
    });
    let edit_resp = cli
        .request(
            Request::builder()
                .method("POST")
                .uri(format!("http://{ctrl_addr}/_gateway/replay/rules"))
                .header(CONTENT_TYPE, "application/json")
                .body(Full::new(Bytes::from(serde_json::to_vec(&edit_payload).unwrap())))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(edit_resp.status(), StatusCode::OK);

    // Send live request -> must mirror to tokenhub with preserved secret and updated model!
    let live_req = Request::builder()
        .method("POST")
        .uri(format!("http://{proxy_addr}/v1/chat/completions"))
        .header(AUTHORIZATION, "Bearer sk-opencode-live-key")
        .header(CONTENT_TYPE, "application/json")
        .body(Full::new(Bytes::from_static(br#"{"model":"kimi-k2.5"}"#)))
        .unwrap();
    assert_eq!(cli.request(live_req).await.unwrap().status(), StatusCode::OK);
    tokio::time::sleep(Duration::from_millis(100)).await;

    let mirrored = tokenhub_cap.lock().unwrap().clone();
    assert_eq!(mirrored.len(), 1);
    assert_eq!(mirrored[0].auth.as_deref(), Some("Bearer sk-tokenhub-secret"));
    let parsed: serde_json::Value = serde_json::from_str(&mirrored[0].body).unwrap();
    assert_eq!(parsed["model"], "hy4-pro");

    // 4. Toggle enabled=false -> preserves metrics and stops further mirroring.
    let tog_resp = cli
        .request(
            Request::builder()
                .method("POST")
                .uri(format!("http://{ctrl_addr}/_gateway/replay/rules/toggle"))
                .header(CONTENT_TYPE, "application/json")
                .body(Full::new(Bytes::from_static(
                    br#"{"id":"opencode-to-tokenhub","enabled":false}"#,
                )))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(tog_resp.status(), StatusCode::OK);
    assert_eq!(replay.status_snapshots()[0].metrics.sent, 1);
    assert!(!replay.status_snapshots()[0].enabled);

    let live_req2 = Request::builder()
        .method("POST")
        .uri(format!("http://{proxy_addr}/v1/chat/completions"))
        .header(AUTHORIZATION, "Bearer sk-opencode-live-key")
        .header(CONTENT_TYPE, "application/json")
        .body(Full::new(Bytes::from_static(br#"{"model":"kimi-k2.5"}"#)))
        .unwrap();
    assert_eq!(cli.request(live_req2).await.unwrap().status(), StatusCode::OK);
    tokio::time::sleep(Duration::from_millis(60)).await;
    assert_eq!(tokenhub_cap.lock().unwrap().len(), 1);

    // 5. Delete rule -> removed from memory and disk.
    let del_resp = cli
        .request(
            Request::builder()
                .method("POST")
                .uri(format!("http://{ctrl_addr}/_gateway/replay/rules/delete"))
                .header(CONTENT_TYPE, "application/json")
                .body(Full::new(Bytes::from_static(
                    br#"{"id":"opencode-to-tokenhub"}"#,
                )))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(del_resp.status(), StatusCode::OK);
    assert!(replay.status_snapshots().is_empty());
    let disk_after = std::fs::read_to_string(&rules_file).unwrap();
    assert!(!disk_after.contains("opencode-to-tokenhub"));

    let _ = std::fs::remove_dir_all(&tmp_dir);
}
