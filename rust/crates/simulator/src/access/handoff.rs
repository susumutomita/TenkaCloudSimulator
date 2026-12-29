//! One-use references to a participant's STS session. The browser receives
//! neither the STS credential nor an independent local access token.
pub(crate) mod scope;
use super::{
    ADMIN, Access, Host, Input, Reply, cookie_expiry, digest, empty, error, fresh, internal,
    timestamp, unauthorized,
};
use http::{Response, header};
pub use scope::Scope;
use std::sync::Arc;
use time::format_description::well_known::Rfc3339;

pub(super) const PATH: &str = "/_simulator/v1/console-handoffs";

// Only a trusted STS verifier may supply this extension, after authentication
// of this specific request. Local simulator tokens cannot create a binding.
// The callback captures the original session and target, checks revocation on
// every use, and authorizes the exact resource for service requests.
pub(crate) type Revalidate = Arc<dyn Fn(&Input) -> bool + Send + Sync>;
pub(crate) type Binder = Arc<dyn Fn(&Scope) -> Option<Revalidate> + Send + Sync>;
#[derive(Clone)]
pub(crate) struct VerifiedParticipant {
    pub name: String,
    pub expires: i64,
    pub inventory_available: bool,
    pub bind: Binder,
}

#[derive(Clone)]
pub(super) struct Binding {
    pub(super) name: String,
    pub(super) scope: Scope,
    pub(super) expires: i64,
    session_expires: i64,
    revalidate: Revalidate,
}

fn sdk_error(r: &Input) -> Reply {
    let h = r.headers();
    let target = h
        .get("x-amz-target")
        .map(|v| v.as_bytes())
        .unwrap_or_default();
    let json = h
        .get(header::CONTENT_TYPE)
        .is_some_and(|v| v.as_bytes().starts_with(b"application/x-amz-json-"))
        || target.starts_with(b"AmazonSSM.")
        || target.starts_with(b"TrentService.");
    let message = "The local AWS credentials or signature are invalid or expired.";
    let (mime, body) = if json {
        (
            "application/x-amz-json-1.1",
            format!(
                "{}\n",
                serde_json::json!({"__type":"UnrecognizedClientException","message":message})
            ),
        )
    } else {
        (
            "text/xml",
            format!(
                "<ErrorResponse><Error><Type>Sender</Type><Code>InvalidClientTokenId</Code><Message>{message}</Message></Error></ErrorResponse>"
            ),
        )
    };
    Response::builder()
        .status(403)
        .header(header::CONTENT_TYPE, mime)
        .body(body.into_bytes())
        .unwrap()
}

impl Access {
    pub(super) fn signed_handoff<'a>(
        &self,
        r: &'a Input,
    ) -> Result<Option<&'a VerifiedParticipant>, Reply> {
        if r.uri().path() != PATH {
            return Ok(None);
        }
        let auth = r
            .headers()
            .get(header::AUTHORIZATION)
            .and_then(|v| v.to_str().ok())
            .unwrap_or_default();
        if !auth.contains("Credential=TCSIMASIA") && !auth.contains("Credential=TCSIMOPERATOR/") {
            return Ok(None);
        }
        if self.browser_key(r).is_some()
            || r.headers()
                .get("x-simulator-token")
                .is_some_and(|v| !v.is_empty())
        {
            return Err(sdk_error(r));
        }
        let participant = r
            .extensions()
            .get::<VerifiedParticipant>()
            .filter(|p| !p.name.is_empty() && p.name != ADMIN)
            .ok_or_else(|| sdk_error(r))?;
        Ok(Some(participant))
    }

    pub(super) fn issue_handoff(
        &self,
        host: &dyn Host,
        r: &Input,
        signed: Option<&VerifiedParticipant>,
    ) -> Reply {
        if r.method() != "POST" {
            return empty(405);
        }
        let scope = match scope::decode(r.body(), signed.is_some_and(|s| s.inventory_available)) {
            Ok(scope) => scope,
            Err(reply) => return reply,
        };
        let denied = || error(403, "Participant STS credentials required");
        let Some(identity) = signed else {
            return denied();
        };
        let Some(revalidate) = (identity.bind)(&scope) else {
            return denied();
        };
        if !revalidate(r) || host.unix_millis() >= identity.expires {
            return error(401, "Invalid participant session");
        }
        let Some(code) = fresh(host) else {
            return internal();
        };
        let key = digest(code.as_bytes());
        let now = host.unix_millis();
        let expires = identity.expires.min(now.saturating_add(60_000));
        let Some(date) = timestamp(expires).and_then(|t| t.format(&Rfc3339).ok()) else {
            return internal();
        };
        let Ok(mut state) = self.sessions.lock() else {
            return internal();
        };
        state.prune(now);
        if super::rules::full(state.pending.len(), false) {
            return error(429, "Console-handoff limit reached");
        }
        if key == self.operator || state.occupied(&key) {
            return internal();
        }
        state.pending.insert(
            key,
            Binding {
                name: identity.name.clone(),
                scope,
                expires,
                session_expires: identity.expires,
                revalidate,
            },
        );
        drop(state);
        Response::builder()
            .header(header::CONTENT_TYPE, "application/json")
            .body(format!("{}\n", serde_json::json!({"Code":code,"ExpiresAt":date})).into_bytes())
            .unwrap()
    }

    pub(super) fn redeem(&self, host: &dyn Host, r: &Input, code: &str) -> Reply {
        let invalid = || error(401, "Invalid or expired handoff");
        if code.len() != 64 {
            return invalid();
        }
        let key = digest(code.as_bytes());
        // Consume before checking the parent. Even a failed redemption spends
        // the code. No external callback runs while holding the session lock.
        let pending = {
            let Ok(mut state) = self.sessions.lock() else {
                return internal();
            };
            state.pending.remove(&key)
        };
        let Some(mut binding) = pending else {
            return invalid();
        };
        if host.unix_millis() >= binding.expires {
            return invalid();
        }
        if !(binding.revalidate)(r) {
            return error(401, "Invalid or expired participant session");
        }
        let Some(token) = fresh(host) else {
            return internal();
        };
        let browser_key = digest(token.as_bytes());
        let old = self.browser_key(r);
        let destination = binding.scope.destination();
        binding.expires = binding.session_expires;
        let Some(expires) = cookie_expiry(binding.expires) else {
            return internal();
        };
        let now = host.unix_millis();
        if now >= binding.expires {
            return error(401, "Invalid or expired participant session");
        }
        let Ok(mut state) = self.sessions.lock() else {
            return internal();
        };
        state.prune(now);
        if state.browser_full(old) {
            return error(429, "Browser-session limit reached");
        }
        if browser_key == key || browser_key == self.operator || state.occupied(&browser_key) {
            return internal();
        }
        if let Some(old) = old {
            state.revoke(&old)
        }
        state.bound.insert(browser_key, binding);
        drop(state);
        let response =
            Response::builder().header(header::SET_COOKIE, self.cookie(r, "", &token, &expires));
        if r.headers()
            .get(header::ACCEPT)
            .is_some_and(|v| v == "application/json")
        {
            response
                .header(header::CONTENT_TYPE, "application/json")
                .body(format!("{}\n", serde_json::json!({"Destination":destination})).into_bytes())
                .unwrap()
        } else {
            response
                .status(303)
                .header(header::LOCATION, destination)
                .body(Vec::new())
                .unwrap()
        }
    }

    pub(super) fn bound_browser(&self, r: &Input, now: i64) -> Result<Option<Binding>, Reply> {
        if r.headers()
            .get("x-simulator-token")
            .is_some_and(|v| !v.is_empty())
        {
            return Ok(None);
        }
        let Some(key) = self.browser_key(r) else {
            return Ok(None);
        };
        let binding = {
            let mut state = self.sessions.lock().map_err(|_| internal())?;
            let Some(binding) = state.bound.get(&key) else {
                return Ok(None);
            };
            if binding.expires <= now {
                state.bound.remove(&key);
                return Err(unauthorized(r));
            }
            binding.clone()
        };
        if !(binding.revalidate)(r) {
            return Err(unauthorized(r));
        }
        if !scope::allows(&binding.scope, r) {
            return Err(error(403, "Request outside console session scope"));
        }
        Ok(Some(binding))
    }
}
