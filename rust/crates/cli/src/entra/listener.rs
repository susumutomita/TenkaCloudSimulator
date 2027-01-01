//! A listener on 127.0.0.1 for the programs of one computer. Connections wait for
//! their peers on the reactor and handlers run on blocking threads, so that a
//! slow client holds up nobody else.
use super::pace::{Limits, Pace, Paced};
use crate::{
    profile::Transport,
    server::{AbortOnDrop, malformed_path},
};
use http_body_util::{BodyExt, Full};
use hyper::{
    Method, Response, StatusCode, Version,
    body::{Bytes, Incoming},
    header::{self, HeaderValue},
    http::request::Parts,
    server::conn::http1,
    service::service_fn,
};
use hyper_util::rt::TokioIo;
use openssl::ssl::{Ssl, SslAcceptor};
use std::{
    io,
    net::{Ipv4Addr, SocketAddr, SocketAddrV4},
    pin::Pin,
    sync::Arc,
    time::Duration,
};
use tenka_sim_entra::{Arrival, Reply, Request};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    net::{TcpListener, TcpStream},
    sync::watch,
    task::{JoinHandle, JoinSet},
    time::{sleep, timeout, timeout_at},
};
use tokio_openssl::SslStream;

pub(crate) type Handler = Arc<dyn Fn(Request) -> Reply + Send + Sync>;

/// This computer alone can connect, and the system picks the port.
pub(crate) const ANY_PORT: SocketAddrV4 = SocketAddrV4::new(Ipv4Addr::LOCALHOST, 0);

/// A handler sees at most this much and one byte of a longer body, which each of
/// them refuses.
const BODY: usize = 64 << 10;

#[derive(Clone, Copy, PartialEq, PartialOrd)]
enum Stage {
    Open,
    Finishing,
    Closed,
}

/// A bound port. Connections wait until `serve`.
pub(crate) struct Listener {
    socket: TcpListener,
    address: SocketAddr,
}

impl Listener {
    pub(crate) async fn bind(address: SocketAddrV4) -> io::Result<Self> {
        let socket = TcpListener::bind(address).await?;
        let address = socket.local_addr()?;
        Ok(Self { socket, address })
    }

    pub(crate) fn address(&self) -> SocketAddr {
        self.address
    }

    pub(crate) fn serve(
        self,
        tls: Option<SslAcceptor>,
        limits: Limits,
        handler: Handler,
    ) -> Server {
        let (stage, _) = watch::channel(Stage::Open);
        let (running, _) = watch::channel(());
        let endpoint = Endpoint {
            tls,
            limits,
            handler,
            stage: stage.subscribe(),
            running: running.subscribe(),
        };
        let task = tokio::spawn(accept(self.socket, endpoint));
        Server {
            stage,
            running,
            task,
        }
    }
}

/// What every connection of one listener needs.
#[derive(Clone)]
struct Endpoint {
    tls: Option<SslAcceptor>,
    limits: Limits,
    handler: Handler,
    stage: watch::Receiver<Stage>,
    /// Each running handler holds one.
    running: watch::Receiver<()>,
}

pub(crate) struct Server {
    stage: watch::Sender<Stage>,
    running: watch::Sender<()>,
    task: JoinHandle<Option<io::Error>>,
}

impl Server {
    /// Waits for the end of a listener that nobody asked to end.
    pub(crate) async fn failed(&mut self) -> String {
        match (&mut self.task).await {
            Ok(Some(error)) => format!("accept tcp4: {}", super::errno(&error)),
            _ => "the local listener stopped".into(),
        }
    }

    /// Ends every connection, and waits for the handlers that already run.
    pub(crate) async fn close(mut self) {
        self.stage.send_replace(Stage::Closed);
        if !self.task.is_finished() {
            let _ = (&mut self.task).await;
        }
        self.running.closed().await;
    }

    /// Lets the requests that already came finish within `patience`. Returns
    /// whether that was long enough.
    pub(crate) async fn finish(mut self, patience: Duration) -> bool {
        self.stage.send_replace(Stage::Finishing);
        let finished = timeout(patience, &mut self.task).await.is_ok();
        self.close().await;
        finished
    }
}

async fn accept(socket: TcpListener, mut endpoint: Endpoint) -> Option<io::Error> {
    let mut clients = JoinSet::new();
    let failure = loop {
        tokio::select! {
            biased;
            _ = endpoint.stage.changed() => break None,
            Some(_) = clients.join_next() => {}
            accepted = socket.accept() => match accepted {
                Ok((client, peer)) => {
                    clients.spawn(connection(client, peer, endpoint.clone()));
                }
                Err(error) if passes(&error) => sleep(Duration::from_millis(5)).await,
                Err(error) => break Some(error),
            }
        }
    };
    drop(socket);
    if failure.is_none() {
        tokio::select! {
            biased;
            _ = endpoint.stage.wait_for(|stage| *stage == Stage::Closed) => {}
            _ = async { while clients.join_next().await.is_some() {} } => {}
        }
    }
    clients.shutdown().await;
    failure
}

// Descriptors that other connections give back, or a client that left again.
fn passes(error: &io::Error) -> bool {
    use rustix::io::Errno;
    [
        Errno::MFILE,
        Errno::NFILE,
        Errno::CONNABORTED,
        Errno::CONNRESET,
        Errno::INTR,
    ]
    .iter()
    .any(|known| error.raw_os_error() == Some(known.raw_os_error()))
}

async fn connection(client: TcpStream, peer: SocketAddr, endpoint: Endpoint) {
    let _ = client.set_nodelay(true);
    let stream: Box<dyn Transport> = match &endpoint.tls {
        None => Box::new(client),
        Some(tls) => match timeout(endpoint.limits.head, secure(client, tls)).await {
            Ok(Ok(Some(stream))) => Box::new(stream),
            _ => return,
        },
    };
    let pace = Arc::new(Pace::new(endpoint.limits));
    let mut http = http1::Builder::new();
    http.half_close(true)
        .title_case_headers(true)
        .header_read_timeout(None)
        .max_header_size(endpoint.limits.head_bytes)
        .max_buf_size(2 * endpoint.limits.head_bytes);
    let stream = TokioIo::new(Paced::new(stream, pace.clone()));
    let mut stage = endpoint.stage.clone();
    let service =
        service_fn(move |request| exchange(request, peer, pace.clone(), endpoint.clone()));
    let connection = http.serve_connection(stream, service);
    tokio::pin!(connection);
    let finished = tokio::select! {
        _ = &mut connection => true,
        _ = stage.wait_for(|stage| *stage >= Stage::Finishing) => false,
    };
    if !finished {
        connection.as_mut().graceful_shutdown();
        let _ = connection.await;
    }
}

// A browser that was given http:// instead of https:// gets a readable answer.
async fn secure(
    mut client: TcpStream,
    tls: &SslAcceptor,
) -> io::Result<Option<impl Transport + use<>>> {
    let mut first = [0; 5];
    let count = client.peek(&mut first).await?;
    if [b"GET /", b"HEAD ", b"POST ", b"PUT /", b"OPTIO"].contains(&&first) && count == 5 {
        let _ = client.read(&mut [0; 4096]).await?;
        client
            .write_all(b"HTTP/1.0 400 Bad Request\r\n\r\nClient sent an HTTP request to an HTTPS server.\n")
            .await?;
        client.shutdown().await?;
        return Ok(None);
    }
    let mut stream = SslStream::new(Ssl::new(tls.context())?, client)?;
    Pin::new(&mut stream)
        .accept()
        .await
        .map_err(io::Error::other)?;
    Ok(Some(stream))
}

// An error ends the connection without an answer.
async fn exchange(
    request: hyper::Request<Incoming>,
    peer: SocketAddr,
    pace: Arc<Pace>,
    endpoint: Endpoint,
) -> Result<Response<Full<Bytes>>, &'static str> {
    let until = pace.hand_over();
    let (mut parts, body) = request.into_parts();
    if let Some(reason) = malformed(&parts) {
        return Ok(bad_request(reason));
    }
    let absolute = parts.uri.scheme().is_some() || parts.uri.authority().is_some();
    parts.extensions.insert(Arrival {
        peer,
        tls: endpoint.tls.is_some(),
        absolute,
    });
    let version = parts.version;
    let body = timeout_at(until, bounded(body))
        .await
        .ok()
        .flatten()
        .ok_or("the request is not complete")?;
    let request = Request::from_parts(parts, body);
    let Endpoint {
        handler, running, ..
    } = endpoint;
    let job = tokio::task::spawn_blocking(move || {
        let reply = handler(request);
        drop(running);
        reply
    });
    let _abort = AbortOnDrop(job.abort_handle());
    let mut reply = job.await.map_err(|_| "the handler did not answer")?;
    pace.rest();
    // The length of a longer answer is not known when its first bytes leave.
    if version == Version::HTTP_11
        && reply.body().len() > 2048
        && !reply.headers().contains_key(header::CONTENT_LENGTH)
    {
        reply.headers_mut().insert(
            header::TRANSFER_ENCODING,
            HeaderValue::from_static("chunked"),
        );
    }
    Ok(reply.map(|body| Full::new(Bytes::from(body))))
}

async fn bounded(mut body: Incoming) -> Option<Vec<u8>> {
    let mut bytes = Vec::new();
    while let Some(frame) = body.frame().await {
        if let Ok(data) = frame.ok()?.into_data() {
            bytes.extend_from_slice(&data[..data.len().min(BODY + 1 - bytes.len())]);
            if bytes.len() > BODY {
                break;
            }
        }
    }
    Some(bytes)
}

fn malformed(parts: &Parts) -> Option<&'static str> {
    match parts.headers.get_all(header::HOST).iter().count() {
        0 if parts.version == Version::HTTP_11 && parts.method != Method::CONNECT => {
            Some(": missing required Host header")
        }
        0 | 1 if !malformed_path(&parts.uri) => None,
        _ => Some(""),
    }
}

fn bad_request(reason: &str) -> Response<Full<Bytes>> {
    let mut reply = Response::new(Full::from(format!("400 Bad Request{reason}")));
    *reply.status_mut() = StatusCode::BAD_REQUEST;
    let text = HeaderValue::from_static("text/plain; charset=utf-8");
    reply.headers_mut().insert(header::CONTENT_TYPE, text);
    let close = HeaderValue::from_static("close");
    reply.headers_mut().insert(header::CONNECTION, close);
    reply
}
