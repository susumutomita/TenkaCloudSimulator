//! HTTPS requests to the hosts that the operator chose for functions. Redirects,
//! proxies and compression stay with the function: one request goes to one address.
use super::hosts::{NoAnswer, Way, is_public};
use crate::{Input, Reply, clock::Ctx};
use http::{HeaderValue, Method, header::HOST};
use http_body_util::{BodyExt, Full};
use hyper::{
    body::{Bytes, Incoming},
    client::conn::http1,
};
use hyper_util::rt::TokioIo;
use openssl::{
    ssl::{SslConnector, SslMethod, SslVersion},
    x509::{X509, X509VerifyResult, store::X509StoreBuilder},
};
use std::{
    net::{IpAddr, SocketAddr},
    pin::Pin,
    sync::OnceLock,
    time::Duration,
};
use tokio::{net::TcpStream, runtime::Handle, time::timeout};
use tokio_openssl::SslStream;

/// For one address and for its TLS handshake.
const CONNECT: Duration = Duration::from_secs(10);
/// How long the addresses of one family have before those of the other one.
const HEAD_START: Duration = Duration::from_millis(300);
const HEADERS: usize = 64 << 10;
/// The largest content of an answer, which is also the limit for a request.
pub const CONTENT: usize = 6 << 20;

/// The files in which a system keeps its authorities. The first one counts.
const SYSTEM: [&str; 6] = [
    "/etc/ssl/certs/ca-certificates.crt",
    "/etc/pki/tls/certs/ca-bundle.crt",
    "/etc/ssl/ca-bundle.pem",
    "/etc/pki/tls/cacert.pem",
    "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
    "/etc/ssl/cert.pem",
];

pub struct Https {
    runtime: Handle,
    /// PEM, or none for the authorities of the system.
    authorities: Option<Vec<X509>>,
    tls: OnceLock<SslConnector>,
    /// The name must lead to a public address.
    public: bool,
}

impl Https {
    /// For a host of the internet that the operator named.
    pub fn direct(runtime: Handle) -> Self {
        Self {
            runtime,
            authorities: None,
            tls: OnceLock::new(),
            public: false,
        }
    }

    /// For any host of the internet.
    pub fn public(runtime: Handle) -> Self {
        Self {
            public: true,
            ..Self::direct(runtime)
        }
    }

    /// For addresses of this computer, with the authorities in a PEM text. Nothing if
    /// there are none.
    pub fn local(runtime: Handle, authorities: &[u8]) -> Option<Self> {
        let authorities = X509::stack_from_pem(authorities).ok()?;
        (!authorities.is_empty()).then(|| Self {
            authorities: Some(authorities),
            ..Self::direct(runtime)
        })
    }

    /// The system's files are read when the first request needs them.
    fn tls(&self) -> Result<&SslConnector, openssl::error::ErrorStack> {
        if let Some(tls) = self.tls.get() {
            return Ok(tls);
        }
        let mut tls = SslConnector::builder(SslMethod::tls_client())?;
        tls.set_min_proto_version(Some(SslVersion::TLS1_2))?;
        match &self.authorities {
            Some(authorities) => {
                let mut roots = X509StoreBuilder::new()?;
                for authority in authorities {
                    roots.add_cert(authority.clone())?;
                }
                tls.set_cert_store(roots.build());
            }
            // OpenSSL itself follows this variable.
            None if std::env::var_os("SSL_CERT_FILE").is_some() => {}
            None => {
                let _ = SYSTEM.iter().any(|file| tls.set_ca_file(file).is_ok());
            }
        }
        Ok(self.tls.get_or_init(|| tls.build()))
    }

    async fn connect(&self, name: &str, port: u16) -> Result<TcpStream, String> {
        let found = tokio::net::lookup_host((name, port)).await;
        let addresses = found.map(Iterator::collect::<Vec<_>>).unwrap_or_default();
        let Some(first) = addresses.first().copied() else {
            return Err(format!("dial tcp: lookup {name}: no such host"));
        };
        let (first, second): (Vec<_>, Vec<_>) = addresses
            .into_iter()
            .partition(|address| address.is_ipv4() == first.is_ipv4());
        if second.is_empty() {
            return self.dial(&first).await;
        }
        let (sooner, later) = (self.dial(&first), async {
            tokio::time::sleep(HEAD_START).await;
            self.dial(&second).await
        });
        tokio::pin!(sooner, later);
        tokio::select! {
            stream = &mut sooner => match stream {
                Ok(stream) => Ok(stream),
                Err(reason) => later.await.map_err(|_| reason),
            },
            stream = &mut later => match stream {
                Ok(stream) => Ok(stream),
                Err(_) => sooner.await,
            },
        }
    }

    /// The first address that answers. The first failure is the reason.
    async fn dial(&self, addresses: &[SocketAddr]) -> Result<TcpStream, String> {
        let mut reason = None;
        for address in addresses {
            let failed = |what: String| format!("dial tcp {address}: {what}");
            let refused = match address.ip() {
                _ if !self.public => None,
                ip if !is_public(ip) => Some("the name does not lead to a public address"),
                ip if is_own(ip).await => Some("the name leads to this computer"),
                _ => None,
            };
            let error = match refused {
                Some(refused) => failed(refused.into()),
                None => match timeout(CONNECT, TcpStream::connect(address)).await {
                    Ok(Ok(stream)) => return Ok(stream),
                    Ok(Err(error)) => failed(format!("connect: {}", plain(&error))),
                    Err(_) => failed("i/o timeout".into()),
                },
            };
            reason.get_or_insert(error);
        }
        Err(reason.unwrap_or_default())
    }

    async fn open(&self, request: Input) -> Result<http::Response<Incoming>, String> {
        let authority = request.uri().authority().cloned();
        let authority = authority.ok_or("http: no Host in request URL")?;
        let name = authority.host().to_owned();
        let port = match authority.as_str()[name.len()..].strip_prefix(':') {
            Some(port) => port.parse().map_err(|_| "dial tcp: invalid port")?,
            None => 443,
        };
        let tls = self.tls().map_err(|error| error.to_string())?;
        let socket = self.connect(&name, port).await?;
        let _ = socket.set_nodelay(true);
        let stream = tls
            .configure()
            .and_then(|tls| tls.into_ssl(&name))
            .and_then(|tls| SslStream::new(tls, socket));
        let mut stream = stream.map_err(|error| error.to_string())?;
        match timeout(CONNECT, Pin::new(&mut stream).connect()).await {
            Ok(Ok(())) => {}
            Ok(Err(error)) => {
                return Err(untrusted(stream.ssl().verify_result(), &name)
                    .unwrap_or_else(|| format!("tls: {error}")));
            }
            Err(_) => return Err("net/http: TLS handshake timeout".into()),
        }
        let (mut sender, connection) = http1::Builder::new()
            .title_case_headers(true)
            .max_buf_size(HEADERS)
            .max_headers(HEADERS / 4)
            .handshake(TokioIo::new(stream))
            .await
            .map_err(|error| error.to_string())?;
        // It ends with the answer.
        tokio::spawn(connection);
        let host = HeaderValue::from_str(authority.as_str()).map_err(|error| error.to_string())?;
        let (mut head, body) = request.into_parts();
        let target = head
            .uri
            .path_and_query()
            .map_or("/", |target| target.as_str());
        head.uri = target.parse().map_err(|_| "invalid URI")?;
        head.headers.insert(HOST, host);
        if body.is_empty() && matches!(head.method, Method::POST | Method::PUT | Method::PATCH) {
            head.headers.insert("content-length", 0.into());
        }
        let request = http::Request::from_parts(head, Full::new(Bytes::from(body)));
        sender.send_request(request).await.map_err(broken)
    }

    async fn exchange(&self, ctx: &Ctx, request: Input) -> Result<Reply, NoAnswer> {
        let reply = tokio::select! {
            reply = self.open(request) => reply.map_err(NoAnswer::Unreachable)?,
            ended = ctx.end() => return Err(NoAnswer::Unreachable(ended.to_string())),
        };
        let (head, mut body) = reply.into_parts();
        let mut content = Vec::new();
        loop {
            let frame = tokio::select! {
                frame = body.frame() => frame,
                _ = ctx.end() => return Err(NoAnswer::Broken),
            };
            match frame {
                None => return Ok(Reply::from_parts(head, content)),
                Some(Err(_)) => return Err(NoAnswer::Broken),
                Some(Ok(frame)) => {
                    if let Ok(data) = frame.into_data() {
                        if content.len() + data.len() > CONTENT {
                            return Err(NoAnswer::Large);
                        }
                        content.extend_from_slice(&data);
                    }
                }
            }
        }
    }
}

impl Way for Https {
    fn send(&self, ctx: &Ctx, request: Input) -> Result<Reply, NoAnswer> {
        self.runtime.block_on(self.exchange(ctx, request))
    }
}

/// Only an address of this computer can be the one of a socket here.
async fn is_own(ip: IpAddr) -> bool {
    tokio::net::UdpSocket::bind((ip.to_canonical(), 0))
        .await
        .is_ok()
}

fn plain(error: &std::io::Error) -> String {
    match error.kind() {
        std::io::ErrorKind::ConnectionRefused => "connection refused".into(),
        std::io::ErrorKind::NetworkUnreachable => "network is unreachable".into(),
        std::io::ErrorKind::HostUnreachable => "no route to host".into(),
        _ => error.to_string(),
    }
}

/// Why an answer has no headers, in the words of net/http.
fn broken(error: hyper::Error) -> String {
    let reason = match std::error::Error::source(&error) {
        Some(source) => source.to_string(),
        None => error.to_string(),
    };
    if error.is_incomplete_message() || reason.contains("unexpected eof") {
        return "EOF".into();
    }
    let reason = match error.is_parse_too_large() {
        true => "net/http: server response headers exceeded 65536 bytes; aborted",
        false => &reason,
    };
    format!("net/http: HTTP/1.x transport connection broken: {reason}")
}

fn untrusted(result: X509VerifyResult, name: &str) -> Option<String> {
    let reason = match result.as_raw() {
        0 => return None,
        9 | 10 => "certificate has expired or is not yet valid".into(),
        18..=21 => "certificate signed by unknown authority".into(),
        62 | 64 => format!("certificate is not valid for {name}"),
        _ => result.error_string().to_owned(),
    };
    Some(format!("tls: failed to verify certificate: x509: {reason}"))
}
