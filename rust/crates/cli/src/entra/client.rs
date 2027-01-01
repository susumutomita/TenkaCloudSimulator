//! Operator commands over the HTTPS API of a running directory.
use super::{Result, Stop, is_id, json_text, private::PrivateDirectory};
use crate::server::AbortOnDrop;
use http_body_util::{BodyExt, Full, Limited};
use hyper::{
    Request, Response,
    body::{Bytes, Incoming},
    client::conn::http1,
    header,
};
use hyper_util::rt::TokioIo;
use openssl::{
    ssl::{SslConnector, SslMethod, SslVersion},
    x509::{X509, store::X509StoreBuilder},
};
use serde::de::DeserializeOwned;
use serde_json::Value;
use std::{net::SocketAddrV4, pin::Pin, time::Duration};
use tokio::{net::TcpStream, time::timeout};
use tokio_openssl::SslStream;

const PATIENCE: Duration = Duration::from_secs(5);

/// The text of a private file of a directory, without the line end.
pub(super) fn field(root: &PrivateDirectory, name: &str) -> Result<String> {
    const LIMIT: usize = 16 << 10;
    root.look(name)
        .ok()
        .filter(|entry| entry.is_private_file(LIMIT as u64))
        .and_then(|entry| root.read(name, &entry, LIMIT))
        .filter(|data| (2..=LIMIT).contains(&data.len()) && data.ends_with(b"\n"))
        .and_then(|mut data| {
            data.pop();
            String::from_utf8(data).ok()
        })
        .ok_or_else(|| format!("invalid private Entra directory file: {name}"))
}

pub(super) fn private_directory(path: &str) -> Result<PrivateDirectory> {
    PrivateDirectory::exact(path)
        .ok_or_else(|| "registration requires a private absolute directory without symlinks".into())
}

/// What a command sends.
pub(super) enum Input<'a> {
    Nothing,
    Json(Value),
    Form(&'a [(&'a str, &'a str)]),
}

/// The address, the trust and the operator of one directory, from its files.
pub(super) struct Connection {
    pub(super) tenant: String,
    pub(super) graph: String,
    pub(super) operator: String,
    endpoint: SocketAddrV4,
    tls: SslConnector,
    stop: Stop,
}

impl Connection {
    pub(super) fn open(path: &str, stop: &Stop) -> Result<Self> {
        let root = private_directory(path)?;
        let endpoint = field(&root, "endpoint")?;
        let tenant = field(&root, "tenant-id")?;
        let graph = field(&root, "graph-id")?;
        let authority = field(&root, "ca.pem")?;
        let operator = field(&root, "admin-token")?;
        let endpoint = endpoint
            .strip_prefix("https://")
            .and_then(|address| address.parse().ok())
            .filter(|parsed: &SocketAddrV4| {
                parsed.ip().octets() == [127, 0, 0, 1]
                    && parsed.port() != 0
                    && format!("https://{parsed}") == endpoint
            })
            .ok_or(
                "registration requires an exact HTTPS endpoint on 127.0.0.1 with an explicit port",
            )?;
        if !is_id(&tenant)
            || !is_id(&graph)
            || operator.len() != 64
            || !operator.bytes().all(|b| b.is_ascii_hexdigit())
        {
            return Err("invalid Entra directory identifiers or operator token".into());
        }
        let certificate = authority
            .split_once("-----END CERTIFICATE-----")
            .filter(|(block, rest)| {
                block.contains("-----BEGIN CERTIFICATE-----") && rest.trim().is_empty()
            })
            .ok_or("expected one Entra directory CA")
            .map(|_| authority.as_bytes())?;
        Ok(Self {
            tenant,
            graph,
            operator,
            endpoint,
            tls: trust(certificate).ok_or("invalid Entra directory CA")?,
            stop: stop.clone(),
        })
    }

    // Only fixed paths and checked IDs enter the address. A failure has no
    // details, because an answer may repeat a credential.
    async fn send(
        &self,
        method: &str,
        path: &str,
        token: &str,
        input: Input<'_>,
        status: u16,
    ) -> Option<(Response<Incoming>, AbortOnDrop)> {
        let mut request = Request::builder()
            .method(method)
            .uri(path)
            .header(header::HOST, self.endpoint.to_string())
            .header(header::CONNECTION, "close");
        if !token.is_empty() {
            request = request.header(header::AUTHORIZATION, format!("Bearer {token}"));
        }
        let body = match input {
            Input::Nothing => String::new(),
            Input::Json(value) => {
                request = request.header(header::CONTENT_TYPE, "application/json");
                json_text(&value).ok()?
            }
            Input::Form(fields) => {
                let form = "application/x-www-form-urlencoded";
                request = request.header(header::CONTENT_TYPE, form);
                form_urlencoded::Serializer::new(String::new())
                    .extend_pairs(fields)
                    .finish()
            }
        };
        let request = request.body(Full::new(Bytes::from(body))).ok()?;
        let socket = TcpStream::connect(self.endpoint).await.ok()?;
        let tls = self.tls.configure().ok()?.into_ssl("127.0.0.1").ok()?;
        let mut stream = SslStream::new(tls, socket).ok()?;
        Pin::new(&mut stream).connect().await.ok()?;
        let (mut sender, connection) = http1::Builder::new()
            .max_buf_size(16 << 10)
            .title_case_headers(true)
            .handshake(TokioIo::new(stream))
            .await
            .ok()?;
        let connection = AbortOnDrop(tokio::spawn(connection).abort_handle());
        let response = sender.send_request(request).await.ok()?;
        (response.status() == status).then_some((response, connection))
    }

    /// Whether the directory answers with this status.
    pub(super) async fn done(
        &self,
        method: &str,
        path: &str,
        input: Input<'_>,
        status: u16,
    ) -> bool {
        let sent = timeout(
            PATIENCE,
            self.send(method, path, &self.operator, input, status),
        );
        tokio::select! {
            _ = self.stop.wait() => false,
            sent = sent => matches!(sent, Ok(Some(_))),
        }
    }

    /// The answer with this status, as the value that the caller expects.
    pub(super) async fn read<T: DeserializeOwned>(
        &self,
        method: &str,
        path: &str,
        token: &str,
        input: Input<'_>,
        status: u16,
    ) -> Option<T> {
        let answer = timeout(PATIENCE, async {
            let (response, _connection) = self.send(method, path, token, input, status).await?;
            let body = Limited::new(response.into_body(), 64 << 10);
            Some(body.collect().await.ok()?.to_bytes())
        });
        tokio::select! {
            _ = self.stop.wait() => None,
            answer = answer => serde_json::from_slice(&answer.ok()??).ok(),
        }
    }

    /// Takes a new application back, also after a signal.
    pub(super) async fn remove_application(&self, object: &str) -> bool {
        let path = format!("/v1.0/applications/{object}");
        let sent = self.send("DELETE", &path, &self.operator, Input::Nothing, 204);
        matches!(timeout(PATIENCE, sent).await, Ok(Some(_)))
    }
}

// Trusts only the directory's own authority. Its path length tells it from a
// certificate of a listener.
fn trust(authority: &[u8]) -> Option<SslConnector> {
    let certificate = X509::from_pem(authority).ok()?;
    let key = certificate.public_key().ok()?;
    if certificate.pathlen().is_none() || !certificate.verify(&key).ok()? {
        return None;
    }
    let mut roots = X509StoreBuilder::new().ok()?;
    roots.add_cert(certificate).ok()?;
    let mut tls = SslConnector::builder(SslMethod::tls_client()).ok()?;
    tls.set_cert_store(roots.build());
    tls.set_min_proto_version(Some(SslVersion::TLS1_3)).ok()?;
    Some(tls.build())
}

/// A name that Graph shows, in at most `limit` characters.
pub(super) fn is_name(name: &str, limit: usize) -> bool {
    !name.is_empty()
        && name.trim() == name
        && name.chars().count() <= limit
        && !name.chars().any(char::is_control)
}
