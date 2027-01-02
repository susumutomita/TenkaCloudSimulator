//! The federated sign-in of the user pools of the emulator. The emulator keeps the
//! users, the clients, the codes and the tokens. Tenka is the SAML service provider that
//! the emulator does not have. Its state lives in memory: after a restart, a user starts
//! the sign-in again.
#![expect(
    clippy::disallowed_methods,
    reason = "the native threads that put back what a sign-in has changed"
)]
mod address;
mod binding;
mod claims;
mod code;
mod import;
mod import_role;
mod links;
mod metadata;
mod mfa;
mod page;
mod pools;
mod saml;
mod service;
mod session;
mod triggers;
mod trust;
mod users;
mod xml;

use crate::{
    browser::{SignInService, entra::Directory, files, site},
    clock::{Ctx, Ended, TICK},
    ports::SignIns,
    start::Start,
};
use anyhow::{Context as _, Result};
use base64::{
    Engine,
    engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD},
};
use claims::{Claimed, Supplied};
use openssl::{
    pkey::{PKey, Private},
    x509::X509,
};
use pools::Owner;
use std::{
    collections::{BTreeMap, BTreeSet},
    net::{IpAddr, Ipv4Addr},
    path::{Path, PathBuf},
    sync::{Arc, Condvar, Mutex, MutexGuard, OnceLock, PoisonError},
    thread::JoinHandle,
    time::Duration,
};
use tokio::sync::watch;
use users::{Attempt, Mark};

/// The origin of the sign-in, for the operator of an identity provider that needs its
/// assertion consumer address.
const FILE: &str = "browser-signin";
/// The origin of the emulator whose user pools it serves. That origin does not complete
/// a sign-in.
const FOR_FILE: &str = "browser-signin-for";
/// The same origin if this simulator completes the emulator for an operator who chose
/// nothing else. The local Entra programs next to it then do more by themselves.
const COMPANION_FILE: &str = "browser-companion";
/// Longer than a sign-in needs after its browser has left.
const DRAIN: Duration = Duration::from_secs(45);

/// An identity that a sign-in has linked to an invited user.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Link {
    pub pool: String,
    pub user: String,
    pub provider: String,
}

impl std::fmt::Display for Link {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(
            f,
            "The user pool {} now links the sign-in of the provider {} to the invited user {}. In AWS, an administrator does this with AdminLinkProviderForUser.",
            self.pool, self.provider, self.user
        )
    }
}

pub type Report = Arc<dyn Fn(Link) + Send + Sync>;

/// What the operator gives.
#[derive(Clone, Default)]
pub struct Options {
    /// Lets a first sign-in link its identity to the user whom an administrator has
    /// invited with the same verified address, if the provider speaks for that address.
    /// Cognito does so only if somebody calls AdminLinkProviderForUser. So this tells
    /// the operator.
    pub linked: Option<Report>,
    /// The files with the authorities of the metadata addresses. One can appear after
    /// the start.
    pub authorities: Vec<PathBuf>,
    pub entra: Option<Directory>,
}

/// The sign-in of one start.
pub struct SignIn {
    owner: Owner,
    options: Options,
    service: OnceLock<Arc<Service>>,
    stop: watch::Receiver<bool>,
    running: Mutex<Option<Running>>,
}

struct Running {
    directory: PathBuf,
    /// Becomes true when the last request has its answer.
    done: std::sync::mpsc::Receiver<()>,
}

impl SignIn {
    /// Nothing if the emulator keeps the federated sign-in.
    pub fn new(start: &Start, options: Options) -> Option<Arc<Self>> {
        start.routes.federation.then(|| {
            Arc::new(Self {
                owner: Owner(start.emulator.clone()),
                options,
                service: OnceLock::new(),
                stop: start.stop.clone(),
                running: Mutex::default(),
            })
        })
    }

    fn start(&self, directory: &Path, key: &files::Key) -> Result<String> {
        let certificate = files::certificate(key, &[])?;
        let runtime = self.owner.0.runtime().clone();
        let listener = site::bind(&runtime, 0)?;
        let origin = format!("https://{}", listener.local_addr()?);
        let (key_of_sp, sp) = saml::signer()?;
        let service = Arc::new(Service {
            owner: self.owner.clone(),
            origin: origin.clone(),
            host: Ipv4Addr::LOCALHOST.into(),
            key: key_of_sp,
            certificate: sp,
            options: self.options.clone(),
            linked: self.options.linked.clone(),
            stop: self.stop.clone(),
            busy: Busy::default(),
            state: Mutex::default(),
            repairs: Repairs::new(),
        });
        let emulator = format!("{}\n", self.owner.0.origin());
        if self.options.linked.is_some() {
            files::write(directory, COMPANION_FILE, emulator.as_bytes())?;
        }
        files::write(directory, FOR_FILE, emulator.as_bytes())?;
        files::write(directory, FILE, format!("{origin}\n").as_bytes())?;
        let served = service::Served(service.clone());
        let (ended, done) = std::sync::mpsc::channel();
        let tls = files::acceptor(key, &certificate)?;
        let serving = site::serve(
            listener,
            Some(tls),
            Arc::new(served),
            self.stop.clone(),
            site::Ending::Drained,
        );
        runtime.spawn(async move {
            serving.await;
            let _ = ended.send(());
        });
        let _ = self.service.set(service);
        *self.running.lock().unwrap_or_else(PoisonError::into_inner) = Some(Running {
            directory: directory.into(),
            done,
        });
        Ok(String::from_utf8(certificate.to_pem()?)?)
    }
}

impl SignInService for SignIn {
    fn origin(&self) -> String {
        let service = self.service.get();
        service.map_or_else(String::new, |service| service.origin.clone())
    }

    fn open(&self, directory: &Path, key: &files::Key) -> Result<String> {
        self.start(directory, key).inspect_err(|_| {
            files::remove(directory, &[FILE, FOR_FILE, COMPANION_FILE]);
        })
    }

    fn site(&self) -> Arc<dyn site::Site> {
        Arc::new(service::Inside(self.service.get().cloned()))
    }

    fn close(&self) {
        let running = self
            .running
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .take();
        if let Some(running) = running {
            let _ = running.done.recv_timeout(DRAIN);
            files::remove(&running.directory, &[FILE, FOR_FILE, COMPANION_FILE]);
        }
        if let Some(service) = self.service.get() {
            service.repairs.end();
        }
    }
}

impl SignIns for SignIn {
    /// The certificate verifies Tenka's SAML requests. The emulator's own belongs to a
    /// key that signs nothing. The emulator decides first whether the caller and the
    /// pool are valid.
    fn certificate(&self, target: &str, status: u16) -> Option<Vec<u8>> {
        let asked = target == "AWSCognitoIdentityProviderService.GetSigningCertificate";
        let service = self.service.get().filter(|_| asked && status == 200)?;
        let certificate = STANDARD.encode(service.certificate.to_der().ok()?);
        serde_json::to_vec(&serde_json::json!({"Certificate": certificate})).ok()
    }
}

/// Repairs the pools that an earlier process left without their MFA requirement. Call it
/// before a listener opens: until it has seen every pool, requests to the user pools
/// wait. The thread ends with the start.
pub fn restore_pools(start: &Start) -> Result<JoinHandle<()>> {
    let ctx = Ctx::until_stopped(start.stop.clone());
    let pools = Owner(start.emulator.clone()).reserve(&ctx)?;
    std::thread::Builder::new()
        .name("tenka-user-pools".into())
        .spawn(move || mfa::restore(&ctx, &pools))
        .context("cannot start the repair of the user pools")
}

/// A SAML service provider for the user pools.
struct Service {
    owner: Owner,
    origin: String,
    host: IpAddr,
    key: PKey<Private>,
    certificate: X509,
    options: Options,
    linked: Option<Report>,
    stop: watch::Receiver<bool>,
    busy: Busy,
    state: Mutex<State>,
    repairs: Repairs,
}

#[derive(Default)]
struct State {
    requests: BTreeMap<String, service::Pending>,
    sessions: BTreeMap<String, session::Session>,
    logouts: BTreeMap<String, session::Logout>,
    claims: BTreeMap<Claimed, BTreeMap<String, Supplied>>,
}

impl Service {
    /// Nobody writes an answer while holding it: a browser that does not read would hold
    /// up everyone.
    fn state(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Puts something back in the background until that succeeded or the sign-in ends.
    fn repair(&self, work: impl FnOnce(&Ctx) + Send + 'static) {
        let ctx = Ctx::until_stopped(self.repairs.stop.subscribe());
        let thread = std::thread::Builder::new().name("tenka-sign-in-repair".into());
        if let Ok(thread) = thread.spawn(move || work(&ctx)) {
            self.repairs.threads().push(thread);
        }
    }
}

/// What a sign-in could not put back: the MFA requirement of a pool, or an unfinished
/// user.
struct Repairs {
    stop: watch::Sender<bool>,
    threads: Mutex<Vec<JoinHandle<()>>>,
}

impl Repairs {
    fn new() -> Self {
        Self {
            stop: watch::channel(false).0,
            threads: Mutex::default(),
        }
    }

    fn threads(&self) -> MutexGuard<'_, Vec<JoinHandle<()>>> {
        self.threads.lock().unwrap_or_else(PoisonError::into_inner)
    }

    fn end(&self) {
        self.stop.send_replace(true);
        for thread in std::mem::take(&mut *self.threads()) {
            let _ = thread.join();
        }
    }
}

/// The users of the sign-ins in progress.
#[derive(Default)]
struct Busy(Mutex<BTreeSet<String>>, Condvar);

impl Busy {
    fn users(&self) -> MutexGuard<'_, BTreeSet<String>> {
        self.0.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Waits until no other sign-in works on the same user.
    fn hold(&self, ctx: &Ctx, user: &str) -> Result<(), Ended> {
        let mut users = self.users();
        loop {
            ctx.check()?;
            if users.insert(user.into()) {
                return Ok(());
            }
            let waited = self.1.wait_timeout(users, ctx.left().min(TICK));
            users = waited.unwrap_or_else(PoisonError::into_inner).0;
        }
    }

    fn release(&self, user: &str) {
        self.users().remove(user);
        self.1.notify_all();
    }
}

/// A first sign-in that can have left its user. Without its identity, that user would
/// block the next sign-in.
#[derive(Clone, Debug)]
struct Unfinished {
    attempt: Attempt,
    mark: Mark,
    /// The import that can still add the user.
    job: Option<String>,
}

impl std::fmt::Display for Unfinished {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "a user of {} was not finished", self.attempt.pool)
    }
}

fn random() -> Result<String> {
    let mut raw = [0; 32];
    openssl::rand::rand_bytes(&mut raw)?;
    Ok(URL_SAFE_NO_PAD.encode(raw))
}

fn digest(text: &str) -> String {
    URL_SAFE_NO_PAD.encode(openssl::sha::sha256(text.as_bytes()))
}
