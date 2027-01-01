//! More HTTPS listeners on 127.0.0.1, for the addresses that the AWS Emulator, a
//! browser or a container needs besides the one of the simulator.
use crate::{Input, Reply, clock};
use anyhow::{Context, Result};
use http_body_util::{BodyExt, Full, LengthLimitError, Limited};
use hyper::{
    Request, Response, StatusCode, body::{Bytes, Incoming}, server::conn::http1,
    service::service_fn,
};
use hyper_util::rt::{TokioIo, TokioTimer};
use openssl::ssl::{Ssl, SslAcceptor};
use std::{
    convert::Infallible,
    net::{Ipv4Addr, SocketAddr},
    pin::Pin,
    sync::Arc,
    time::Duration,
};
use tokio::{
    net::{TcpListener, TcpStream},
    runtime::Handle,
    sync::{Semaphore, watch},
};
use tokio_openssl::SslStream;

const CONNECTIONS: usize = 256;

/// Answers one request on a thread that may wait.
pub type Handler = Arc<dyn Fn(Input) -> Reply + Send + Sync>;

/// Gives the certificate of a listener on 127.0.0.1 and of these host names. It
/// comes from the authority of the SDK profile.
pub type Certify = Arc<dyn Fn(&[String]) -> Result<SslAcceptor> + Send + Sync>;

/// What a listener accepts.
#[derive(Clone)]
pub struct Limits {
    /// The largest content of a request.
    pub body: usize,
    /// For the content of a request to arrive.
    pub arrival: Duration,
}

impl Default for Limits {
    fn default() -> Self {
        Self {
            body: 16 << 20,
            arrival: Duration::from_secs(60),
        }
    }
}

/// Opens a listener and serves it until `stop` changes to true. Port 0 takes a free
/// one. Without a certificate it speaks plain HTTP. It returns the address.
pub fn open(
    runtime: &Handle,
    port: u16,
    tls: Option<SslAcceptor>,
    limits: Limits,
    stop: watch::Receiver<bool>,
    handler: Handler,
) -> Result<SocketAddr> {
    let address = SocketAddr::from((Ipv4Addr::LOCALHOST, port));
    let bind = || -> Result<TcpListener> {
        let socket = tokio::net::TcpSocket::new_v4()?;
        #[cfg(unix)]
        socket.set_reuseaddr(true)?;
        socket.bind(address)?;
        Ok(socket.listen(1024)?)
    };
    let listener = {
        let _inside = runtime.enter();
        bind().with_context(|| format!("cannot listen on {address}"))?
    };
    let address = listener.local_addr()?;
    runtime.spawn(accept(listener, tls, limits, stop, handler));
    Ok(address)
}

async fn accept(
    listener: TcpListener,
    tls: Option<SslAcceptor>,
    limits: Limits,
    mut stop: watch::Receiver<bool>,
    handler: Handler,
) {
    let places = Arc::new(Semaphore::new(CONNECTIONS));
    loop {
        let Ok(place) = places.clone().acquire_owned().await else {
            return;
        };
        let socket = tokio::select! {
            accepted = listener.accept() => match accepted {
                Ok((socket, _)) => socket,
                Err(_) => {
                    tokio::time::sleep(clock::TICK).await;
                    continue;
                }
            },
            () = ended(&mut stop) => return,
        };
        let (tls, limits) = (tls.clone(), limits.clone());
        let (stop, handler) = (stop.clone(), handler.clone());
        tokio::spawn(async move {
            let _place = place;
            let _ = connection(socket, tls, limits, stop, handler).await;
        });
    }
}

async fn ended(stop: &mut watch::Receiver<bool>) {
    let _ = stop.wait_for(|stopped| *stopped).await;
}

async fn connection(
    socket: TcpStream,
    tls: Option<SslAcceptor>,
    limits: Limits,
    mut stop: watch::Receiver<bool>,
    handler: Handler,
) -> Result<()> {
    socket.set_nodelay(true)?;
    let service = service_fn(move |request| {
        let (limits, handler) = (limits.clone(), handler.clone());
        async move { Ok::<_, Infallible>(answer(request, limits, handler).await) }
    });
    let mut server = http1::Builder::new();
    server
        .timer(TokioTimer::new())
        .header_read_timeout(Duration::from_secs(30))
        .max_buf_size(64 << 10);
    macro_rules! serve {
        ($stream:expr) => {{
            let connection = server.serve_connection(TokioIo::new($stream), service);
            tokio::pin!(connection);
            tokio::select! {
                done = connection.as_mut() => done?,
                () = ended(&mut stop) => {
                    connection.as_mut().graceful_shutdown();
                    connection.await?;
                }
            }
        }};
    }
    match tls {
        Some(tls) => {
            let mut stream = SslStream::new(Ssl::new(tls.context())?, socket)?;
            tokio::time::timeout(Duration::from_secs(5), Pin::new(&mut stream).accept()).await??;
            serve!(stream)
        }
        None => serve!(socket),
    }
    Ok(())
}

async fn answer(
    request: Request<Incoming>,
    limits: Limits,
    handler: Handler,
) -> Response<Full<Bytes>> {
    let plain = |status: StatusCode| {
        let text = status.canonical_reason().unwrap_or_default();
        crate::failure::plain(status, text)
    };
    let (parts, body) = request.into_parts();
    let content = tokio::time::timeout(
        limits.arrival,
        Limited::new(body, limits.body).collect(),
    );
    let reply = match content.await {
        Err(_) => plain(StatusCode::REQUEST_TIMEOUT),
        Ok(Err(error)) if error.is::<LengthLimitError>() => plain(StatusCode::PAYLOAD_TOO_LARGE),
        Ok(Err(_)) => plain(StatusCode::BAD_REQUEST),
        Ok(Ok(content)) => {
            let request = Request::from_parts(parts, content.to_bytes().to_vec());
            tokio::task::spawn_blocking(move || handler(request))
                .await
                .unwrap_or_else(|_| plain(StatusCode::INTERNAL_SERVER_ERROR))
        }
    };
    reply.map(|body| Full::new(Bytes::from(body)))
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_listener_answers_bounds_its_requests_and_ends() {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    let (stop, stopped) = watch::channel(false);
    let limits = Limits {
        body: 4,
        ..Limits::default()
    };
    let handler: Handler = Arc::new(|request| Response::new(request.into_body()));
    let address = open(&Handle::current(), 0, None, limits, stopped, handler).unwrap();
    for (body, expected) in [("1234", "200"), ("12345", "413")] {
        let mut socket = TcpStream::connect(address).await.unwrap();
        let text = format!(
            "POST / HTTP/1.1\r\nhost: a\r\nconnection: close\r\ncontent-length: {}\r\n\r\n{body}",
            body.len()
        );
        socket.write_all(text.as_bytes()).await.unwrap();
        let mut answer = String::new();
        socket.read_to_string(&mut answer).await.unwrap();
        assert_eq!(answer.split(' ').nth(1), Some(expected), "{answer}");
    }
    stop.send_replace(true);
    for _ in 0..100 {
        if TcpStream::connect(address).await.is_err() {
            return;
        }
        tokio::time::sleep(clock::TICK).await;
    }
    panic!("the listener did not end");
}
