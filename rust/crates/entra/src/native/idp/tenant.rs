//! The SAML issuer of a whole directory. It has no registrations of its own:
//! the settings of the applications in the directory decide each request. It
//! keeps no session of a browser, so that every sign-in needs a code.
use super::{
    TenantConfig, TenantPublication,
    address::{Destination, LocalReply, destination, loopback},
    answer::{Assertion, EMAIL_ADDRESS, Metadata, NameId, PERSISTENT, TRANSIENT, UNSPECIFIED},
    certificate::Certificate,
    forms::{Credentials, FIELDS, Form, Forms, LIFE, Redeemed},
    member::{Member, Secret},
    message::{self, Asked, Element},
    moment::{self, Nanos, SECOND},
    page::{self, Page, SignIn, Step, code_command},
    secret::{base64, base64_url, digest, opaque},
    web::{Answer, LONGEST_QUERY, admitted, cookie, cookies, form, pairs, single, without_content},
};
use crate::{
    Application, Applications, Certified, Host, Reply, Request, claims::synthetic_email,
    signing::Unavailable,
};
use http::{Method, StatusCode};
use percent_encoding::percent_decode_str;
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};

const ASSERTION: Nanos = 60 * SECOND;

pub struct Tenant {
    host: Host,
    applications: Arc<dyn Applications>,
    origin: String,
    local: Vec<LocalReply>,
    until: Nanos,
    publish: super::Publish,
    code_command: String,
    public: TenantPublication,
    /// The start of the name of every cookie. A browser sends the cookies of
    /// every directory on this computer to all of them.
    cookies: String,
    member: Member,
    secret: Secret,
    /// Never locked while the directory is asked or something is signed.
    forms: Mutex<Forms>,
}

impl Tenant {
    /// Publishes the first login code before it returns.
    pub fn new(config: TenantConfig, host: Host) -> Result<Self, String> {
        loopback(&config.origin, false)?;
        let (tenant_id, object_id) = config.applications.subject();
        let email = synthetic_email(&tenant_id, &object_id)
            .ok_or("noncanonical synthetic directory identity")?;
        let base = format!("{}/{tenant_id}", config.origin);
        let (member, secret) = Member::new(&email, &host)?;
        let tenant = Self {
            applications: config.applications,
            origin: config.origin,
            local: config.local_replies,
            until: Nanos::from(config.until) * SECOND,
            publish: config.publish,
            code_command: code_command(&config.code_file),
            cookies: format!("__Host-tcsim-saml-{tenant_id}-"),
            public: TenantPublication {
                tenant_id,
                object_id,
                email,
                issuer: format!("{base}/"),
                sign_in_url: format!("{base}/saml2"),
                metadata_url: format!("{base}/federationmetadata/2007-06/federationmetadata.xml"),
            },
            member,
            secret,
            host,
            forms: Mutex::default(),
        };
        tenant.forms().rotate(&tenant.publish, &tenant.host)?;
        Ok(tenant)
    }

    /// What the user signs in with instead of a login code. The caller keeps it
    /// where only the owner can read it.
    pub fn member(&self) -> Member {
        self.member.clone()
    }

    pub fn public(&self) -> TenantPublication {
        self.public.clone()
    }

    /// Ends every open sign-in.
    pub fn close(&self) {
        self.forms().close();
    }

    /// Tells whether a path belongs to this issuer and not to Graph.
    pub fn handles(&self, path: &str) -> bool {
        let path: Vec<u8> = percent_decode_str(path).collect();
        self.at(&self.public.sign_in_url, &path, false)
            || self.at(&self.public.metadata_url, &path, true)
    }

    fn at(&self, address: &str, path: &[u8], any_case: bool) -> bool {
        let known = address.strip_prefix(&self.origin).unwrap_or_default();
        known.as_bytes() == path || any_case && known.as_bytes().eq_ignore_ascii_case(path)
    }

    /// No change of the forms stops halfway, so that they are usable even after
    /// a panic of another request.
    fn forms(&self) -> MutexGuard<'_, Forms> {
        self.forms.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Waits for the forms and then reads the clock, as the wait counts too.
    /// Gives nothing after the end of the run.
    fn enter(&self) -> Option<(MutexGuard<'_, Forms>, Nanos)> {
        let mut forms = self.forms();
        let now = moment::now(&self.host);
        if forms.closed || now >= self.until {
            return None;
        }
        forms.clean(now);
        Some((forms, now))
    }

    pub fn handle(&self, request: &Request) -> Reply {
        let answer = self.answer(request);
        answer
            .unwrap_or_else(|_| Answer::refused(StatusCode::INTERNAL_SERVER_ERROR))
            .reply()
    }

    fn answer(&self, request: &Request) -> Result<Answer, String> {
        let refused = |status| Ok(Answer::refused(status));
        let Some(path) = admitted(&self.origin, request) else {
            return refused(StatusCode::FORBIDDEN);
        };
        if self.enter().is_none() {
            return refused(StatusCode::GONE);
        }
        let query = request.uri().query().unwrap_or_default();
        let plain = *request.method() == Method::GET
            && without_content(request)
            && query.len() <= LONGEST_QUERY;
        if plain && self.at(&self.public.metadata_url, &path, true) {
            return Ok(self.metadata(query).unwrap_or_else(Answer::refused));
        }
        if !self.at(&self.public.sign_in_url, &path, false) {
            return refused(StatusCode::NOT_FOUND);
        }
        if plain {
            return self.receive(request, query);
        }
        if *request.method() == Method::POST {
            return self.finish(request);
        }
        refused(StatusCode::BAD_REQUEST)
    }

    /// Describes the issuer to one application, with the certificate that the
    /// application prefers.
    fn metadata(&self, query: &str) -> Result<Answer, StatusCode> {
        let parts = pairs(query.as_bytes()).filter(|parts| parts.len() == 1);
        let parts = parts.ok_or(StatusCode::BAD_REQUEST)?;
        let id = single(&parts, "appid").ok_or(StatusCode::BAD_REQUEST)?;
        let application = std::str::from_utf8(id)
            .ok()
            .and_then(|id| self.applications.by_client(id));
        let signing = application.and_then(|application| signing(&application));
        let (_, certificate) = signing.ok_or(StatusCode::NOT_FOUND)?;
        let metadata = Metadata {
            issuer: &self.public.issuer,
            until: self.until.min(certificate.until),
            signed_requests: false,
            certificate: &certificate.der,
            sign_in: &self.public.sign_in_url,
            sign_out: &self.public.sign_in_url,
            formats: &[PERSISTENT, EMAIL_ADDRESS, UNSPECIFIED, TRANSIENT],
        };
        Ok(Answer::new(
            "application/samlmetadata+xml",
            metadata.document(),
        ))
    }

    /// Answers a message of the HTTP-Redirect binding. As in Entra, sign-in and
    /// sign-out have one address.
    fn receive(&self, request: &Request, query: &str) -> Result<Answer, String> {
        let message = message::redirected(query)
            .and_then(|(document, relay)| Some((message::read(&document)?, relay)));
        if let Some((message, _)) = &message
            && message.is_sign_out()
        {
            return self.sign_out(message);
        }
        let accepted = message.and_then(|(message, relay)| {
            let asked = Asked::read(&message)?;
            let (application, to) = self.resolve(&asked)?;
            signing(&application)?;
            Some((asked, relay, application, to))
        });
        let Some((asked, relay, application, to)) = accepted else {
            return self.page(&Page::Unusable, StatusCode::BAD_REQUEST);
        };
        let (browser, flow) = (opaque(&self.host)?, opaque(&self.host)?);
        let name = application.name.clone();
        let form = Form {
            asked,
            relay,
            app_id: application.app_id,
            name: application.name,
            to,
            browser: digest(&browser),
            step: None,
        };
        let Some((mut forms, now)) = self.enter() else {
            return Ok(Answer::refused(StatusCode::GONE));
        };
        forms.open(flow.clone(), form, now, &self.publish, &self.host)?;
        drop(forms);
        let mut answer = self.form(&name, &flow, None, "", StatusCode::OK)?;
        answer.cookies = self.forget(request);
        let age = u64::try_from(LIFE / SECOND).ok();
        answer
            .cookies
            .push(cookie(&self.cookie(&flow), &browser, age));
        Ok(answer)
    }

    /// Finds the application that a request names, and where to answer it.
    fn resolve(&self, asked: &Asked) -> Option<(Application, Destination)> {
        let application = self.applications.by_identifier(&asked.entity_id)?;
        let to = destination(
            &self.local,
            &self.origin,
            &application.reply_urls,
            &asked.acs,
        )?;
        // Entra does not document the value of an email address format for a
        // policy that selects the object ID. Refuse this instead of a guess.
        let clear = !application.mapping.object_id_as_subject || asked.format != EMAIL_ADDRESS;
        clear.then_some((application, to))
    }

    fn page(&self, page: &Page, status: StatusCode) -> Result<Answer, String> {
        let mut answer = page::answer(page, "", &self.host)?;
        answer.status = status;
        Ok(answer)
    }

    fn form(
        &self,
        name: &str,
        flow: &str,
        step: Option<Step>,
        wrong: &str,
        status: StatusCode,
    ) -> Result<Answer, String> {
        let form = SignIn {
            origin: &self.origin,
            tenant: &self.public.tenant_id,
            sign_in: &self.public.sign_in_url,
            flow,
            name,
            account: &self.member.email,
            step,
            wrong,
            code_command: &self.code_command,
            ..SignIn::default()
        };
        self.page(&Page::SignIn(form), status)
    }

    fn cookie(&self, flow: &str) -> String {
        format!("{}{}", self.cookies, base64_url(&digest(flow)[..12]))
    }

    /// Drops the cookies of forms that are no longer open. They would pile up
    /// until the listener refuses the size of a request.
    fn forget(&self, request: &Request) -> Vec<String> {
        let open: Vec<String> = self.forms().flows().map(|flow| self.cookie(flow)).collect();
        cookies(request.headers())
            .iter()
            .filter(|(name, _)| name.starts_with(&self.cookies) && !open.contains(name))
            .map(|(name, _)| cookie(name, "", None))
            .collect()
    }

    fn redeem(
        &self,
        request: &Request,
        submitted: (&str, &str, &[u8]),
    ) -> Result<(Redeemed, Nanos), String> {
        let (flow, field, _) = submitted;
        let name = self.cookie(flow);
        let browsers = cookies(request.headers());
        let mut browsers = browsers.iter().filter(|(n, _)| *n == name);
        let (browser, other) = (browsers.next(), browsers.next());
        let Some((mut forms, now)) = self.enter() else {
            return Ok((Redeemed::Refused(StatusCode::GONE), 0));
        };
        let (Some((_, browser)), None) = (browser, other) else {
            return Ok((Redeemed::Lost, now));
        };
        let user = Credentials {
            email: &self.member.email,
            password: &self.member.password,
            secret: &self.secret,
        };
        let redeemed = forms.redeem(submitted, browser, &user, now)?;
        // The code is used up before anything is decided or signed.
        if matches!(redeemed, Redeemed::Done(_)) && field == "code" {
            forms.rotate(&self.publish, &self.host)?;
        }
        Ok((redeemed, now))
    }

    fn finish(&self, request: &Request) -> Result<Answer, String> {
        let submitted = match form(request, &self.origin, FIELDS) {
            Ok(form) => form,
            Err(refused) => return Ok(refused),
        };
        let (flow, field) = (submitted.flow.as_str(), submitted.field);
        let redeemed = self.redeem(request, (flow, field, &submitted.value));
        let forgotten = self.forget(request);
        let mut answer = match redeemed {
            Err(_) => Ok(Answer::refused(StatusCode::INTERNAL_SERVER_ERROR)),
            Ok((Redeemed::Refused(status), _)) => Ok(Answer::refused(status)),
            Ok((Redeemed::Lost, _)) => self.page(&Page::Unusable, StatusCode::BAD_REQUEST),
            Ok((Redeemed::Waits { form, wrong: true }, _)) => {
                self.form(&form.name, flow, form.step, field, StatusCode::BAD_REQUEST)
            }
            Ok((Redeemed::Waits { form, .. }, _)) => {
                self.form(&form.name, flow, form.step, "", StatusCode::OK)
            }
            Ok((Redeemed::Done(form), now)) => self.decide(&form, now),
        }?;
        answer.cookies = forgotten;
        Ok(answer)
    }

    /// The settings can change while a form is open. Decides with the current
    /// ones, all from one lookup.
    fn decide(&self, form: &Form, now: Nanos) -> Result<Answer, String> {
        let current = self.resolve(&form.asked).filter(|(application, to)| {
            application.app_id == form.app_id && *to == form.to && application.assigned
        });
        let response = current.and_then(|(application, _)| {
            let response = self.response(&application, form, now);
            response.ok().zip(loopback(&form.to.address, true).ok())
        });
        let Some((response, origin)) = response else {
            return self.page(&Page::Denied { name: &form.name }, StatusCode::FORBIDDEN);
        };
        let relay = form.relay.as_deref();
        page::back(&form.to.address, &response, relay, origin, &self.host)
    }

    fn response(
        &self,
        application: &Application,
        form: &Form,
        now: Nanos,
    ) -> Result<String, Unavailable> {
        let (signer, certificate) = signing(application).ok_or(Unavailable::Failed)?;
        let random = || opaque(&self.host).map(|id| format!("_{id}"));
        let asked = &form.asked;
        let assertion = Assertion {
            issuer: self.public.issuer.clone(),
            audience: asked.entity_id.clone(),
            recipient: form.to.recipient.clone(),
            request: asked.id.clone(),
            now,
            until: (now + ASSERTION).min(self.until).min(certificate.until),
            session_until: None,
            session: random().map_err(|_| Unavailable::Failed)?,
            subject: self
                .name_id(asked, application)
                .map_err(|_| Unavailable::Failed)?,
            tenant: self.public.tenant_id.clone(),
            object: self.public.object_id.clone(),
            email: self.public.email.clone(),
            // The default name claim of Entra is the user principal name.
            name: self.public.email.clone(),
        };
        assertion.response(&signer, &self.host)
    }

    /// Answers the policy of the request. Without a policy that selects the
    /// object ID, a persistent identifier belongs to one application: it is the
    /// same for every sign-in there and different for another application.
    /// <https://learn.microsoft.com/entra/identity-platform/single-sign-on-saml-protocol#nameidpolicy>
    fn name_id(&self, asked: &Asked, application: &Application) -> Result<NameId, String> {
        let public = &self.public;
        let (format, value) = match asked.format.as_str() {
            TRANSIENT => (TRANSIENT, format!("_{}", opaque(&self.host)?)),
            EMAIL_ADDRESS => (EMAIL_ADDRESS, public.email.clone()),
            _ if application.mapping.object_id_as_subject => (PERSISTENT, public.object_id.clone()),
            _ => {
                let (tenant, user) = (&public.tenant_id, &public.object_id);
                let pair = digest(format!("{tenant}/{user}/{}", application.app_id));
                (PERSISTENT, base64(&pair))
            }
        };
        let qualifier = Some(&asked.qualifier).filter(|qualifier| !qualifier.is_empty());
        Ok(NameId {
            value,
            format: format.into(),
            qualifier: public.issuer.clone(),
            sp_qualifier: qualifier.unwrap_or(&asked.entity_id).clone(),
        })
    }

    /// Ends at a local page. There is no session to end here, and an
    /// application without a registered logout URL gets no answer. Entra does
    /// not consider the value of the name.
    /// <https://learn.microsoft.com/entra/identity-platform/single-sign-out-saml-protocol>
    fn sign_out(&self, message: &Element) -> Result<Answer, String> {
        let known = message.child("NameID").is_some()
            && message.attribute("NotOnOrAfter").is_none_or(message::utc);
        let issuer = message.child("Issuer").filter(|_| known);
        let application = issuer.and_then(|i| self.applications.by_identifier(&i.text));
        match application {
            Some(Application { name, .. }) => {
                self.page(&Page::SignedOut { name: &name }, StatusCode::OK)
            }
            None => self.page(&Page::Unusable, StatusCode::BAD_REQUEST),
        }
    }
}

/// The signer of an application with its readable certificate.
fn signing(application: &Application) -> Option<(Certified, Certificate)> {
    let signing = application.signing.clone()?;
    let certificate = Certificate::read(&signing.certificate)?;
    Some((signing, certificate))
}
