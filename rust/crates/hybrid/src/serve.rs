//! More HTTPS listeners on 127.0.0.1, for the addresses that the AWS Emulator, a
//! browser or a container needs besides the one of the simulator.
use crate::{
    Input, Reply,
    browser::site::{self, Body, Ending, Later, Site, Unread, collect, full, plain},
};
use anyhow::{Context, Result};
use hyper::{Request, StatusCode};
use openssl::ssl::SslAcceptor;
use std::{net::SocketAddr, sync::Arc, time::Duration};
use tokio::{runtime::Handle, sync::watch};

/// Answers one request on a thread that may wait.
pub type Handler = Arc<dyn Fn(Input) -> Reply + Send + Sync>;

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
    let listener =
        site::bind(runtime, port).with_context(|| format!("cannot listen on 127.0.0.1:{port}"))?;
    let address = listener.local_addr()?;
    let site = Arc::new(Bounded { limits, handler });
    runtime.spawn(site::serve(listener, tls, site, stop, Ending::Drained));
    Ok(address)
}

/// A handler that gets the whole content of a request.
pub struct Bounded {
    pub limits: Limits,
    pub handler: Handler,
}

impl Site for Bounded {
    fn handle<'a>(&'a self, request: Request<Body>) -> Later<'a> {
        Box::pin(async move {
            let (parts, body) = request.into_parts();
            let content = collect(body, self.limits.body);
            match tokio::time::timeout(self.limits.arrival, content).await {
                Err(_) => refuse(StatusCode::REQUEST_TIMEOUT),
                Ok(Err(Unread::Large)) => refuse(StatusCode::PAYLOAD_TOO_LARGE),
                Ok(Err(Unread::Broken)) => refuse(StatusCode::BAD_REQUEST),
                Ok(Ok(content)) => {
                    let request = Request::from_parts(parts, content);
                    let handler = self.handler.clone();
                    tokio::task::spawn_blocking(move || handler(request))
                        .await
                        .map_or_else(
                            |_| refuse(StatusCode::INTERNAL_SERVER_ERROR),
                            |reply| reply.map(full),
                        )
                }
            }
        })
    }
}

fn refuse(status: StatusCode) -> hyper::Response<Body> {
    plain(status, status.canonical_reason().unwrap_or_default())
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_listener_answers_bounds_its_requests_and_ends() {
    use hyper::Response;
    use tokio::{
        io::{AsyncReadExt, AsyncWriteExt},
        net::TcpStream,
    };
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
        tokio::time::sleep(crate::clock::TICK).await;
    }
    panic!("the listener did not end");
}
