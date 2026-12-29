//! Server-side RFC 6455 transport shared by terminal and MQTT endpoints.
//! The endpoint authenticates the request, checks Origin and chooses the
//! subprotocol before accepting. No extensions are negotiated.
mod frame;
pub use frame::*;

use base64::{
    Engine as _, alphabet,
    engine::general_purpose::{GeneralPurpose, PAD, STANDARD},
};
use http::{Method, Request, Response, StatusCode, header};
use hyper::upgrade::{OnUpgrade, Upgraded};
use hyper_util::rt::TokioIo;
use sha1::{Digest, Sha1};
use std::{fmt, io, time::Duration};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum UpgradeError {
    Ambiguous,
    Unsupported,
    Unavailable,
}

impl fmt::Display for UpgradeError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            Self::Ambiguous => "ambiguous WebSocket upgrade",
            Self::Unsupported => "unsupported WebSocket upgrade",
            Self::Unavailable => "WebSocket upgrade unavailable",
        })
    }
}

impl std::error::Error for UpgradeError {}

pub fn requested<B>(request: &Request<B>) -> bool {
    request
        .headers()
        .get(header::UPGRADE)
        .is_some_and(|v| v.as_bytes().eq_ignore_ascii_case(b"websocket"))
}

fn listed(value: &header::HeaderValue, name: &str) -> bool {
    value
        .as_bytes()
        .split(|b| *b == b',')
        .any(|item| item.trim_ascii().eq_ignore_ascii_case(name.as_bytes()))
}

pub fn offers<B>(request: &Request<B>, protocol: &str) -> bool {
    // Joining a missing protocol list in Go yields one empty field.
    if !request
        .headers()
        .contains_key(header::SEC_WEBSOCKET_PROTOCOL)
    {
        return protocol.is_empty();
    }
    request
        .headers()
        .get_all(header::SEC_WEBSOCKET_PROTOCOL)
        .iter()
        .any(|v| listed(v, protocol))
}

/// Validate an unambiguous version 13 upgrade. Like Go's StdEncoding, accept
/// nonzero trailing pad bits but require the standard alphabet and padding.
pub fn check<B>(request: &Request<B>) -> Result<(), UpgradeError> {
    const DECODER: GeneralPurpose = GeneralPurpose::new(
        &alphabet::STANDARD,
        PAD.with_decode_allow_trailing_bits(true),
    );
    let headers = request.headers();
    for name in [
        header::CONNECTION,
        header::UPGRADE,
        header::SEC_WEBSOCKET_KEY,
        header::SEC_WEBSOCKET_VERSION,
    ] {
        if headers.get_all(name).iter().count() != 1 {
            return Err(UpgradeError::Ambiguous);
        }
    }
    let key = headers[header::SEC_WEBSOCKET_KEY].as_bytes();
    if request.method() != Method::GET
        || !listed(&headers[header::CONNECTION], "upgrade")
        || !requested(request)
        || headers[header::SEC_WEBSOCKET_VERSION] != "13"
        || key.len() != 24
        || DECODER.decode_slice(key, &mut [0; 16]) != Ok(16)
    {
        return Err(UpgradeError::Unsupported);
    }
    Ok(())
}

fn response<B>(request: &Request<B>, protocol: &str) -> Result<Response<Vec<u8>>, UpgradeError> {
    check(request)?;
    // SHA-1 is the protocol's mandatory Sec-WebSocket-Accept transformation.
    let digest = Sha1::new()
        .chain_update(request.headers()[header::SEC_WEBSOCKET_KEY].as_bytes())
        .chain_update(b"258EAFA5-E914-47DA-95CA-C5AB0DC85B11")
        .finalize();
    let mut reply = Response::builder()
        .status(StatusCode::SWITCHING_PROTOCOLS)
        .header(header::UPGRADE, "websocket")
        .header(header::CONNECTION, "Upgrade")
        .header(header::SEC_WEBSOCKET_ACCEPT, STANDARD.encode(digest));
    if !protocol.is_empty() {
        if !offers(request, protocol) {
            return Err(UpgradeError::Unsupported);
        }
        reply = reply.header(header::SEC_WEBSOCKET_PROTOCOL, protocol);
    }
    reply
        .body(Vec::new())
        .map_err(|_| UpgradeError::Unsupported)
}

/// Return the HTTP response immediately. A separate task must await
/// [PendingUpgrade::within] so Hyper can flush the 101 before handing over
/// the socket, including any bytes it read beyond the request headers.
pub fn accept<B>(
    request: &mut Request<B>,
    protocol: &str,
) -> Result<(Response<Vec<u8>>, PendingUpgrade), UpgradeError> {
    let reply = response(request, protocol)?;
    let upgrade = request
        .extensions_mut()
        .remove::<OnUpgrade>()
        .ok_or(UpgradeError::Unavailable)?;
    Ok((reply, PendingUpgrade(upgrade)))
}

pub struct PendingUpgrade(OnUpgrade);

impl PendingUpgrade {
    pub async fn within(self, within: Duration) -> io::Result<TokioIo<Upgraded>> {
        tokio::time::timeout(within, self.0)
            .await?
            .map(TokioIo::new)
            .map_err(io::Error::other)
    }
}
