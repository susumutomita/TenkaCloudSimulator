//! An identity provider with one user for one enrolled service provider.
use super::{
    Config, INTERACTIVE_LIFETIME, InteractiveOptions, Publication, Publish, ServiceProvider,
    Subject,
    address::{entity_id, loopback},
    answer::{Metadata, NameId, PERSISTENT},
    certificate::Certificate,
    moment::{self, Nanos, SECOND, span},
    page::code_command,
    secret::{Digest, digest, opaque, uuid},
    web::{Answer, admitted, without_content},
};
use crate::{
    Certified, DirectoryAccess, Host, Reply, Request,
    claims::synthetic_email,
    signing::{self, Unavailable},
};
use http::{Method, StatusCode};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex, MutexGuard, OnceLock, PoisonError},
};

/// The run of a fixture that signs in once.
const ONCE: Nanos = 12 * 60 * SECOND;
pub(super) const ASSERTION: Nanos = 60 * SECOND;
const MOST_PARALLEL: usize = 8;

/// The service provider that was enrolled, and what its person may do.
pub(super) struct Trust {
    pub provider: ServiceProvider,
    pub acs_origin: String,
    pub certificate: Certificate,
    pub application: String,
    /// The number of live sessions that can be signed out.
    pub most: usize,
}

impl Trust {
    fn new(
        own: &str,
        provider: ServiceProvider,
        options: InteractiveOptions,
        now: Nanos,
    ) -> Result<Self, String> {
        let acs_origin = loopback(&provider.acs, true)
            .ok()
            .filter(|origin| *origin != own)
            .ok_or("a separate exact local HTTPS ACS is required")?
            .to_string();
        let logout = &provider.logout_acs;
        if !logout.is_empty()
            && (loopback(logout, true) != Ok(&acs_origin) || *logout == provider.acs)
        {
            return Err(
                "logout requires a distinct exact HTTPS path on the local ACS origin".into(),
            );
        }
        if !entity_id(&provider.entity_id) {
            return Err(
                "an exact local or opaque URN service-provider entity ID is required".into(),
            );
        }
        let certificate = Certificate::of_service_provider(&provider.signing_certificate_der, now)?;
        Ok(Self {
            provider,
            acs_origin,
            certificate,
            application: options.application_origin,
            most: if options.parallel_sign_ins {
                MOST_PARALLEL
            } else {
                1
            },
        })
    }

    pub fn signs_out(&self) -> bool {
        !self.provider.logout_acs.is_empty()
    }

    /// Long runs can outlive the certificate that the service provider signs
    /// its sign-out with.
    pub fn current(&self, now: Nanos) -> bool {
        !self.signs_out() || self.certificate.current(now)
    }
}

/// A request that waits for its login code.
pub(super) struct Pending {
    /// The ID of the request.
    pub id: String,
    pub relay: String,
    pub browser: Digest,
    pub expires: Nanos,
}

/// What a sign-out must name.
pub(super) struct Session {
    pub name_id: NameId,
    pub until: Nanos,
}

#[derive(Default)]
pub(super) struct State {
    pub closed: bool,
    /// The digest of the code that works now, if one does.
    pub code: Option<Digest>,
    /// The wrong codes since the last sign-in.
    pub attempts: usize,
    /// By the flow of the form.
    pub pending: BTreeMap<String, Pending>,
    /// The IDs of the requests that could come again.
    pub seen: BTreeMap<String, Nanos>,
    /// By the session index.
    pub sessions: BTreeMap<String, Session>,
    pub code_command: String,
}

/// Safe for requests at the same time. Its caller owns the HTTPS listener and
/// calls `close` at the end.
pub struct Fixture {
    pub(super) host: Host,
    pub(super) access: Option<Arc<dyn DirectoryAccess>>,
    /// Without it there is one code for one sign-in.
    pub(super) publish: Option<Publish>,
    pub(super) include_name: bool,
    pub(super) origin: String,
    pub(super) cookie: String,
    pub(super) public: Publication,
    pub(super) signing: Certified,
    pub(super) certificate_until: Nanos,
    pub(super) expires: Nanos,
    metadata: Vec<u8>,
    trust: OnceLock<Trust>,
    state: Mutex<State>,
}

impl Fixture {
    /// Makes one user and returns the only login code. The caller delivers it
    /// through a private file, never in an argument, an address or a log.
    pub fn new(config: Config, host: Host) -> Result<(Self, String), String> {
        let code = opaque(&host)?;
        let fixture = Self::bound(config, None, InteractiveOptions::default(), host)?;
        fixture.state().code = Some(digest(&code));
        Ok((fixture, code))
    }

    /// Keeps one user and one service provider for repeated sign-ins. Every
    /// sign-in form has a new code, which is published before the form is sent.
    pub fn new_interactive_with_options(
        config: Config,
        publish: Publish,
        options: InteractiveOptions,
        host: Host,
    ) -> Result<Self, String> {
        if config.service_provider.logout_acs.is_empty() {
            return Err("interactive sign-in requires an enrolled logout endpoint and a private code publisher".into());
        }
        let application = &options.application_origin;
        if !application.is_empty()
            && (loopback(application, false).is_err() || *application == config.origin)
        {
            return Err("interactive application requires a separate local HTTPS origin".into());
        }
        Self::bound(config, Some(publish), options, host)
    }

    /// Publishes the signing certificate before the service provider exists.
    /// Until `enroll` no request can start a sign-in.
    pub fn prepare_interactive(
        origin: &str,
        publish: Publish,
        subject: Subject,
        host: Host,
    ) -> Result<Self, String> {
        Self::prepared(origin, true, true, Some(publish), subject, host)
    }

    fn bound(
        config: Config,
        publish: Option<Publish>,
        options: InteractiveOptions,
        host: Host,
    ) -> Result<Self, String> {
        let subject = config.access.map_or(Subject::New, Subject::Directory);
        let (origin, provider) = (&config.origin, config.service_provider);
        let logout = !provider.logout_acs.is_empty();
        let fixture = Self::prepared(origin, config.include_name, logout, publish, subject, host)?;
        fixture.bind(provider, options)?;
        Ok(fixture)
    }

    fn prepared(
        origin: &str,
        include_name: bool,
        logout: bool,
        publish: Option<Publish>,
        subject: Subject,
        host: Host,
    ) -> Result<Self, String> {
        loopback(origin, false)?;
        // Every program at 127.0.0.1 gets the cookies of all the others, and
        // only a user that is known elsewhere can have two of them.
        let port = match subject {
            Subject::User { .. } => origin.rsplit(':').next().map(|port| format!("-{port}")),
            _ => None,
        };
        let (tenant, user, access) = match subject {
            Subject::New => (uuid(&host)?, uuid(&host)?, None),
            Subject::User { tenant, user } => (tenant, user, None),
            Subject::Directory(access) => {
                let (tenant, user) = access.subject();
                (tenant, user, Some(access))
            }
        };
        let email =
            synthetic_email(&tenant, &user).ok_or("noncanonical synthetic directory identity")?;
        let now = moment::now(&host);
        let lifetime = publish
            .as_ref()
            .map_or(ONCE, |_| span(INTERACTIVE_LIFETIME));
        let signing = match &access {
            Some(access) => access.signing_certificate().map_err(reason)?,
            None => own_certificate(now, now + lifetime)?,
        };
        let certificate = Certificate::read(&signing.certificate)
            .filter(|c| c.certifies(&signing.signer.public()) && c.current(now))
            .ok_or("an active matching SAML signing certificate is required")?;
        let expires = (now + lifetime).min(certificate.until);
        let base = format!("{origin}/{tenant}");
        let sso_url = format!("{base}/saml2");
        let logout_url = if logout {
            format!("{sso_url}/logout")
        } else {
            String::new()
        };
        let issuer = format!("{base}/federationmetadata/2007-06/federationmetadata.xml");
        let metadata = Metadata {
            issuer: &issuer,
            until: expires,
            signed_requests: true,
            certificate: &certificate.der,
            sign_in: &sso_url,
            sign_out: &logout_url,
            formats: &[PERSISTENT],
        };
        Ok(Self {
            metadata: metadata.document(),
            cookie: format!("__Host-tcsim-entra-{tenant}{}", port.unwrap_or_default()),
            public: Publication {
                tenant_id: tenant,
                object_id: user,
                email,
                metadata_url: issuer.clone(),
                issuer,
                sso_url,
                signing_certificate_der: certificate.der,
                logout_url,
            },
            certificate_until: certificate.until,
            host,
            access,
            publish,
            include_name,
            origin: origin.into(),
            signing,
            expires,
            trust: OnceLock::new(),
            state: Mutex::default(),
        })
    }

    fn bind(&self, provider: ServiceProvider, options: InteractiveOptions) -> Result<(), String> {
        let trust = Trust::new(&self.origin, provider, options, moment::now(&self.host))?;
        self.trust.set(trust).map_err(|_| UNBOUND.into())
    }

    /// Binds the service provider of a prepared fixture, once.
    pub fn enroll(&self, service_provider: ServiceProvider) -> Result<(), String> {
        let active = !self.state().closed && moment::now(&self.host) < self.expires;
        if !active || self.trust.get().is_some() || service_provider.logout_acs.is_empty() {
            return Err(UNBOUND.into());
        }
        let options = InteractiveOptions {
            parallel_sign_ins: true,
            ..InteractiveOptions::default()
        };
        self.bind(service_provider, options)
    }

    pub fn public(&self) -> Publication {
        self.public.clone()
    }

    /// Lets the form name the file that has the login code.
    pub fn show_code_file(&self, path: &str) {
        self.state().code_command = code_command(path);
    }

    /// Ends every sign-in and forgets the code. An assertion that was issued
    /// before has its own short period.
    pub fn close(&self) {
        *self.state() = State {
            closed: true,
            ..State::default()
        };
    }

    /// No change of the state stops halfway, so that it is usable even after a
    /// panic of another request.
    fn state(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }

    pub fn handle(&self, request: &Request) -> Reply {
        // Only the random source of this computer can fail here.
        let answer = self.answer(request);
        answer
            .unwrap_or_else(|_| Answer::refused(StatusCode::INTERNAL_SERVER_ERROR))
            .reply()
    }

    fn answer(&self, request: &Request) -> Result<Answer, String> {
        let Some(path) = admitted(&self.origin, request) else {
            return Ok(Answer::refused(StatusCode::FORBIDDEN));
        };
        let now = moment::now(&self.host);
        let mut state = self.state();
        if state.closed || now >= self.expires {
            return Ok(Answer::refused(StatusCode::GONE));
        }
        let at = |address: &str| {
            address.strip_prefix(&self.origin).map(str::as_bytes) == Some(path.as_slice())
        };
        let plain = *request.method() == Method::GET
            && without_content(request)
            && request.uri().query().is_none();
        let Some(trust) = self.trust.get() else {
            return Ok(if at(&self.public.metadata_url) {
                self.metadata(plain)
            } else {
                Answer::refused(StatusCode::FORBIDDEN)
            });
        };
        let wrong_method = Answer::refused(StatusCode::METHOD_NOT_ALLOWED);
        if self.publish.is_some() && at(&self.settings_url()) {
            if plain {
                return self.settings(trust);
            }
            return Ok(Answer::refused(StatusCode::BAD_REQUEST));
        }
        if at(&self.public.metadata_url) {
            return Ok(self.metadata(plain));
        }
        if at(&self.public.sso_url) {
            return match *request.method() {
                Method::GET => self.begin(trust, &mut state, request, now),
                Method::POST => self.finish(trust, &mut state, request, now),
                _ => Ok(wrong_method),
            };
        }
        if at(&self.public.logout_url) {
            return match *request.method() {
                Method::GET => self.sign_out(trust, &mut state, request, now),
                _ => Ok(wrong_method),
            };
        }
        Ok(Answer::text(StatusCode::NOT_FOUND, "404 page not found"))
    }

    fn metadata(&self, plain: bool) -> Answer {
        if plain {
            Answer::new("application/samlmetadata+xml", self.metadata.clone())
        } else {
            Answer::refused(StatusCode::BAD_REQUEST)
        }
    }
}

const UNBOUND: &str = "registration requires an active unbound identity provider and signed logout";

fn reason(unavailable: Unavailable) -> String {
    match unavailable {
        Unavailable::Authority => "no active directory signing certificate",
        Unavailable::Failed => "the SAML signing key failed",
    }
    .into()
}

/// A new key whose certificate is valid a little longer than the run.
fn own_certificate(now: Nanos, expires: Nanos) -> Result<Certified, String> {
    let second = |at: Nanos| i64::try_from(at.div_euclid(SECOND)).map_err(|e| e.to_string());
    let (signer, certificate) = signing::create(
        "TenkaCloud synthetic local SAML signer",
        second(now - 60 * SECOND)?,
        second(expires + ASSERTION)?,
    )
    .map_err(|e| e.to_string())?;
    Ok(Certified {
        signer: Arc::new(signer),
        certificate,
    })
}
