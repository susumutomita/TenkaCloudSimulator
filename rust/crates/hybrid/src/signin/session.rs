//! The sign-out: at the client, and at the identity provider if it knows the session.
use super::{
    Service, binding, digest,
    metadata::Provider,
    pools::{Refusal, refusal, refuse},
    random,
    saml::{self, Assertion, NameId},
    service::{
        Cookies, LIMIT, LOGOUT_ACS, Pending, bind_browser, cookie, cookies, holds, posted,
        redirect, release_browser, return_to,
    },
};
use crate::{
    Input, Reply,
    clock::{self, Ctx},
    form::Form,
};
use anyhow::{Result, bail};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::HeaderMap;
use std::time::Duration;
use time::OffsetDateTime;

const SESSION: Duration = Duration::from_secs(60 * 60);
const WAITING: Duration = Duration::from_secs(60);

/// What a single sign-out needs to name the session of a user at the identity provider.
/// It grants nothing in the user pool.
#[derive(Clone)]
pub struct Session {
    pool: String,
    provider_name: String,
    trust: String,
    provider: Provider,
    name: NameId,
    index: String,
    until: OffsetDateTime,
}

/// One request for a sign-out that waits for its only answer.
pub struct Logout {
    browser: String,
    id: String,
    pool: String,
    client: String,
    address: String,
    provider: Provider,
    until: OffsetDateTime,
}

fn session_cookie(domain: &str) -> String {
    format!("tcs_session_{domain}")
}

impl Service {
    /// Replaces the session of the browser with the one of a new sign-in. Without a new
    /// one, a sign-out would end the session of the user before.
    #[expect(clippy::too_many_arguments, reason = "the parts of one sign-in")]
    pub(super) fn start_session(
        &self,
        headers: &HeaderMap,
        answer: &mut Cookies,
        domain: &str,
        pool: &str,
        pending: &Pending,
        assertion: &Assertion,
        signs_out: bool,
    ) -> Result<()> {
        let end = clock::now() + SESSION;
        let until = assertion.session_end.map_or(end, |stated| stated.min(end));
        let secret = random()?;
        self.end_session(headers, answer, domain);
        let mut state = self.state();
        state
            .sessions
            .retain(|_, session| clock::now() < session.until);
        let named = super::address::printable(&assertion.session, 256);
        if !signs_out || !named || state.sessions.len() >= LIMIT {
            return Ok(()); // The user can still leave the application, not the provider.
        }
        let session = Session {
            pool: pool.into(),
            provider_name: pending.asked.get("identity_provider").into(),
            trust: pending.trust.clone(),
            provider: pending.provider.clone(),
            name: assertion.name.clone(),
            index: assertion.session.clone(),
            until,
        };
        state.sessions.insert(digest(&secret), session);
        drop(state);
        // The path covers the next sign-in, which has to find this session.
        let (name, path) = (session_cookie(domain), format!("/{domain}/"));
        answer.push(cookie(&name, &secret, &path, Some(until)));
        Ok(())
    }

    /// The session of the browser if it is current.
    fn session(&self, headers: &HeaderMap, domain: &str, pool: &str) -> Option<Session> {
        let state = self.state();
        let secrets = cookies(headers, &session_cookie(domain));
        let mut found = secrets
            .iter()
            .filter_map(|s| state.sessions.get(&digest(s)));
        found
            .find(|session| session.pool == pool && clock::now() < session.until)
            .cloned()
    }

    /// Forgets the session of the browser and tells whether there was one.
    fn end_session(&self, headers: &HeaderMap, answer: &mut Cookies, domain: &str) -> bool {
        let name = session_cookie(domain);
        let secrets = cookies(headers, &name);
        if secrets.is_empty() {
            return false;
        }
        answer.push(cookie(&name, "", &format!("/{domain}/"), None));
        let mut state = self.state();
        let before = state.sessions.len();
        for secret in secrets {
            state.sessions.remove(&digest(secret));
        }
        state.sessions.len() < before
    }

    pub(super) fn logout(
        &self,
        ctx: &Ctx,
        request: &Input,
        domain: &str,
        answer: &mut Cookies,
    ) -> Result<Reply> {
        let asked = Form::parse(request.uri().query().unwrap_or_default());
        let one =
            |form: &Form| form.all("client_id").len() == 1 && form.all("logout_uri").len() == 1;
        let Some(asked) = asked.filter(one) else {
            bail!(refuse("A sign-out needs one client_id and one logout_uri."));
        };
        let (client, address) = (asked.get("client_id"), asked.get("logout_uri"));
        let headers = request.headers();
        // After an error, the browser keeps its session and can try again.
        let (pool, target, session) = self.decide(ctx, |pools| {
            let pool = binding::pool(ctx, pools, domain)?;
            let target = binding::sign_out(ctx, pools, &pool.id, client, address)?;
            let Some(session) = self.session(headers, domain, &pool.id) else {
                return Ok((pool, target, None));
            };
            // A provider that was removed or replaced since the sign-in does not know the
            // session. Another one with its name must not receive it either.
            let known = match binding::provider(ctx, pools, &pool.id, &session.provider_name) {
                Ok(provider) => {
                    provider.provider_type == "SAML"
                        && provider.trust() == session.trust
                        && provider.signs_out()
                }
                Err(error) if error.downcast_ref::<Refusal>().is_some() => false,
                Err(error) => return Err(error),
            };
            Ok((pool, target, known.then_some(session)))
        })?;
        let session = session.filter(|session| !session.provider.sign_out.is_empty());
        let Some(session) = session else {
            self.end_session(headers, answer, domain);
            return redirect(&target);
        };
        let relay = saml::relay()?;
        let sp = self.service_provider(domain, &pool.id);
        let (id, to) = sp.sign_out(&session.provider, &session.name, &session.index, &relay)?;
        let (secret, until) = (random()?, clock::now() + WAITING);
        let full = {
            let mut state = self.state();
            state
                .logouts
                .retain(|_, logout| clock::now() < logout.until);
            state.logouts.len() >= LIMIT
        };
        if full {
            let text = "Too many sign-outs are waiting for an identity provider.";
            bail!(refusal(503, text));
        }
        if !self.end_session(headers, answer, domain) {
            return redirect(&target); // Another tab has just signed out.
        }
        let logout = Logout {
            browser: digest(&secret),
            id,
            pool: pool.id,
            client: client.into(),
            address: address.into(),
            provider: session.provider,
            until,
        };
        self.state().logouts.insert(digest(&relay), logout);
        bind_browser(answer, domain, LOGOUT_ACS, &relay, &secret, until);
        redirect(&to)
    }

    pub(super) fn finish_logout(
        &self,
        ctx: &Ctx,
        request: &Input,
        domain: &str,
        answer: &mut Cookies,
    ) -> Result<Reply> {
        let Some(form) = posted(request, 24 << 10) else {
            bail!(refuse(
                "The identity provider's answer is not a SAML logout response."
            ));
        };
        let relay = form.get("RelayState");
        let pending = {
            let mut state = self.state();
            let key = digest(relay);
            let known = state.logouts.get(&key);
            let held = known.is_some_and(|l| holds(request.headers(), relay, &l.browser));
            held.then(|| state.logouts.remove(&key)).flatten()
        };
        let Some(pending) = pending.filter(|pending| clock::now() < pending.until) else {
            bail!(refuse("No sign-out of this browser waits for this answer."));
        };
        release_browser(answer, domain, LOGOUT_ACS, relay);
        let sp = self.service_provider(domain, &pending.pool);
        let raw = form.get("SAMLResponse").replace(['\r', '\n'], "");
        let confirmed = STANDARD
            .decode(raw)
            .is_ok_and(|raw| sp.signed_out(&pending.provider, &pending.id, &raw).is_ok());
        if !confirmed {
            bail!(refuse(
                "The identity provider did not confirm the sign-out."
            ));
        }
        // The client can have lost the address while the browser was away.
        let target = self.decide(ctx, |pools| {
            let pool = binding::pool(ctx, pools, domain)?;
            if pool.id != pending.pool {
                bail!(refuse(
                    "The domain moved to another user pool during the sign-out."
                ));
            }
            binding::sign_out(ctx, pools, &pool.id, &pending.client, &pending.address)
        })?;
        return_to("Sign-out complete", &target)
    }
}
