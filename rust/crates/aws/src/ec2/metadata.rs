//! Per-instance, in-memory metadata service. The embedding private transport
//! owns framing, header bounds and connection timeouts. This handler never
//! opens a connection, resolves an address or selects a role from user input.
#[cfg(test)]
mod tests;
use super::lease::Owner;
use anyhow::Result;
use http::{Method, Request, Response, StatusCode, header};
use std::{
    collections::{BTreeMap, VecDeque},
    fmt::Write,
    net::Ipv4Addr,
    sync::Mutex,
    time::Duration,
};
use tenka_sim_guest::{probe::passive, qga::Context};
use tokio::time::Instant;

const TTL: &str = "x-aws-ec2-metadata-token-ttl-seconds";
const TOKEN: &str = "x-aws-ec2-metadata-token";
const MAX_TOKENS: usize = 4096;

/// Trusted, fixed bindings for one simulator instance. The API dispatcher
/// handles only requests routed to the simulator API, returning None for
/// metadata. Missing local services and role paths return None. The entropy
/// provider must fill all 32 bytes from the embedding host on each success.
pub trait Routes: Send + Sync {
    fn random(&self, bytes: &mut [u8; 32]) -> Result<()>;
    fn api(&self, ctx: &Context, instance: &str, r: &Request<Vec<u8>>)
    -> Option<Response<Vec<u8>>>;
    fn role(&self, ctx: &Context, path: &str) -> Result<Option<String>>;
    fn engine(&self, ctx: &Context, r: &Request<Vec<u8>>) -> Option<Response<Vec<u8>>>;
    fn shell(&self, ctx: &Context, r: &Request<Vec<u8>>) -> Option<Response<Vec<u8>>>;
}

#[derive(Default)]
struct Tokens {
    expires: BTreeMap<String, Instant>,
    issued: VecDeque<String>,
}
impl Tokens {
    fn insert(&mut self, token: &str, expires: Instant) {
        self.expires.insert(token.to_owned(), expires);
        self.issued.push_back(token.to_owned());
        if self.issued.len() > MAX_TOKENS {
            let now = Instant::now();
            self.issued.retain(|k| {
                if self.expires.get(k).is_some_and(|t| now < *t) {
                    return true;
                }
                self.expires.remove(k);
                false
            });
        }
        if self.issued.len() > MAX_TOKENS
            && let Some(first) = self.issued.pop_front()
        {
            self.expires.remove(&first);
        }
    }
}

pub struct Service<R: Routes> {
    lifetime: Context,
    deadline: Instant,
    owner: Owner,
    ip: Ipv4Addr,
    hops: u8,
    routes: R,
    tokens: Mutex<Tokens>,
}

fn text(status: StatusCode, body: String) -> Response<Vec<u8>> {
    let mut r = Response::new(body.into_bytes());
    *r.status_mut() = status;
    r.headers_mut().insert(
        header::CONTENT_TYPE,
        header::HeaderValue::from_static("text/plain; charset=utf-8"),
    );
    r
}
fn error(status: StatusCode, message: &str) -> Response<Vec<u8>> {
    let mut r = text(status, format!("{message}\n"));
    r.headers_mut().insert(
        header::X_CONTENT_TYPE_OPTIONS,
        header::HeaderValue::from_static("nosniff"),
    );
    r
}
fn missing() -> Response<Vec<u8>> {
    error(StatusCode::NOT_FOUND, "404 page not found")
}

impl<R: Routes> Service<R> {
    pub fn new(
        parent: &Context,
        deadline: Instant,
        owner: Owner,
        ip: Ipv4Addr,
        hops: u8,
        routes: R,
    ) -> Result<Self> {
        let deadline = passive::deadline(Some(parent), Some(deadline), Instant::now())?;
        Ok(Self {
            lifetime: parent.child(deadline),
            deadline,
            owner,
            ip,
            hops,
            routes,
            tokens: Mutex::default(),
        })
    }
    pub fn lifetime(&self) -> &Context {
        &self.lifetime
    }
    pub fn close(&self) {
        self.lifetime.cancel()
    }
    /// The transport applies the token response hop limit to this connection
    /// before sending any response bytes, retaining it across subsequent calls.
    pub fn handle(
        &self,
        ctx: &Context,
        r: &Request<Vec<u8>>,
        set_hop_limit: impl FnOnce(u8),
    ) -> Response<Vec<u8>> {
        if self.lifetime.is_cancelled() {
            return error(StatusCode::SERVICE_UNAVAILABLE, "instance unavailable");
        }
        if let Some(response) = self.routes.api(ctx, &self.owner.instance, r) {
            return response;
        }
        let mut response = self.metadata(ctx, r, set_hop_limit);
        response.headers_mut().insert(
            header::CACHE_CONTROL,
            header::HeaderValue::from_static("no-store"),
        );
        response
    }
    fn metadata(
        &self,
        ctx: &Context,
        r: &Request<Vec<u8>>,
        set_hop_limit: impl FnOnce(u8),
    ) -> Response<Vec<u8>> {
        let path = percent_encoding::percent_decode_str(r.uri().path()).decode_utf8_lossy();
        if path == "/latest/api/token" {
            return self.issue(r, set_hop_limit);
        }
        let expires = r
            .headers()
            .get(TOKEN)
            .and_then(|v| v.to_str().ok())
            .and_then(|key| self.tokens.lock().unwrap().expires.get(key).copied());
        if expires.is_none_or(|t| Instant::now() >= t) {
            return error(StatusCode::UNAUTHORIZED, "token required");
        }
        match path.as_ref() {
            "/_simulator/database" => return self.routes.engine(ctx, r).unwrap_or_else(missing),
            "/_simulator/cloudshell" => return self.routes.shell(ctx, r).unwrap_or_else(missing),
            _ => (),
        }
        if r.method() != Method::GET {
            return error(StatusCode::METHOD_NOT_ALLOWED, "method");
        }
        let value = match path.as_ref() {
            "/latest/meta-data/instance-id" => self.owner.instance.clone(),
            "/latest/meta-data/public-hostname" => {
                format!("{}.simulator.invalid", self.owner.instance)
            }
            "/latest/meta-data/local-ipv4" => self.ip.to_string(),
            "/latest/meta-data/placement/region" => self.owner.region.clone(),
            _ => match self.routes.role(ctx, &path) {
                Ok(Some(value)) => value,
                Ok(None) => return missing(),
                Err(_) => {
                    return error(StatusCode::INTERNAL_SERVER_ERROR, "credentials unavailable");
                }
            },
        };
        text(StatusCode::OK, value)
    }
    fn issue(&self, r: &Request<Vec<u8>>, set_hop_limit: impl FnOnce(u8)) -> Response<Vec<u8>> {
        let ttl = r
            .headers()
            .get(TTL)
            .and_then(|v| v.to_str().ok())
            .and_then(|v| v.parse::<u64>().ok())
            .filter(|n| (1..=21600).contains(n));
        let forwarded = r
            .headers()
            .get("x-forwarded-for")
            .is_some_and(|v| !v.is_empty());
        let Some(ttl) = ttl.filter(|_| r.method() == Method::PUT && !forwarded) else {
            return error(StatusCode::BAD_REQUEST, "invalid token request");
        };
        let mut bytes = [0; 32];
        if self.routes.random(&mut bytes).is_err() {
            return error(StatusCode::INTERNAL_SERVER_ERROR, "token unavailable");
        }
        let mut token = String::with_capacity(64);
        for byte in bytes {
            write!(token, "{byte:02x}").unwrap();
        }
        let expires = (Instant::now() + Duration::from_secs(ttl)).min(self.deadline);
        self.tokens.lock().unwrap().insert(&token, expires);
        set_hop_limit(self.hops);
        let mut res = text(StatusCode::OK, token);
        res.headers_mut().insert(TTL, ttl.into());
        res
    }
}

impl<R: Routes> Drop for Service<R> {
    fn drop(&mut self) {
        self.close()
    }
}
