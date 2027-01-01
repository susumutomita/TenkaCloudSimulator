//! HTTPS connections to one local port. They trust one authority only.
use crate::{Input, Reply, browser::site::Body};
use anyhow::{Context, Result, bail};
use http_body_util::{BodyExt, Full};
use hyper::{
    body::{Bytes, Incoming},
    client::conn::http1::{self, SendRequest},
};
use hyper_util::rt::TokioIo;
use openssl::{
    ssl::{SslConnector, SslMethod, SslVersion},
    x509::{X509, store::X509StoreBuilder},
};
use std::{
    net::{Ipv4Addr, SocketAddr},
    pin::Pin,
    sync::{Mutex, PoisonError},
    time::Duration,
};
use tokio::{net::TcpStream, time::Instant};
use tokio_openssl::SslStream;

const HANDSHAKE: Duration = Duration::from_secs(4);
const IDLE: Duration = Duration::from_secs(30);
const IDLE_CONNECTIONS: usize = 32;
/// The largest answer that is ever held.
pub const ANSWER_LIMIT: usize = 1 << 30;

type Sender = SendRequest<Full<Bytes>>;

pub struct Client {
    address: SocketAddr,
    tls: SslConnector,
    idle: Mutex<Vec<(Sender, Instant)>>,
}

impl Client {
    pub fn new(port: u16, authority: &[u8]) -> Result<Self> {
        let mut roots = X509StoreBuilder::new()?;
        let certificates = X509::stack_from_pem(authority).unwrap_or_default();
        if certificates.is_empty() {
            bail!("invalid local AWS Emulator CA");
        }
        for certificate in certificates {
            roots.add_cert(certificate)?;
        }
        let mut tls = SslConnector::builder(SslMethod::tls_client())?;
        tls.set_cert_store(roots.build());
        tls.set_min_proto_version(Some(SslVersion::TLS1_2))?;
        Ok(Self {
            address: (Ipv4Addr::LOCALHOST, port).into(),
            tls: tls.build(),
            idle: Mutex::default(),
        })
    }

    fn take(&self) -> Option<Sender> {
        let mut idle = self.idle.lock().unwrap_or_else(PoisonError::into_inner);
        idle.retain(|(sender, since)| !sender.is_closed() && since.elapsed() < IDLE);
        idle.pop().map(|(sender, _)| sender)
    }

    fn keep(&self, sender: Sender) {
        let mut idle = self.idle.lock().unwrap_or_else(PoisonError::into_inner);
        if idle.len() < IDLE_CONNECTIONS && !sender.is_closed() {
            idle.push((sender, Instant::now()));
        }
    }

    async fn open(&self) -> Result<SslStream<TcpStream>> {
        let socket = TcpStream::connect(self.address).await?;
        socket.set_nodelay(true)?;
        let tls = self
            .tls
            .configure()?
            .into_ssl(&self.address.ip().to_string())?;
        let mut stream = SslStream::new(tls, socket)?;
        tokio::time::timeout(HANDSHAKE, Pin::new(&mut stream).connect())
            .await
            .context("the TLS handshake took too long")??;
        Ok(stream)
    }

    async fn connect(&self) -> Result<Sender> {
        let (sender, connection) = http1::Builder::new()
            .title_case_headers(true)
            .handshake(TokioIo::new(self.open().await?))
            .await?;
        tokio::spawn(connection);
        Ok(sender)
    }

    /// Sends one request over a connection of its own, which can change to another
    /// protocol. It ends when the answer was read, or when nobody reads it any more.
    pub async fn stream(&self, request: http::Request<Body>) -> Result<http::Response<Incoming>> {
        let (mut sender, connection) = http1::Builder::new()
            .title_case_headers(true)
            .handshake(TokioIo::new(self.open().await?))
            .await?;
        tokio::spawn(connection.with_upgrades());
        Ok(sender.send_request(request).await?)
    }

    /// The certificate that the service has now.
    pub async fn certificate(&self) -> Result<X509> {
        let stream = self.open().await?;
        stream
            .ssl()
            .peer_certificate()
            .context("the AWS Emulator has no certificate")
    }

    /// The emulator can close a connection that waited, before it reads the request.
    /// Only such a request is sent again.
    pub async fn exchange(&self, request: Input, limit: usize) -> Result<Reply> {
        let mut request = request.map(|body| Full::new(Bytes::from(body)));
        let (reply, mut sender) = loop {
            let (mut sender, waited) = match self.take() {
                Some(sender) => (sender, true),
                None => (self.connect().await?, false),
            };
            if let Err(error) = sender.ready().await {
                if waited {
                    continue;
                }
                return Err(error.into());
            }
            match sender.try_send_request(request).await {
                Ok(reply) => break (reply, sender),
                Err(mut error) => match error.take_message() {
                    Some(unsent) if waited => request = unsent,
                    _ => return Err(error.into_error().into()),
                },
            }
        };
        let (parts, mut body) = reply.into_parts();
        let mut content = Vec::new();
        while let Some(frame) = body.frame().await {
            if let Ok(data) = frame?.into_data() {
                if content.len() + data.len() > limit.min(ANSWER_LIMIT) {
                    bail!("the answer of the AWS Emulator is too large");
                }
                content.extend_from_slice(&data);
            }
        }
        if sender.ready().await.is_ok() {
            self.keep(sender);
        }
        Ok(Reply::from_parts(parts, content))
    }
}
