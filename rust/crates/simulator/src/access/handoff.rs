//! One-use references to a participant's STS session. The browser receives
//! neither the STS credential nor an independent local access token.
pub(crate) mod scope;
use super::{
    Access, Host, Input, Reply, cookie_expiry, digest, empty, error, fresh, internal, timestamp,
    unauthorized,
};
use http::{Response, header};
use tenka_sim_rules::handoff::{self as rules, Denial};

fn denied(why: Denial) -> Reply {
    match why {
        Denial::CredentialsRequired => error(403, "Participant STS credentials required"),
        Denial::InvalidParticipant => error(401, "Invalid participant session"),
        Denial::InvalidCode => error(401, "Invalid or expired handoff"),
        Denial::ExpiredParent => error(401, "Invalid or expired participant session"),
    }
}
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
    #[cfg(has_aws)]
    pub session: Option<tenka_sim_aws::sdk::Session>,
    pub name: String,
    pub expires: i64,
    pub inventory_available: bool,
    pub bind: Binder,
}

#[derive(Clone)]
pub(super) struct Binding {
    #[cfg(has_aws)]
    pub(super) session: Option<tenka_sim_aws::sdk::Session>,
    pub(super) name: String,
    pub(super) scope: Scope,
    pub(super) expires: i64,
    session_expires: i64,
    revalidate: Revalidate,
    /// The connections that pages of this sign-in hold open.
    #[cfg(has_machines)]
    pub(super) pages: super::terminal::bound::Pages,
}
impl Binding {
    /// Ends what the sign-in still holds open.
    pub(super) fn end(&self) {
        #[cfg(has_machines)]
        self.pages.end();
    }
}

/// Name the service that no route gives an owner, in the error format that its
/// client reads. This says nothing about the credentials.
#[cfg(has_aws)]
pub(super) fn unserved(r: &Input, service: &str) -> Reply {
    const CODE: &str = "UnsupportedOperation";
    let message = format!(
        "TenkaCloud Simulator does not serve signed {service} requests from this caller. The delegation policy does not give the service to the AWS Emulator."
    );
    let media = r.headers().get(header::CONTENT_TYPE);
    let media = media.and_then(|v| v.to_str().ok()).unwrap_or_default();
    if matches!(service, "cloudfront" | "route53")
        || media.starts_with("application/x-www-form-urlencoded")
    {
        return tenka_sim_aws::cloudformation::refuse(CODE, &message);
    }
    let media = match media {
        media if media.starts_with("application/x-amz-json-") => media,
        _ => "application/json",
    };
    Response::builder()
        .status(400)
        .header(header::CONTENT_TYPE, media)
        .header("x-amzn-errortype", CODE)
        .body(
            format!(
                "{}\n",
                serde_json::json!({"__type": CODE, "message": message})
            )
            .into_bytes(),
        )
        .unwrap()
}

pub(crate) fn sdk_error(r: &Input) -> Reply {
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
    // Signed Lambda SDK paths deliberately accept only short names and
    // no query. REST-JSON clients read the error type from a header.
    let path = percent_encoding::percent_decode_str(r.uri().path()).decode_utf8_lossy();
    if !json
        && (path == "/2015-03-31/functions"
            || path.starts_with("/2015-03-31/functions/")
            || path.starts_with("/2021-10-31/functions/"))
    {
        return Response::builder()
            .status(403)
            .header(header::CONTENT_TYPE, "application/json")
            .header("x-amzn-errortype", "UnrecognizedClientException")
            .body(
                format!("{}\n", serde_json::json!({"Type":"User","message":message})).into_bytes(),
            )
            .unwrap();
    }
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
        let browser = self.browser_key(r).is_some();
        let token = r
            .headers()
            .get("x-simulator-token")
            .is_some_and(|v| !v.is_empty());
        let participant = r
            .extensions()
            .get::<VerifiedParticipant>()
            .filter(|p| rules::verified(&p.name, browser, token))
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
        let Some((identity, revalidate)) =
            signed.and_then(|identity| (identity.bind)(&scope).map(|check| (identity, check)))
        else {
            return denied(Denial::CredentialsRequired);
        };
        let revalidated_at = revalidate(r).then(|| host.unix_millis());
        if let Err(why) = rules::issue(revalidated_at, identity.expires) {
            return denied(why);
        }
        let Some(code) = fresh(host) else {
            return internal();
        };
        let key = digest(code.as_bytes());
        let now = host.unix_millis();
        let expires = rules::expires(now, identity.expires);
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
                #[cfg(has_aws)]
                session: identity.session.clone(),
                name: identity.name.clone(),
                scope,
                expires,
                session_expires: identity.expires,
                revalidate,
                #[cfg(has_machines)]
                pages: Default::default(),
            },
        );
        drop(state);
        Response::builder()
            .header(header::CONTENT_TYPE, "application/json")
            .body(format!("{}\n", serde_json::json!({"Code":code,"ExpiresAt":date})).into_bytes())
            .unwrap()
    }

    pub(super) fn redeem(&self, host: &dyn Host, r: &Input, code: &str) -> Reply {
        if let Err(why) = rules::validate_code(code) {
            return denied(why);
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
            return denied(Denial::InvalidCode);
        };
        if let Err(why) = rules::redeem(host.unix_millis(), binding.expires) {
            return denied(why);
        }
        binding.expires =
            match rules::browser_expiry((binding.revalidate)(r), binding.session_expires) {
                Ok(expiry) => expiry,
                Err(why) => return denied(why),
            };
        let Some(token) = fresh(host) else {
            return internal();
        };
        let browser_key = digest(token.as_bytes());
        let old = self.browser_key(r);
        let destination = binding.scope.destination();
        let Some(expires) = cookie_expiry(binding.expires) else {
            return internal();
        };
        let now = host.unix_millis();
        if let Err(why) = rules::activate(now, binding.expires) {
            return denied(why);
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
        #[cfg(has_machines)]
        binding.pages.open(
            binding.expires.saturating_sub(now),
            old.and_then(|key| state.bound.remove(&key))
                .map(|b| b.pages),
        );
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
            if !super::rules::active(now, binding.expires) {
                state.revoke(&key);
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

#[test]
fn lambda_rest_refusal_keeps_the_sdk_error_type() {
    for path in [
        "/2015-03-31/functions?Marker=next",
        "/2015-03-31/functions%2Fdemo",
        "/2015-03-31/functions/demo?Qualifier=%24LATEST",
        "/2015-03-31/functions/arn%3Aaws%3Alambda%3Aus-east-1%3A000000000000%3Afunction%3Ademo",
        "/2021-10-31/functions/demo/url",
    ] {
        let request = http::Request::get(path).body(Vec::new()).unwrap();
        let response = sdk_error(&request);
        assert_eq!(response.status(), 403);
        assert_eq!(
            response.headers()["x-amzn-errortype"],
            "UnrecognizedClientException"
        );
        assert_eq!(response.headers()["content-type"], "application/json");
        assert_eq!(response.body(),b"{\"Type\":\"User\",\"message\":\"The local AWS credentials or signature are invalid or expired.\"}\n");
    }
    for path in ["/2015-03-31/functions-extra", "/2021-10-31/functions"] {
        let request = http::Request::get(path).body(Vec::new()).unwrap();
        assert_eq!(sdk_error(&request).headers()["content-type"], "text/xml");
    }
}
