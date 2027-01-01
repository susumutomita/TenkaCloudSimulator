//! HTTP/1.1 on one connection that a listener of its own accepted, such as
//! that of a virtual machine to its metadata address.
use http::{Request, Response, StatusCode};
use http_body_util::{BodyExt, Full, Limited};
use hyper::{body::Bytes, server::conn::http1, service::service_fn};
use hyper_util::rt::{TokioIo, TokioTimer};
use std::{convert::Infallible, sync::Arc, time::Duration};
use tokio::{
    io::{AsyncRead, AsyncWrite},
    time::timeout,
};

const IDLE: Duration = Duration::from_secs(2);
const HEAD: usize = 16 << 10;
const BODY: usize = 16 << 20;
/// What one request may take, from its first body byte to its answer.
pub const EXCHANGE: Duration = Duration::from_secs(60);

pub type Handler = dyn Fn(&Request<Vec<u8>>) -> Response<Vec<u8>> + Send + Sync;

fn refuse(status: StatusCode) -> Response<Full<Bytes>> {
    let mut r = Response::default();
    *r.status_mut() = status;
    r
}

/// Answers requests until either side ends the connection. The handler may
/// block: it runs beside the threads of the runtime.
pub async fn serve(
    stream: impl AsyncRead + AsyncWrite + Unpin + Send + 'static,
    handler: Arc<Handler>,
) {
    let answer = service_fn(move |request: Request<hyper::body::Incoming>| {
        let handler = handler.clone();
        async move {
            let (parts, body) = request.into_parts();
            let Ok(body) = timeout(EXCHANGE, Limited::new(body, BODY).collect()).await else {
                return Ok::<_, Infallible>(refuse(StatusCode::REQUEST_TIMEOUT));
            };
            let Ok(body) = body else {
                return Ok(refuse(StatusCode::PAYLOAD_TOO_LARGE));
            };
            let request = Request::from_parts(parts, body.to_bytes().into());
            let work = tokio::task::spawn_blocking(move || handler(&request));
            Ok(match timeout(EXCHANGE, work).await {
                Ok(Ok(response)) => response.map(|body| Full::new(Bytes::from(body))),
                _ => refuse(StatusCode::INTERNAL_SERVER_ERROR),
            })
        }
    });
    // A guest that goes away in the middle of an answer is no fault of ours.
    let _ = http1::Builder::new()
        .timer(TokioTimer::new())
        .header_read_timeout(IDLE)
        .max_buf_size(HEAD)
        .serve_connection(TokioIo::new(stream), answer)
        // Of a connection that changes its protocol, what goes on with it.
        .with_upgrades()
        .await;
}
