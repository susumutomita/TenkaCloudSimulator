//! The simulator's own HTTPS endpoint. The service that owns a request decides
//! there whether the service role of a build may make it.
use crate::{
    routes::Session,
    service::{self, Body, empty, full},
    sign::{Request, dot_segment, sign},
};
use http_body_util::BodyExt;
use hyper::body::Incoming;
use openssl::ssl::SslConnector;
use std::{
    net::{Ipv4Addr, SocketAddr},
    time::Duration,
};
use time::OffsetDateTime;

/// The largest answer of a service other than S3.
const ANSWER: usize = 16 << 20;
/// The largest object that a build reads or writes. Everything is held in
/// memory, so this is far below AWS.
pub const OBJECT: usize = 256 << 20;

#[derive(Clone)]
pub struct Front {
    pub address: SocketAddr,
    pub ca: String,
    /// The port of this endpoint on the loopback of a container.
    pub port: u16,
    tls: SslConnector,
}

pub struct Answer {
    pub status: u16,
    pub headers: http::HeaderMap,
    pub body: Vec<u8>,
}

/// Read a whole body of at most `limit` bytes.
pub async fn read(mut body: Incoming, limit: usize) -> Option<Vec<u8>> {
    let mut data = Vec::new();
    while let Some(frame) = body.frame().await {
        if let Ok(part) = frame.ok()?.into_data() {
            if data.len() + part.len() > limit {
                return None;
            }
            data.extend_from_slice(&part);
        }
    }
    Some(data)
}

impl Front {
    /// Read the address and the CA of the simulator's HTTPS listener. In a
    /// container the listener has the same port, or 20443 if the container needs
    /// it for something else. No function URL of the emulator has 20443.
    pub fn new(address: &str, ca: &str) -> Result<Self, String> {
        let listener = address
            .parse::<SocketAddr>()
            .ok()
            .filter(|a| a.ip() == Ipv4Addr::LOCALHOST);
        let (Some(address), Some(tls)) = (listener, service::trust(ca.as_bytes())) else {
            return Err("containers require the HTTPS endpoint of --aws-sdk-dir".into());
        };
        let port = match address.port() {
            443 | 9001 => 20443, // the names of AWS and the Runtime API
            port => port,
        };
        Ok(Self {
            address,
            ca: ca.to_owned(),
            port,
            tls,
        })
    }

    /// Sign one request and read its whole answer. An error has no answer that
    /// its caller can use.
    pub async fn call(
        &self,
        session: &Session,
        now: OffsetDateTime,
        request: Request<'_>,
    ) -> Option<Answer> {
        if dot_segment(request.path) {
            return None;
        }
        let (wait, limit) = if request.service == "s3" {
            (Duration::from_secs(300), OBJECT)
        } else {
            (Duration::from_secs(30), ANSWER)
        };
        let (method, body) = (request.method.to_owned(), request.body.to_vec());
        let host = self.address.to_string();
        let (target, headers) = sign(session, &host, now, request);
        let mut builder = hyper::Request::builder()
            .method(method.as_str())
            .uri(target)
            .header("host", &host);
        for (name, value) in headers {
            builder = builder.header(name, value);
        }
        let sends = !body.is_empty() || matches!(method.as_str(), "POST" | "PUT");
        let body: Body = if sends { full(body) } else { empty() };
        let request = builder.body(body).ok()?;
        tokio::time::timeout(wait, async {
            let response = service::send(self.address, &self.tls, "127.0.0.1", request)
                .await
                .ok()?;
            let (parts, body) = response.into_parts();
            let body = read(body, limit).await?;
            (!parts.status.is_redirection()).then_some(Answer {
                status: parts.status.as_u16(),
                headers: parts.headers,
                body,
            })
        })
        .await
        .ok()?
    }
}
