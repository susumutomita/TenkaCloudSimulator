//! Services whose requests and answers can be streams: a distribution, a function
//! URL or an API that a browser, a program or a container calls by its address. The
//! handler of a container (tenka_sim_workload::service::Handler) has the same form.
use super::{sniff, target::escapes};
use crate::clock;
use http::{HeaderValue, Method, StatusCode, header::HOST};
use http_body_util::{BodyExt, Empty, Full, combinators::UnsyncBoxBody};
use hyper::{
    Request, Response,
    body::{Bytes, Incoming},
    server::conn::http1,
    service::service_fn,
};
use hyper_util::rt::{TokioIo, TokioTimer};
use openssl::ssl::{NameType, Ssl, SslAcceptor};
use std::{
    convert::Infallible,
    net::{Ipv4Addr, SocketAddr},
    pin::Pin,
    sync::Arc,
    time::Duration,
};
use tokio::{
    io::{AsyncRead, AsyncWrite},
    net::{TcpListener, TcpStream},
    runtime::Handle,
    sync::{Semaphore, watch},
};
use tokio_openssl::SslStream;

pub type Error = Box<dyn std::error::Error + Send + Sync>;
pub type Body = UnsyncBoxBody<Bytes, Error>;
pub type Later<'a> = Pin<Box<dyn Future<Output = Response<Body>> + Send + 'a>>;

pub trait Site: Send + Sync {
    /// A caller that knows more about the connection states it as a `Viewer` in the
    /// extensions of the request.
    fn handle<'a>(&'a self, request: Request<Body>) -> Later<'a>;
}

/// The connection of a request.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Viewer {
    pub address: SocketAddr,
    /// The name that the client asked for when it opened a TLS connection.
    pub name: Option<String>,
}

pub fn full(data: impl Into<Bytes>) -> Body {
    Full::new(data.into())
        .map_err(|never| match never {})
        .boxed_unsync()
}

pub fn empty() -> Body {
    Empty::new().map_err(|never| match never {}).boxed_unsync()
}

pub fn incoming(body: Incoming) -> Body {
    body.map_err(Error::from).boxed_unsync()
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Unread {
    Large,
    Broken,
}

/// Reads a whole content of at most `limit` bytes.
pub async fn collect(body: Body, limit: usize) -> Result<Vec<u8>, Unread> {
    let (data, rest) = first(body, limit).await?;
    rest.map_or(Ok(data), |_| Err(Unread::Large))
}

/// Reads more than `limit` bytes, or everything. What follows them is the second
/// part of the answer.
pub async fn first(mut body: Body, limit: usize) -> Result<(Vec<u8>, Option<Body>), Unread> {
    let mut data = Vec::new();
    while let Some(frame) = body.frame().await {
        if let Ok(part) = frame.map_err(|_| Unread::Broken)?.into_data() {
            data.extend_from_slice(&part);
        }
        if data.len() > limit {
            return Ok((data, Some(body)));
        }
    }
    Ok((data, None))
}

pub fn bare(status: StatusCode) -> Response<Body> {
    let mut reply = Response::new(empty());
    *reply.status_mut() = status;
    reply
}

/// The answer that net/http writes for an error.
pub fn plain(status: StatusCode, message: &str) -> Response<Body> {
    crate::failure::plain(status, message).map(full)
}

/// The host of a request, as its client wrote it.
pub fn host<T>(request: &Request<T>) -> &str {
    request
        .headers()
        .get(HOST)
        .and_then(|value| value.to_str().ok())
        .unwrap_or_default()
}

const CONNECTIONS: usize = 256;

/// Takes an address of this machine for a listener.
pub fn bind(runtime: &Handle, port: u16) -> std::io::Result<TcpListener> {
    let _inside = runtime.enter();
    let socket = tokio::net::TcpSocket::new_v4()?;
    #[cfg(unix)]
    socket.set_reuseaddr(true)?;
    socket.bind(SocketAddr::from((Ipv4Addr::LOCALHOST, port)))?;
    socket.listen(1024)
}

/// How long the connections of a listener may still work after its end.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Ending {
    /// A request ends with its listener.
    AtOnce,
    /// A request gets its answer.
    Drained,
}

/// Serves a site until `stop` changes to true. Without a certificate it speaks plain
/// HTTP. It returns after the last answer if the listener is drained.
pub async fn serve(
    listener: TcpListener,
    tls: Option<SslAcceptor>,
    site: Arc<dyn Site>,
    mut stop: watch::Receiver<bool>,
    ending: Ending,
) {
    let places = Arc::new(Semaphore::new(CONNECTIONS));
    let mut connections = tokio::task::JoinSet::new();
    loop {
        let Ok(place) = places.clone().acquire_owned().await else {
            return;
        };
        let (socket, address) = tokio::select! {
            accepted = listener.accept() => match accepted {
                Ok(pair) => pair,
                Err(_) => {
                    tokio::time::sleep(clock::TICK).await;
                    continue;
                }
            },
            () = ended(&mut stop) => break,
        };
        while connections.try_join_next().is_some() {}
        let (tls, site, stop) = (tls.clone(), site.clone(), stop.clone());
        connections.spawn(async move {
            let _place = place;
            let _ = connection(socket, address, tls, site, stop).await;
        });
    }
    drop(listener);
    if ending == Ending::Drained {
        while connections.join_next().await.is_some() {}
    }
}

pub(crate) async fn ended(stop: &mut watch::Receiver<bool>) {
    let _ = stop.wait_for(|stopped| *stopped).await;
}

async fn connection(
    socket: TcpStream,
    address: SocketAddr,
    tls: Option<SslAcceptor>,
    site: Arc<dyn Site>,
    stop: watch::Receiver<bool>,
) -> anyhow::Result<()> {
    socket.set_nodelay(true)?;
    match tls {
        None => {
            let viewer = Viewer {
                address,
                name: None,
            };
            answer(socket, viewer, site, stop).await
        }
        Some(tls) => {
            let mut stream = SslStream::new(Ssl::new(tls.context())?, socket)?;
            tokio::time::timeout(Duration::from_secs(5), Pin::new(&mut stream).accept()).await??;
            let name = stream.ssl().servername(NameType::HOST_NAME);
            let viewer = Viewer {
                address,
                name: name.map(Into::into),
            };
            answer(stream, viewer, site, stop).await
        }
    }
}

async fn answer(
    stream: impl AsyncRead + AsyncWrite + Unpin + Send + 'static,
    viewer: Viewer,
    site: Arc<dyn Site>,
    mut stop: watch::Receiver<bool>,
) -> anyhow::Result<()> {
    let service = service_fn(move |mut request: Request<Incoming>| {
        let site = site.clone();
        request.extensions_mut().insert(viewer.clone());
        async move {
            let head = request.method() == Method::HEAD;
            if !escapes(request.uri().path()) {
                return Ok::<_, Infallible>(unparsed());
            }
            let reply = site.handle(request.map(incoming)).await;
            Ok(if head {
                reply
            } else {
                sniff::typed(reply).await
            })
        }
    });
    let connection = http1::Builder::new()
        .timer(TokioTimer::new())
        .header_read_timeout(Duration::from_secs(10))
        .max_buf_size(64 << 10)
        .serve_connection(TokioIo::new(stream), service)
        .with_upgrades();
    tokio::pin!(connection);
    tokio::select! {
        done = connection.as_mut() => done?,
        () = ended(&mut stop) => {
            connection.as_mut().graceful_shutdown();
            connection.await?;
        }
    }
    Ok(())
}

/// What a listener of net/http answers before a handler sees the request.
fn unparsed() -> Response<Body> {
    let mut reply = Response::new(full("400 Bad Request"));
    *reply.status_mut() = StatusCode::BAD_REQUEST;
    set(&mut reply, "content-type", "text/plain; charset=utf-8");
    set(&mut reply, "connection", "close");
    reply
}

/// Sets a header of an answer whose value this program chose.
pub fn set(reply: &mut Response<Body>, name: &'static str, value: &str) {
    if let Ok(value) = HeaderValue::from_str(value) {
        reply.headers_mut().insert(name, value);
    }
}
