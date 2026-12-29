//! Battle's bounded in-memory HTTP handler. Authentication and provider
//! composition are supplied by the caller, never read from request headers.
use super::{
    Deployment, Error, Receipt, Request as Input, decode,
    registry::{Registry, Source},
};
use crate::{probe::wire::Snapshot, probeclock::Clock, qga::Context};
use http::{
    Request, Response,
    header::{CACHE_CONTROL, CONTENT_TYPE},
};
use serde::Serialize;
use std::borrow::Cow;

#[cfg(test)]
mod tests;

trait Backend {
    fn configured(&self) -> bool;
    fn clock_domain(&self) -> &str;
    fn monotonic(&self) -> Option<&Clock>;
    fn resolve(&self, ctx: &Context, owner: &Deployment) -> Result<Receipt, Error>;
    async fn seal(&self, ctx: &Context, owner: &Deployment) -> Result<(bool, bool), Error>;
    fn dispatch(
        &self,
        handle: &str,
        slot: &str,
        action: &str,
        raw: &[u8],
    ) -> Result<Option<Snapshot>, Error>;
}
impl<S: Source> Backend for Registry<S> {
    fn configured(&self) -> bool {
        self.configured()
    }
    fn clock_domain(&self) -> &str {
        self.clock_domain()
    }
    fn monotonic(&self) -> Option<&Clock> {
        self.monotonic()
    }
    fn resolve(&self, ctx: &Context, owner: &Deployment) -> Result<Receipt, Error> {
        self.resolve(ctx, owner)
    }
    async fn seal(&self, ctx: &Context, owner: &Deployment) -> Result<(bool, bool), Error> {
        self.seal(ctx, owner).await
    }
    fn dispatch(
        &self,
        handle: &str,
        slot: &str,
        action: &str,
        raw: &[u8],
    ) -> Result<Option<Snapshot>, Error> {
        self.dispatch(handle, slot, action, raw)
    }
}

/// Supply the authenticated actor's operator role, before exercise identity
/// substitution. The outer transport still has to bound incoming streams.
pub async fn handle<S: Source>(
    registry: &Registry<S>,
    ctx: &Context,
    operator: bool,
    request: Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    serve(registry, ctx, operator, request).await
}

async fn serve(
    registry: &impl Backend,
    ctx: &Context,
    operator: bool,
    request: Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let clock = registry.monotonic();
    let inner = |req| async move {
        process(registry, clock, ctx, operator, req)
            .await
            .unwrap_or_else(error)
    };
    match clock {
        Some(c) => c.signed_handler_async(request, inner).await,
        None => inner(request).await,
    }
}

// Go URL.Path is decoded once, while the envelope uses URL.EscapedPath.
fn path(raw: &str) -> Result<Cow<'_, str>, Error> {
    if !raw.contains('%') {
        return Ok(Cow::Borrowed(raw));
    }
    let mut decoded = Vec::with_capacity(raw.len());
    let mut bytes = raw.bytes();
    let digit = |b: Option<u8>| {
        b.and_then(|b| char::from(b).to_digit(16))
            .ok_or(Error(400, "Bad Request"))
    };
    while let Some(b) = bytes.next() {
        decoded.push(if b == b'%' {
            (digit(bytes.next())? * 16 + digit(bytes.next())?) as u8
        } else {
            b
        });
    }
    Ok(Cow::Owned(String::from_utf8_lossy(&decoded).into_owned()))
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Availability<'a> {
    clock_domain: &'a str,
    configured: bool,
    protocol_version: i32,
}
#[derive(Serialize)]
struct Seal {
    joined: bool,
    sealed: bool,
}

async fn process(
    registry: &impl Backend,
    clock: Option<&Clock>,
    ctx: &Context,
    operator: bool,
    request: Request<Vec<u8>>,
) -> Result<Response<Vec<u8>>, Error> {
    let decoded = path(request.uri().path())?;
    match decode(
        operator,
        request.method().as_str(),
        &decoded,
        request.uri().query().unwrap_or_default(),
        request.body(),
        clock.is_some(),
    )? {
        Input::Clock { nonce } => {
            let c = clock.ok_or(Error(400, "Clock unavailable"))?;
            json(
                &c.sample(&nonce)
                    .map_err(|_| Error(400, "Invalid clock nonce"))?,
            )
        }
        Input::Availability => json(&Availability {
            clock_domain: registry.clock_domain(),
            configured: registry.configured(),
            protocol_version: if clock.is_some() { 2 } else { 1 },
        }),
        Input::Resolve { owner, .. } => json(&registry.resolve(ctx, &owner)?),
        Input::Seal { owner, .. } => {
            let (sealed, joined) = registry.seal(ctx, &owner).await?;
            json(&Seal { joined, sealed })
        }
        Input::Command {
            handle,
            slot,
            action,
            raw,
        } => json(&registry.dispatch(handle, slot, action, raw)?),
    }
}

fn error(Error(status, msg): Error) -> Response<Vec<u8>> {
    Response::builder()
        .status(status)
        .header(CACHE_CONTROL, "no-store")
        .header(CONTENT_TYPE, "text/plain; charset=utf-8")
        .header("x-content-type-options", "nosniff")
        .body(format!("{msg}\n").into_bytes())
        .expect("fixed status and headers")
}

fn json(value: &impl Serialize) -> Result<Response<Vec<u8>>, Error> {
    // Map responses above follow Go's lexical order. Receipts and snapshots
    // keep declared field order, including their nested structs.
    let mut bytes = serde_json::to_string(value)
        .map_err(|_| Error(500, "Internal Server Error"))?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029")
        .into_bytes();
    bytes.push(b'\n');
    Ok(Response::builder()
        .header(CACHE_CONTROL, "no-store")
        .header(CONTENT_TYPE, "application/json")
        .body(bytes)
        .expect("fixed headers"))
}
