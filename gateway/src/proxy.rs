use std::collections::HashSet;
use std::net::SocketAddr;
use std::pin::Pin;
use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::task::{Context, Poll};

use bytes::{Bytes, BytesMut};
use http::header::{CONNECTION, CONTENT_LENGTH, HeaderName, HeaderValue, UPGRADE};
use http::{HeaderMap, Request, Response, StatusCode, Uri};
use http_body::{Body, Frame, SizeHint};
use http_body_util::combinators::BoxBody;
use http_body_util::{BodyExt, Full};
use hyper::body::Incoming;
use hyper_util::client::legacy::Client;
use hyper_util::client::legacy::connect::HttpConnector;
use hyper_util::rt::{TokioExecutor, TokioIo};
use tokio::net::TcpStream;

use crate::replay::{ReplayEngine, is_hop_by_hop};
use crate::state::GatewayState;

pub type BoxError = Box<dyn std::error::Error + Send + Sync>;
pub type ProxyBody = BoxBody<Bytes, BoxError>;
pub type ProxyClient = Client<HttpConnector, ProxyBody>;

pub fn new_proxy_client() -> ProxyClient {
    let mut connector = HttpConnector::new();
    connector.set_nodelay(true);
    Client::builder(TokioExecutor::new())
        .pool_idle_timeout(std::time::Duration::from_secs(90))
        .build(connector)
}

/// Decrements a slot's in-flight gauge when the response stream completes or drops.
struct TrackedBody<B> {
    inner: B,
    counter: Arc<AtomicUsize>,
}

impl<B> TrackedBody<B> {
    fn new(inner: B, counter: Arc<AtomicUsize>) -> Self {
        Self { inner, counter }
    }
}

impl<B> Drop for TrackedBody<B> {
    fn drop(&mut self) {
        self.counter.fetch_sub(1, Ordering::AcqRel);
    }
}

impl<B: Body<Data = Bytes> + Unpin> Body for TrackedBody<B>
where
    B::Error: Into<BoxError>,
{
    type Data = Bytes;
    type Error = BoxError;

    fn poll_frame(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Option<Result<Frame<Self::Data>, Self::Error>>> {
        Pin::new(&mut self.inner)
            .poll_frame(cx)
            .map_err(Into::into)
    }

    fn is_end_stream(&self) -> bool {
        self.inner.is_end_stream()
    }

    fn size_hint(&self) -> SizeHint {
        self.inner.size_hint()
    }
}

/// Replays an already-buffered prefix then streams the rest of Incoming untouched,
/// so requests exceeding replay max_body_bytes are never truncated or rejected.
struct PrefixedBody {
    prefix: Option<Bytes>,
    rest: Incoming,
}

impl Body for PrefixedBody {
    type Data = Bytes;
    type Error = BoxError;

    fn poll_frame(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Option<Result<Frame<Self::Data>, Self::Error>>> {
        if let Some(buf) = self.prefix.take() {
            if !buf.is_empty() {
                return Poll::Ready(Some(Ok(Frame::data(buf))));
            }
        }
        Pin::new(&mut self.rest)
            .poll_frame(cx)
            .map_err(Into::into)
    }
}

struct InFlightGuard {
    counter: Option<Arc<AtomicUsize>>,
}

impl InFlightGuard {
    fn acquire(counter: Arc<AtomicUsize>) -> Self {
        counter.fetch_add(1, Ordering::AcqRel);
        Self {
            counter: Some(counter),
        }
    }

    fn into_counter(mut self) -> Arc<AtomicUsize> {
        self.counter.take().expect("counter already transferred")
    }
}

impl Drop for InFlightGuard {
    fn drop(&mut self) {
        if let Some(ref c) = self.counter {
            c.fetch_sub(1, Ordering::AcqRel);
        }
    }
}

pub async fn handle_proxy(
    req: Request<Incoming>,
    peer_addr: SocketAddr,
    state: Arc<GatewayState>,
    replay: Arc<ReplayEngine>,
    client: ProxyClient,
) -> Result<Response<ProxyBody>, std::convert::Infallible> {
    let req_path = req.uri().path();
    if req_path == "/_internal" || req_path.starts_with("/_internal/") {
        return Ok(error_response(StatusCode::NOT_FOUND, "not found"));
    }
    let (_slot, base_url, counter) = state.active_target();
    let guard = InFlightGuard::acquire(counter);

    if is_upgrade_request(req.headers()) {
        return Ok(handle_upgrade(req, base_url, peer_addr, guard).await);
    }

    let method = req.method().clone();
    let path_and_query = req
        .uri()
        .path_and_query()
        .map(|pq| pq.as_str().to_string())
        .unwrap_or_else(|| "/".to_string());
    let path = req.uri().path().to_string();

    let upstream_uri = match format!("{base_url}{path_and_query}").parse::<Uri>() {
        Ok(u) => u,
        Err(e) => {
            return Ok(error_response(
                StatusCode::BAD_GATEWAY,
                &format!("invalid upstream uri: {e}"),
            ));
        }
    };

    let orig_headers = req.headers().clone();
    let preflight = replay.preflight(&method, &path, &orig_headers);

    let (parts, incoming_body) = req.into_parts();
    let forward_body: ProxyBody = match preflight {
        None => incoming_body.map_err(Into::into).boxed(),
        Some(pf) => {
            let declared_len = orig_headers
                .get(CONTENT_LENGTH)
                .and_then(|v| v.to_str().ok())
                .and_then(|s| s.parse::<usize>().ok());
            if let Some(len) = declared_len {
                if len > pf.max_body_bytes {
                    pf.record_dropped_size();
                    incoming_body.map_err(Into::into).boxed()
                } else {
                    match read_bounded(incoming_body, pf.max_body_bytes).await {
                        BoundedRead::Complete(buf) => {
                            replay.dispatch(
                                pf,
                                method.clone(),
                                path_and_query.clone(),
                                orig_headers.clone(),
                                buf.clone(),
                            );
                            Full::new(buf).map_err(|never| match never {}).boxed()
                        }
                        BoundedRead::Exceeded(prefix, rest) => {
                            pf.record_dropped_size();
                            PrefixedBody {
                                prefix: Some(prefix),
                                rest,
                            }
                            .boxed()
                        }
                        BoundedRead::Error(e) => {
                            return Ok(error_response(
                                StatusCode::BAD_REQUEST,
                                &format!("read request body: {e}"),
                            ));
                        }
                    }
                }
            } else {
                match read_bounded(incoming_body, pf.max_body_bytes).await {
                    BoundedRead::Complete(buf) => {
                        replay.dispatch(
                            pf,
                            method.clone(),
                            path_and_query.clone(),
                            orig_headers.clone(),
                            buf.clone(),
                        );
                        Full::new(buf).map_err(|never| match never {}).boxed()
                    }
                    BoundedRead::Exceeded(prefix, rest) => {
                        pf.record_dropped_size();
                        PrefixedBody {
                            prefix: Some(prefix),
                            rest,
                        }
                        .boxed()
                    }
                    BoundedRead::Error(e) => {
                        return Ok(error_response(
                            StatusCode::BAD_REQUEST,
                            &format!("read request body: {e}"),
                        ));
                    }
                }
            }
        }
    };

    let mut out_req = Request::builder().method(parts.method).uri(upstream_uri);
    if let Some(hdrs) = out_req.headers_mut() {
        copy_request_headers(&parts.headers, hdrs, peer_addr, false);
    }
    let out_req = match out_req.body(forward_body) {
        Ok(r) => r,
        Err(e) => {
            return Ok(error_response(
                StatusCode::BAD_GATEWAY,
                &format!("build upstream request: {e}"),
            ));
        }
    };

    match client.request(out_req).await {
        Ok(resp) => {
            let (mut rparts, rbody) = resp.into_parts();
            strip_response_hop_by_hop(&mut rparts.headers);
            let tracked = TrackedBody::new(rbody, guard.into_counter()).boxed();
            Ok(Response::from_parts(rparts, tracked))
        }
        Err(e) => Ok(error_response(
            StatusCode::BAD_GATEWAY,
            &format!("upstream unavailable: {e}"),
        )),
    }
}

enum BoundedRead {
    Complete(Bytes),
    Exceeded(Bytes, Incoming),
    Error(hyper::Error),
}

async fn read_bounded(mut body: Incoming, max_bytes: usize) -> BoundedRead {
    let mut buf = BytesMut::new();
    while let Some(next) = body.frame().await {
        match next {
            Err(e) => return BoundedRead::Error(e),
            Ok(frame) => {
                if let Ok(data) = frame.into_data() {
                    if buf.len().saturating_add(data.len()) > max_bytes {
                        buf.extend_from_slice(&data);
                        return BoundedRead::Exceeded(buf.freeze(), body);
                    }
                    buf.extend_from_slice(&data);
                }
            }
        }
    }
    BoundedRead::Complete(buf.freeze())
}

fn is_upgrade_request(headers: &HeaderMap) -> bool {
    if !headers.contains_key(UPGRADE) {
        return false;
    }
    headers
        .get_all(CONNECTION)
        .iter()
        .filter_map(|v| v.to_str().ok())
        .any(|v| {
            v.split(',')
                .any(|tok| tok.trim().eq_ignore_ascii_case("upgrade"))
        })
}

async fn handle_upgrade(
    mut client_req: Request<Incoming>,
    base_url: &str,
    peer_addr: SocketAddr,
    guard: InFlightGuard,
) -> Response<ProxyBody> {
    let base_uri = match base_url.parse::<Uri>() {
        Ok(u) => u,
        Err(e) => return error_response(StatusCode::BAD_GATEWAY, &format!("invalid base url: {e}")),
    };
    let host = match base_uri.host() {
        Some(h) => h.to_string(),
        None => return error_response(StatusCode::BAD_GATEWAY, "upstream missing host"),
    };
    let port = base_uri.port_u16().unwrap_or(80);
    let stream = match TcpStream::connect((host.as_str(), port)).await {
        Ok(s) => s,
        Err(e) => {
            return error_response(
                StatusCode::BAD_GATEWAY,
                &format!("upgrade connect failed: {e}"),
            );
        }
    };
    let _ = stream.set_nodelay(true);

    let (mut sender, conn) = match hyper::client::conn::http1::handshake(TokioIo::new(stream)).await {
        Ok(v) => v,
        Err(e) => {
            return error_response(
                StatusCode::BAD_GATEWAY,
                &format!("upgrade handshake failed: {e}"),
            );
        }
    };
    tokio::spawn(async move {
        let _ = conn.with_upgrades().await;
    });

    let path_and_query = client_req
        .uri()
        .path_and_query()
        .map(|pq| pq.as_str().to_string())
        .unwrap_or_else(|| "/".to_string());

    let mut up_req = Request::builder()
        .method(client_req.method().clone())
        .uri(path_and_query);
    if let Some(hdrs) = up_req.headers_mut() {
        copy_request_headers(client_req.headers(), hdrs, peer_addr, true);
    }
    let up_req = match up_req.body(http_body_util::Empty::<Bytes>::new()) {
        Ok(r) => r,
        Err(e) => return error_response(StatusCode::BAD_GATEWAY, &format!("upgrade req: {e}")),
    };

    let mut up_resp = match sender.send_request(up_req).await {
        Ok(r) => r,
        Err(e) => return error_response(StatusCode::BAD_GATEWAY, &format!("upgrade send: {e}")),
    };

    if up_resp.status() == StatusCode::SWITCHING_PROTOCOLS {
        let mut resp_builder = Response::builder().status(StatusCode::SWITCHING_PROTOCOLS);
        if let Some(hdrs) = resp_builder.headers_mut() {
            for (k, v) in up_resp.headers() {
                hdrs.append(k.clone(), v.clone());
            }
        }
        let counter = guard.into_counter();
        tokio::spawn(async move {
            let _drop_guard = InFlightGuard {
                counter: Some(counter),
            };
            let up_upgraded = match hyper::upgrade::on(&mut up_resp).await {
                Ok(u) => u,
                Err(_) => return,
            };
            let client_upgraded = match hyper::upgrade::on(&mut client_req).await {
                Ok(u) => u,
                Err(_) => return,
            };
            let mut up_io = TokioIo::new(up_upgraded);
            let mut client_io = TokioIo::new(client_upgraded);
            let _ = tokio::io::copy_bidirectional(&mut client_io, &mut up_io).await;
        });
        return resp_builder
            .body(Full::new(Bytes::new()).map_err(|never| match never {}).boxed())
            .unwrap_or_else(|_| error_response(StatusCode::BAD_GATEWAY, "build 101 failed"));
    }

    let (mut rparts, rbody) = up_resp.into_parts();
    strip_response_hop_by_hop(&mut rparts.headers);
    let tracked = TrackedBody::new(rbody, guard.into_counter()).boxed();
    Response::from_parts(rparts, tracked)
}

fn connection_nominated_headers(headers: &HeaderMap) -> HashSet<String> {
    let mut out = HashSet::new();
    for val in headers.get_all(CONNECTION) {
        if let Ok(s) = val.to_str() {
            for tok in s.split(',') {
                let t = tok.trim().to_ascii_lowercase();
                if !t.is_empty() {
                    out.insert(t);
                }
            }
        }
    }
    out
}

fn copy_request_headers(
    src: &HeaderMap,
    dst: &mut HeaderMap,
    peer_addr: SocketAddr,
    keep_upgrade: bool,
) {
    let nominated = connection_nominated_headers(src);
    for (name, val) in src {
        let lower = name.as_str().to_ascii_lowercase();
        if keep_upgrade && (lower == "connection" || lower == "upgrade") {
            dst.append(name.clone(), val.clone());
            continue;
        }
        if is_hop_by_hop(&lower) || nominated.contains(&lower) {
            continue;
        }
        dst.append(name.clone(), val.clone());
    }
    let ip = peer_addr.ip().to_string();
    let xff_name = HeaderName::from_static("x-forwarded-for");
    let merged = match dst.get(&xff_name).and_then(|v| v.to_str().ok()) {
        Some(existing) if !existing.is_empty() => format!("{existing}, {ip}"),
        _ => ip,
    };
    if let Ok(v) = HeaderValue::from_str(&merged) {
        dst.insert(xff_name, v);
    }
}

fn strip_response_hop_by_hop(headers: &mut HeaderMap) {
    let nominated = connection_nominated_headers(headers);
    let to_remove: Vec<HeaderName> = headers
        .keys()
        .filter(|k| {
            let lower = k.as_str().to_ascii_lowercase();
            is_hop_by_hop(&lower) || nominated.contains(&lower)
        })
        .cloned()
        .collect();
    for k in to_remove {
        headers.remove(k);
    }
}

pub fn error_response(status: StatusCode, msg: &str) -> Response<ProxyBody> {
    let body = serde_json::json!({
        "error": {
            "type": "gateway_error",
            "message": msg,
        }
    })
    .to_string();
    Response::builder()
        .status(status)
        .header(http::header::CONTENT_TYPE, "application/json")
        .body(
            Full::new(Bytes::from(body))
                .map_err(|never| match never {})
                .boxed(),
        )
        .unwrap()
}
