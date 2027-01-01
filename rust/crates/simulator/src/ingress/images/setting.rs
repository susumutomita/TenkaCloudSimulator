//! The form of the console that changes the tag mutability of a repository.
//! It works only for the operator, on the loopback listener of a simulator
//! with a login, and never through a proxy.
use super::super::{Host, Reply, Simulator, error};
use crate::Principal;
use http::{HeaderMap, HeaderValue, Method, Request, StatusCode, header};
use serde::Deserialize;
use std::net::SocketAddr;
use tenka_sim_catalog_integration::ecr::setting::{Editor, Refusal, Target};
use tenka_sim_rules::policy::ADMINISTRATOR;

#[cfg(test)]
mod tests;

pub(in crate::ingress) const PATH: &str = "/_simulator/v1/ecr/tag-mutability";
pub(in crate::ingress) const PROFILE: &str = "conditional-v1";
const QUERY: usize = 2048;
const BODY: usize = 128;

pub(in crate::ingress) struct Form {
    listener: SocketAddr,
    editor: Editor,
}

/// The only member of the body. Another one, or a second, is an error.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Change {
    #[serde(rename = "imageTagMutability")]
    mode: String,
}

impl Form {
    /// Browsers leave the default port out of the host, so the form has no
    /// exact host to compare on such a port.
    fn new(listener: SocketAddr, host: &dyn Host) -> Option<Self> {
        if !listener.ip().to_canonical().is_loopback() || matches!(listener.port(), 0 | 80 | 443) {
            return None;
        }
        let mut key = [0; 32];
        host.random(&mut key).ok()?;
        Some(Self {
            listener,
            editor: Editor(key),
        })
    }

    pub(in crate::ingress) fn admits(&self, principal: &Principal, r: &Request<Vec<u8>>) -> bool {
        let headers = r.headers();
        let own = self.listener.to_string();
        let proxied = headers.keys().any(|name| {
            let name = name.as_str();
            name == "forwarded" || name == "via" || name.starts_with("x-forwarded-")
        });
        let peer = r.extensions().get::<SocketAddr>();
        let origins = headers
            .get_all(header::ORIGIN)
            .iter()
            .map(HeaderValue::as_bytes)
            .collect::<Vec<_>>();
        let scheme = r.uri().scheme_str().unwrap_or("http");
        let origin = format!("{scheme}://{own}");
        principal.is_operator()
            && principal.selected == ADMINISTRATOR
            && principal.console_scope.is_none()
            && !proxied
            && headers.get(header::HOST).is_some_and(|host| *host == *own)
            && peer.is_some_and(|peer| peer.ip().to_canonical().is_loopback())
            && match origins.as_slice() {
                [] => r.method() != Method::PUT,
                [one] => *one == origin.as_bytes(),
                _ => false,
            }
    }
}

fn target(query: &str) -> Option<Target> {
    if query.len() > QUERY || !crate::access::valid_form(query.as_bytes()) {
        return None;
    }
    let pairs = form_urlencoded::parse(query.as_bytes()).collect::<Vec<_>>();
    let exact = |key: &str, most: usize| {
        let (_, value) = pairs.iter().find(|(name, _)| name == key)?;
        (1..=most)
            .contains(&value.len())
            .then(|| value.clone().into_owned())
    };
    let target = Target {
        region: exact("region", 32)?,
        registry: exact("registryId", 12)?,
        name: exact("repositoryName", 256)?,
        arn: exact("repositoryArn", 512)?,
    };
    (pairs.len() == 4).then_some(target)
}

/// The revision in the header, or an empty one without the header.
fn revision(headers: &HeaderMap) -> Option<&str> {
    let mut values = headers.get_all(header::IF_MATCH).iter();
    let Some(value) = values.next() else {
        return Some("");
    };
    let quoted = value.to_str().ok().filter(|_| values.next().is_none())?;
    let inner = quoted.strip_prefix('"')?.strip_suffix('"')?;
    (1..=126).contains(&inner.len()).then_some(inner)
}

fn json(headers: &HeaderMap) -> bool {
    let mut types = headers.get_all(header::CONTENT_TYPE).iter();
    let media = types.next().and_then(|value| value.to_str().ok());
    let Some((media, None)) = media.map(|media| (media, types.next())) else {
        return false;
    };
    let (media, charset) = media.split_once(';').unwrap_or((media, ""));
    let charset = charset.trim().trim_end_matches(';').to_ascii_lowercase();
    media.trim().eq_ignore_ascii_case("application/json")
        && matches!(&*charset, "" | "charset=utf-8" | "charset=\"utf-8\"")
        && !headers.contains_key(header::CONTENT_ENCODING)
}

fn change(r: &Request<Vec<u8>>) -> Result<String, Refusal> {
    if !json(r.headers()) {
        return Err(Refusal::MediaType);
    }
    if r.body().len() > BODY {
        return Err(Refusal::TooLarge);
    }
    let object = r.body().trim_ascii_start().starts_with(b"{");
    let change = serde_json::from_slice::<Change>(r.body());
    change
        .ok()
        .filter(|_| object)
        .map(|change| change.mode)
        .ok_or(Refusal::Invalid)
}

fn message(status: StatusCode, code: &str, message: &str) -> Reply {
    let body = serde_json::json!({"code": code, "message": message});
    let mut reply = error(status, &body.to_string());
    typed(&mut reply);
    reply
}

fn typed(reply: &mut Reply) {
    let json = HeaderValue::from_static("application/json");
    reply.headers_mut().insert(header::CONTENT_TYPE, json);
}

impl<H: Host> Simulator<H> {
    /// Offer the form on this listener, which must be the actual bound one.
    pub fn with_tag_setting(mut self, listener: SocketAddr) -> Self {
        if self.access.is_some() && !self.remote {
            self.tag_setting = Form::new(listener, &self.host);
        }
        self
    }

    pub(in crate::ingress) fn tag_setting(
        &self,
        form: &Form,
        principal: &Principal,
        r: &Request<Vec<u8>>,
    ) -> Reply {
        if form.admits(principal, r) && !matches!(*r.method(), Method::GET | Method::PUT) {
            let code = "MethodNotAllowed";
            let mut reply = message(StatusCode::METHOD_NOT_ALLOWED, code, "Use GET or PUT.");
            let allow = HeaderValue::from_static("GET, PUT");
            reply.headers_mut().insert(header::ALLOW, allow);
            return reply;
        }
        self.change_setting(form, principal, r)
            .unwrap_or_else(|refusal| {
                let (status, code, text) = refusal.answer();
                let status = StatusCode::from_u16(status);
                message(
                    status.unwrap_or(StatusCode::INTERNAL_SERVER_ERROR),
                    code,
                    text,
                )
            })
    }

    fn change_setting(
        &self,
        form: &Form,
        principal: &Principal,
        r: &Request<Vec<u8>>,
    ) -> Result<Reply, Refusal> {
        if !form.admits(principal, r) {
            return Err(Refusal::Denied);
        }
        let target = target(r.uri().query().unwrap_or_default()).ok_or(Refusal::Invalid)?;
        let headers = r.headers();
        let lock = || self._state.lock().map_err(|_| Refusal::Unavailable);
        let setting = if r.method() == Method::GET {
            if !r.body().is_empty()
                || headers.contains_key(header::TRANSFER_ENCODING)
                || headers.contains_key(header::IF_MATCH)
            {
                return Err(Refusal::Invalid);
            }
            form.editor.select(&*lock()?, &target)?
        } else {
            let revision = revision(headers).ok_or(Refusal::Invalid)?;
            let mode = change(r)?;
            form.editor
                .update(&mut *lock()?, &target, revision, &mode)?
        };
        let body = serde_json::json!({
            "region": target.region,
            "registryId": target.registry,
            "repositoryName": target.name,
            "repositoryArn": target.arn,
            "imageTagMutability": setting.mode,
        });
        let mut reply = error(StatusCode::OK, &body.to_string());
        typed(&mut reply);
        let tag = HeaderValue::from_str(&format!("\"{}\"", setting.revision))
            .map_err(|_| Refusal::Unavailable)?;
        reply.headers_mut().insert(header::ETAG, tag);
        Ok(reply)
    }
}
