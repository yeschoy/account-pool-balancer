use std::net::SocketAddr;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

use hyper::service::service_fn;
use hyper_util::rt::{TokioExecutor, TokioIo};
use hyper_util::server::conn::auto::Builder as AutoServerBuilder;
use tokio::net::TcpListener;
use tokio::sync::watch;

use apb_gateway::control::handle_control;
use apb_gateway::proxy::{handle_proxy, new_proxy_client};
use apb_gateway::replay::ReplayEngine;
use apb_gateway::state::{GatewayConfig, GatewayState, Slot, load_or_create_control_token};

fn env_str(key: &str, default: &str) -> String {
    std::env::var(key)
        .ok()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| default.to_string())
}

fn env_u64(key: &str, default: u64) -> u64 {
    std::env::var(key)
        .ok()
        .and_then(|s| s.trim().parse::<u64>().ok())
        .unwrap_or(default)
}

fn env_bool(key: &str, default: bool) -> bool {
    match std::env::var(key).ok().map(|s| s.trim().to_ascii_lowercase()) {
        Some(ref v) if v == "1" || v == "true" || v == "yes" => true,
        Some(ref v) if v == "0" || v == "false" || v == "no" => false,
        _ => default,
    }
}

#[tokio::main]
async fn main() {
    let listen_addr: SocketAddr = env_str("APB_GW_LISTEN_ADDR", "0.0.0.0:8790")
        .parse()
        .expect("invalid APB_GW_LISTEN_ADDR");
    let control_addr: SocketAddr = env_str("APB_GW_CONTROL_ADDR", "127.0.0.1:8799")
        .parse()
        .expect("invalid APB_GW_CONTROL_ADDR");

    let blue_url = env_str("APB_GW_BLUE_URL", "http://account-pool-balancer-blue:8790");
    let green_url = env_str("APB_GW_GREEN_URL", "http://account-pool-balancer-green:8790");
    let default_slot = Slot::parse(&env_str("APB_GW_DEFAULT_SLOT", "blue")).unwrap_or(Slot::Blue);
    let state_file = {
        let s = env_str("APB_GW_STATE_FILE", "/state/gateway-state.json");
        if s.is_empty() { None } else { Some(PathBuf::from(s)) }
    };
    let rules_file = {
        let s = env_str("APB_GW_REPLAY_RULES_FILE", "/state/replay-rules.json");
        if s.is_empty() { None } else { Some(PathBuf::from(s)) }
    };
    let control_token = {
        let s = env_str("APB_GW_CONTROL_TOKEN_FILE", "/state/control.token");
        if s.is_empty() {
            None
        } else {
            match load_or_create_control_token(&PathBuf::from(&s)) {
                Ok(tok) => Some(tok),
                Err(e) => {
                    eprintln!("[gateway] warning: control token file {s} unavailable: {e}");
                    None
                }
            }
        }
    };

    let gw_state = GatewayState::new(GatewayConfig {
        blue_url: blue_url.clone(),
        green_url: green_url.clone(),
        default_slot,
        state_file,
        control_token,
        auto_failover: env_bool("APB_GW_AUTO_FAILOVER", false),
        probe_interval: Duration::from_secs(env_u64("APB_GW_PROBE_INTERVAL_SEC", 5)),
        probe_timeout: Duration::from_millis(env_u64("APB_GW_PROBE_TIMEOUT_MS", 2000)),
        fail_threshold: env_u64("APB_GW_FAIL_THRESHOLD", 3) as u32,
    });

    let initial_rules = match rules_file {
        Some(ref p) => ReplayEngine::load_file(p).unwrap_or_else(|e| {
            eprintln!("[gateway] fatal: failed to load replay rules: {e}");
            std::process::exit(1);
        }),
        None => Default::default(),
    };
    let replay = ReplayEngine::new(rules_file, initial_rules, Arc::clone(&gw_state))
        .unwrap_or_else(|e| {
            eprintln!("[gateway] fatal: invalid replay rules: {e}");
            std::process::exit(1);
        });

    let (shutdown_tx, shutdown_rx) = watch::channel(false);
    tokio::spawn(Arc::clone(&gw_state).run_health_loop(shutdown_rx.clone()));

    // SIGHUP reloads replay rules from disk without dropping any connections.
    #[cfg(unix)]
    {
        let replay_hup = Arc::clone(&replay);
        tokio::spawn(async move {
            let Ok(mut sig) =
                tokio::signal::unix::signal(tokio::signal::unix::SignalKind::hangup())
            else {
                return;
            };
            while sig.recv().await.is_some() {
                match replay_hup.reload_from_disk() {
                    Ok(n) => eprintln!("[gateway] reloaded {n} replay rule(s) on SIGHUP"),
                    Err(e) => eprintln!("[gateway] SIGHUP replay reload failed: {e}"),
                }
            }
        });
    }

    let proxy_listener = TcpListener::bind(listen_addr)
        .await
        .expect("bind proxy listener");
    let control_listener = TcpListener::bind(control_addr)
        .await
        .expect("bind control listener");

    eprintln!(
        "[gateway] listening proxy={} control={} active={} blue={} green={}",
        listen_addr,
        control_addr,
        gw_state.active_slot().as_str(),
        blue_url,
        green_url,
    );

    let proxy_client = new_proxy_client();
    let mut proxy_shutdown = shutdown_rx.clone();
    let proxy_state = Arc::clone(&gw_state);
    let proxy_replay = Arc::clone(&replay);
    let proxy_task = tokio::spawn(async move {
        loop {
            tokio::select! {
                _ = proxy_shutdown.changed() => {
                    if *proxy_shutdown.borrow() {
                        break;
                    }
                }
                accept = proxy_listener.accept() => {
                    let Ok((stream, peer_addr)) = accept else {
                        continue;
                    };
                    let _ = stream.set_nodelay(true);
                    let st = Arc::clone(&proxy_state);
                    let rp = Arc::clone(&proxy_replay);
                    let cli = proxy_client.clone();
                    tokio::spawn(async move {
                        let io = TokioIo::new(stream);
                        let svc = service_fn(move |req| {
                            handle_proxy(req, peer_addr, Arc::clone(&st), Arc::clone(&rp), cli.clone())
                        });
                        let mut builder = AutoServerBuilder::new(TokioExecutor::new());
                        builder.http1().preserve_header_case(true).title_case_headers(false);
                        let _ = builder.serve_connection_with_upgrades(io, svc).await;
                    });
                }
            }
        }
    });

    let mut ctrl_shutdown = shutdown_rx.clone();
    let ctrl_state = Arc::clone(&gw_state);
    let ctrl_replay = Arc::clone(&replay);
    let ctrl_task = tokio::spawn(async move {
        loop {
            tokio::select! {
                _ = ctrl_shutdown.changed() => {
                    if *ctrl_shutdown.borrow() {
                        break;
                    }
                }
                accept = control_listener.accept() => {
                    let Ok((stream, peer_addr)) = accept else {
                        continue;
                    };
                    let _ = stream.set_nodelay(true);
                    let st = Arc::clone(&ctrl_state);
                    let rp = Arc::clone(&ctrl_replay);
                    tokio::spawn(async move {
                        let io = TokioIo::new(stream);
                        let svc = service_fn(move |req| {
                            handle_control(req, peer_addr, Arc::clone(&st), Arc::clone(&rp))
                        });
                        let _ = AutoServerBuilder::new(TokioExecutor::new())
                            .serve_connection(io, svc)
                            .await;
                    });
                }
            }
        }
    });

    wait_for_shutdown_signal().await;
    eprintln!("[gateway] shutting down gracefully...");
    let _ = shutdown_tx.send(true);
    let _ = proxy_task.await;
    let _ = ctrl_task.await;

    let drain_sec = env_u64("APB_GW_SHUTDOWN_TIMEOUT_SEC", 30).clamp(1, 300);
    let deadline = tokio::time::Instant::now() + Duration::from_secs(drain_sec);
    loop {
        let st = gw_state.status().await;
        let total = st.blue.in_flight + st.green.in_flight;
        if total == 0 || tokio::time::Instant::now() >= deadline {
            if total > 0 {
                eprintln!("[gateway] shutdown timeout reached with {total} in-flight request(s)");
            }
            break;
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    eprintln!("[gateway] stopped cleanly");
}

async fn wait_for_shutdown_signal() {
    #[cfg(unix)]
    {
        let mut term = tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate())
            .expect("install SIGTERM handler");
        tokio::select! {
            _ = tokio::signal::ctrl_c() => {}
            _ = term.recv() => {}
        }
    }
    #[cfg(not(unix))]
    {
        let _ = tokio::signal::ctrl_c().await;
    }
}
