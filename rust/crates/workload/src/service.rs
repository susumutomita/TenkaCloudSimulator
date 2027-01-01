//! HTTP services that connections of a container reach without a port of this
//! machine, and the client for the services on its loopback.
use crate::failure::Result;
use bytes::Bytes;
use http_body_util::{BodyExt, Empty, Full, combinators::UnsyncBoxBody};
use hyper::{Request, Response, StatusCode, body::Incoming};
use hyper_util::rt::{TokioIo, TokioTimer};
use openssl::{
    ssl::{Ssl, SslAcceptor, SslConnector, SslMethod, SslVersion},
    x509::{X509, store::X509StoreBuilder},
};
use std::{net::SocketAddr, pin::Pin, sync::Arc, time::Duration};
use tokio::{
    io::{AsyncRead, AsyncWrite},
    net::TcpStream,
    time::timeout,
};
use tokio_openssl::SslStream;

pub type Error = Box<dyn std::error::Error + Send + Sync>;
pub type Body = UnsyncBoxBody<Bytes, Error>;
pub type Reply<'a> = Pin<Box<dyn Future<Output = Response<Body>> + Send + 'a>>;

/// Answers the requests of a container.
pub trait Handler: Send + Sync {
    fn handle<'a>(&'a self, request: Request<Incoming>) -> Reply<'a>;
}

pub trait Stream: AsyncRead + AsyncWrite + Unpin + Send {}
impl<T: AsyncRead + AsyncWrite + Unpin + Send> Stream for T {}

pub fn full(data: impl Into<Bytes>) -> Body {
    Full::new(data.into())
        .map_err(|e| match e {})
        .boxed_unsync()
}

pub fn empty() -> Body {
    Empty::new().map_err(|e| match e {}).boxed_unsync()
}

pub fn incoming(body: Incoming) -> Body {
    body.map_err(Error::from).boxed_unsync()
}

/// The answer that net/http writes for an error.
pub fn refusal(status: StatusCode, message: &str) -> Response<Body> {
    let mut response = Response::new(full(format!("{message}\n")));
    *response.status_mut() = status;
    let headers = response.headers_mut();
    for (name, value) in [
        ("content-type", "text/plain; charset=utf-8"),
        ("x-content-type-options", "nosniff"),
    ] {
        headers.insert(name, http::HeaderValue::from_static(value));
    }
    response
}

/// The host of a request, as its client wrote it.
pub fn host<T>(request: &Request<T>) -> &str {
    request
        .headers()
        .get(http::header::HOST)
        .and_then(|value| value.to_str().ok())
        .or_else(|| request.uri().authority().map(|a| a.as_str()))
        .unwrap_or_default()
}

/// The host's side of a connection from a container.
#[derive(Clone)]
pub enum Target {
    /// A service on this machine.
    Address(SocketAddr),
    Service(Arc<dyn Handler>, Option<SslAcceptor>),
}

impl Target {
    pub(crate) async fn open(self) -> std::io::Result<Box<dyn Stream>> {
        Ok(match self {
            Self::Address(address) => Box::new(TcpStream::connect(address).await?),
            Self::Service(handler, tls) => {
                let (near, far) = tokio::io::duplex(64 << 10);
                tokio::spawn(serve(far, handler, tls));
                Box::new(near)
            }
        })
    }
}

const HEADER: Duration = Duration::from_secs(30);

pub(crate) async fn serve(
    stream: impl Stream + 'static,
    handler: Arc<dyn Handler>,
    tls: Option<SslAcceptor>,
) -> Option<()> {
    let stream: Box<dyn Stream> = match tls {
        None => Box::new(stream),
        Some(tls) => {
            let mut stream = SslStream::new(Ssl::new(tls.context()).ok()?, stream).ok()?;
            timeout(HEADER, Pin::new(&mut stream).accept())
                .await
                .ok()?
                .ok()?;
            Box::new(stream)
        }
    };
    let service = hyper::service::service_fn(move |request| {
        let handler = handler.clone();
        async move { Ok::<_, std::convert::Infallible>(handler.handle(request).await) }
    });
    hyper::server::conn::http1::Builder::new()
        .timer(TokioTimer::new())
        .header_read_timeout(HEADER)
        // A client may end its side before it reads the answer.
        .half_close(true)
        .serve_connection(TokioIo::new(stream), service)
        .with_upgrades()
        .await
        .ok()
}

/// Trust only the authorities of one PEM text.
pub fn trust(pem: &[u8]) -> Option<SslConnector> {
    let authorities = X509::stack_from_pem(pem).ok()?;
    if authorities.is_empty() {
        return None;
    }
    let mut roots = X509StoreBuilder::new().ok()?;
    for authority in authorities {
        roots.add_cert(authority).ok()?;
    }
    let mut tls = SslConnector::builder(SslMethod::tls_client()).ok()?;
    tls.set_cert_store(roots.build());
    tls.set_min_proto_version(Some(SslVersion::TLS1_2)).ok()?;
    Some(tls.build())
}

/// Send one request over a new connection, and check the name or the address
/// of the service in its certificate.
pub async fn send(
    address: SocketAddr,
    tls: &SslConnector,
    name: &str,
    request: Request<Body>,
) -> Result<Response<Incoming>, Error> {
    let stream = TcpStream::connect(address).await?;
    stream.set_nodelay(true)?;
    let mut stream = SslStream::new(tls.configure()?.into_ssl(name)?, stream)?;
    timeout(Duration::from_secs(10), Pin::new(&mut stream).connect()).await??;
    let (mut sender, connection) = hyper::client::conn::http1::Builder::new()
        .handshake(TokioIo::new(stream))
        .await?;
    // It ends when the answer was read, or when nobody reads it any more.
    tokio::spawn(connection.with_upgrades());
    Ok(sender.send_request(request).await?)
}
