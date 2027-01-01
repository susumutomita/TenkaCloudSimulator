//! The sign-in of a fixture: a signed request, a form with a login code and a
//! signed answer for the application.
use super::{
    AUTHN_REQUEST_LIFETIME,
    answer::{Assertion, NameId, PERSISTENT},
    fixture::{ASSERTION, Fixture, Pending, Session, State, Trust},
    moment::{Nanos, SECOND, seconds},
    page::{self, Page, Settings},
    redirect::Signed,
    request::{self, Expected},
    secret::{digest, hex, is_opaque, opaque, same},
    web::{Answer, LONGEST_QUERY, cookie, cookies, form, without_content},
};
use crate::{
    Request,
    claims::{Mapping, synthetic_email},
    signing::Unavailable,
};
use http::StatusCode;

const MOST_PENDING: usize = 12;
const MOST_SEEN: usize = 64;
const MOST_ATTEMPTS: usize = 6;
/// How long a session can be signed out.
const SESSION: Nanos = 5 * 60 * SECOND;

impl Fixture {
    pub(super) fn settings_url(&self) -> String {
        format!("{}/settings", self.public.sso_url)
    }

    pub(super) fn settings(&self, trust: &Trust) -> Result<Answer, String> {
        let fingerprint = hex(&digest(&self.public.signing_certificate_der));
        let page = Page::Settings(Settings {
            tenant: &self.public.tenant_id,
            entity_id: &trust.provider.entity_id,
            acs: &trust.provider.acs,
            logout_acs: &trust.provider.logout_acs,
            application: &trust.application,
            issuer: &self.public.issuer,
            sign_in: &self.public.sso_url,
            sign_out: &self.public.logout_url,
            metadata: &self.public.metadata_url,
            fingerprint: fingerprint.to_ascii_uppercase(),
            certificate_until: seconds(self.certificate_until),
            run_until: seconds(self.expires),
            named: self.include_name,
        });
        page::answer(&page, &self.settings_url(), &self.host)
    }

    fn refused(&self, trust: &Trust) -> Result<Answer, String> {
        if self.publish.is_none() {
            return Ok(Answer::refused(StatusCode::BAD_REQUEST));
        }
        let page = Page::Again {
            application: &trust.application,
            parallel: trust.most > 1,
        };
        let mut answer = page::answer(&page, &self.settings_url(), &self.host)?;
        answer.status = StatusCode::BAD_REQUEST;
        Ok(answer)
    }

    pub(super) fn begin(
        &self,
        trust: &Trust,
        state: &mut State,
        request: &Request,
        now: Nanos,
    ) -> Result<Answer, String> {
        let query = request.uri().query().unwrap_or_default();
        if !without_content(request) || query.len() > LONGEST_QUERY {
            return Ok(Answer::refused(StatusCode::BAD_REQUEST));
        }
        let accepted = self.requested(trust, query, now);
        let (browser, flow) = (opaque(&self.host)?, opaque(&self.host)?);
        let Some(request) = accepted else {
            return self.refused(trust);
        };
        let pending = Pending {
            expires: request.expires.min(self.expires),
            browser: digest(&browser),
            request,
        };
        if !self.keep(trust, state, &pending, now)? {
            return self.refused(trust);
        }
        state.pending.insert(flow.clone(), pending);
        let mut answer = if self.publish.is_some() {
            let form = page::SignIn {
                origin: &self.origin,
                tenant: &self.public.tenant_id,
                sign_in: &self.public.sso_url,
                flow: &flow,
                application: &trust.application,
                code_command: &state.code_command,
                ..page::SignIn::default()
            };
            page::answer(&Page::SignIn(form), &self.settings_url(), &self.host)?
        } else {
            page::once(&self.origin, &self.public.sso_url, &flow)
        };
        let age = AUTHN_REQUEST_LIFETIME.as_secs();
        answer
            .cookies
            .push(cookie(&self.cookie, &browser, Some(age)));
        Ok(answer)
    }

    /// Reads a request with the signature of the service provider.
    fn requested(&self, trust: &Trust, query: &str, now: Nanos) -> Option<request::SignIn> {
        let signed = Signed::read(query, false)?;
        if !trust
            .certificate
            .verifies(&signed.content, &signed.signature)
        {
            return None;
        }
        let expected = Expected {
            destination: &self.public.sso_url,
            entity_id: &trust.provider.entity_id,
            acs: &trust.provider.acs,
        };
        let request = request::sign_in(&signed.document, &expected, now)?;
        Some(request::SignIn {
            relay: signed.relay,
            ..request
        })
    }

    /// Makes room for a request and a code for its form. A new form takes the
    /// place of an abandoned one. Sessions stay.
    fn keep(
        &self,
        trust: &Trust,
        state: &mut State,
        new: &Pending,
        now: Nanos,
    ) -> Result<bool, String> {
        let id = &new.request.id;
        state.pending.retain(|_, pending| now < pending.expires);
        if !trust.current(now)
            || now >= new.expires
            || state.pending.len() >= MOST_PENDING
            || state.pending.values().any(|known| known.request.id == *id)
        {
            return Ok(false);
        }
        let Some(publish) = &self.publish else {
            return Ok(state.code.is_some());
        };
        state.sessions.retain(|_, session| now < session.until);
        state.seen.retain(|_, until| now < *until);
        if state.attempts >= MOST_ATTEMPTS
            || state.sessions.len() >= trust.most
            || state.seen.len() >= MOST_SEEN
            || state.seen.contains_key(id)
        {
            return Ok(false);
        }
        state.seen.insert(id.clone(), new.expires);
        state.pending.clear();
        state.code = None;
        let code = opaque(&self.host)?;
        if publish(&code) {
            state.code = Some(digest(&code));
        }
        Ok(state.code.is_some())
    }

    pub(super) fn finish(
        &self,
        trust: &Trust,
        state: &mut State,
        request: &Request,
        now: Nanos,
    ) -> Result<Answer, String> {
        let form = match form(request, &self.origin, &["code"]) {
            Ok(form) => form,
            Err(refused) => return Ok(refused),
        };
        let mut browsers = cookies(request.headers())
            .into_iter()
            .filter(|(name, _)| *name == self.cookie);
        let (browser, other) = (browsers.next(), browsers.next());
        let browser = browser.filter(|(_, value)| other.is_none() && is_opaque(value.as_bytes()));
        let open = state.pending.get(&form.flow).is_some_and(|pending| {
            let here = browser.is_some_and(|(_, v)| same(&digest(v), &pending.browser));
            here && now < pending.expires
        });
        let (Some(code), true) = (state.code, open) else {
            return self.refused(trust);
        };
        if !trust.current(now) || state.attempts >= MOST_ATTEMPTS {
            return self.refused(trust);
        }
        state.attempts += 1;
        if !is_opaque(&form.value) || !same(&digest(&form.value), &code) {
            return self.refused(trust);
        }
        // The code is used up before anything is decided or signed, also when
        // that fails.
        state.code = None;
        state.attempts = 0;
        let Some(pending) = state.pending.remove(&form.flow) else {
            return self.refused(trust);
        };
        state.pending.clear();
        // A role can be taken back while a form is open.
        let (tenant, user) = (&self.public.tenant_id, &self.public.object_id);
        let mapping = match &self.access {
            Some(access) => access.assertion_mapping(tenant, user),
            None => Some(Mapping::default()),
        };
        let Some(mapping) = mapping else {
            return Ok(Answer::refused(StatusCode::FORBIDDEN));
        };
        let request = pending.request;
        let Ok(response) = self.response(trust, state, &request.id, now, mapping) else {
            return Ok(Answer::refused(StatusCode::INTERNAL_SERVER_ERROR));
        };
        let relay = Some(request.relay.as_str()).filter(|relay| !relay.is_empty());
        let (acs, origin) = (&trust.provider.acs, &trust.acs_origin);
        let mut answer = page::back(acs, &response, relay, origin, &self.host)?;
        answer.cookies.push(cookie(&self.cookie, "", None));
        Ok(answer)
    }

    fn response(
        &self,
        trust: &Trust,
        state: &mut State,
        request: &str,
        now: Nanos,
        mapping: Mapping,
    ) -> Result<String, Unavailable> {
        let until = (now + ASSERTION).min(self.expires);
        let session_until = if trust.signs_out() {
            (now + SESSION)
                .min(self.expires)
                .min(trust.certificate.until)
        } else {
            until
        };
        // The user principal name of this user is its address, and its subject
        // is its object ID already.
        let from_directory =
            mapping.object_id_as_subject || mapping.upn_as_email || mapping.upn_as_name;
        if from_directory && !self.same_subject() {
            return Err(Unavailable::Failed);
        }
        let name = match mapping.upn_as_name {
            true => self.public.email.as_str(),
            false if self.include_name => "Synthetic user",
            false => "",
        };
        let issuer = &self.public.issuer;
        let audience = &trust.provider.entity_id;
        let session = format!("_{}", opaque(&self.host).map_err(|_| Unavailable::Failed)?);
        let subject = NameId {
            value: self.public.object_id.clone(),
            format: PERSISTENT.into(),
            qualifier: issuer.clone(),
            sp_qualifier: audience.clone(),
        };
        let assertion = Assertion {
            issuer: issuer.clone(),
            audience: audience.clone(),
            recipient: trust.provider.acs.clone(),
            request: request.into(),
            now,
            until,
            session_until: Some(session_until),
            session: session.clone(),
            subject: subject.clone(),
            tenant: self.public.tenant_id.clone(),
            object: self.public.object_id.clone(),
            email: self.public.email.clone(),
            name: name.into(),
        };
        let response = assertion.response(&self.signing, &self.host)?;
        if trust.signs_out() && now < session_until {
            let session_of = Session {
                name_id: subject,
                until: session_until,
            };
            state.sessions.insert(session, session_of);
        }
        Ok(response)
    }

    /// Tells whether the directory still has the user of this run.
    fn same_subject(&self) -> bool {
        self.access.as_ref().is_some_and(|access| {
            let (tenant, user) = access.subject();
            synthetic_email(&tenant, &user).as_ref() == Some(&self.public.email)
                && tenant == self.public.tenant_id
                && user == self.public.object_id
        })
    }
}
