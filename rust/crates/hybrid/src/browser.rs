//! What a browser, a program or a container reaches by an address: the distributions,
//! the APIs, the sign-in pages and the function URLs of the emulator.
#![expect(
    clippy::disallowed_methods,
    reason = "the native threads that follow the resources of the emulator"
)]
pub mod addresses;
pub mod below;
pub mod distribution;
pub mod entra;
pub mod files;
pub mod inventory;
pub mod names;
pub mod outside;
pub mod receipts;
pub mod route;
pub mod site;
mod sniff;
pub mod target;
pub mod viewers;
pub mod waf;

mod account;
mod publish;

use crate::{
    clock::Ctx,
    emulator::Emulator,
    ports::{Names, Naming, Registries},
    start::Start,
};
use anyhow::{Context, Result};
use entra::Directory;
use openssl::ssl::SslAcceptor;
use receipts::Receipts;
use std::{
    path::{Path, PathBuf},
    sync::{Arc, Mutex, PoisonError},
    thread::JoinHandle,
};
use tokio::sync::watch;

/// The SAML sign-in of Tenka, which needs an address of its own.
pub trait SignInService: Send + Sync {
    /// Its origin. It is empty until `open`.
    fn origin(&self) -> String;
    /// Opens the address with the key of the browser's listener, so that one pin
    /// covers both, and writes its files. The result is its certificate in PEM.
    fn open(&self, directory: &Path, key: &files::Key) -> Result<String>;
    /// Serves one request of a container, whose browser is on its own loopback.
    fn site(&self) -> Arc<dyn site::Site>;
    /// Ends every wait. A sign-in that has changed a user pool goes on until it has
    /// restored it.
    fn close(&self);
}

/// Tells the operator about a page and the command that opens it.
pub type TellPage = Arc<dyn Fn(&str, &str) + Send + Sync>;

/// What the operator and the other parts give.
#[derive(Clone, Default)]
pub struct Options {
    /// A browser with the published rules also reaches public hosts.
    pub outside: bool,
    pub entra: Option<Directory>,
    pub sign_in: Option<Arc<dyn SignInService>>,
    pub registries: Option<Arc<dyn Registries>>,
    pub tell_page: Option<TellPage>,
}

pub struct Browser {
    emulator: Arc<Emulator>,
    naming: Naming,
    /// The operator chose `cloudfront.viewers` and `browser.endpoints`.
    viewers: bool,
    endpoints: bool,
    tls: Option<SslAcceptor>,
    options: Options,
    receipts: Arc<Receipts>,
    ports: Option<addresses::Ports>,
    stop: watch::Receiver<bool>,
    running: Mutex<Running>,
}

#[derive(Default)]
struct Running {
    workers: Vec<JoinHandle<()>>,
    /// Where the files for a browser are.
    directory: Option<PathBuf>,
}

impl Browser {
    pub fn new(start: &Start, options: Options) -> Arc<Self> {
        let ports = start
            .tls
            .clone()
            .map(|tls| addresses::Ports::new(start.emulator.clone(), tls, start.stop.clone()));
        Arc::new(Self {
            emulator: start.emulator.clone(),
            naming: start.naming(),
            viewers: start.routes.viewers,
            endpoints: start.routes.browser,
            tls: start.tls.clone(),
            options,
            receipts: Arc::default(),
            ports,
            stop: start.stop.clone(),
            running: Mutex::default(),
        })
    }

    /// Opens the listeners that belong to the directory of an SDK profile. `authority`
    /// certifies them, in PEM. Files appear there as the resources do.
    pub fn serve(self: &Arc<Self>, directory: &Path, authority: &str) -> Result<()> {
        let tls = self.tls.as_ref().context("no certificate for a listener")?;
        let mut workers = Vec::new();
        if self.endpoints {
            self.running().directory = Some(directory.into());
            match self.publish(directory, authority, tls) {
                Ok(worker) => workers.push(worker),
                Err(error) => {
                    self.close();
                    return Err(error);
                }
            }
        }
        if self.viewers && self.naming != Naming::All {
            let (emulator, tls) = (self.emulator.clone(), tls.clone());
            let ctx = Ctx::until_stopped(self.stop.clone());
            workers.push(thread("viewers", move || {
                viewers::follow(&ctx, &emulator, &tls);
            })?);
        }
        self.running().workers.extend(workers);
        Ok(())
    }

    fn running(&self) -> std::sync::MutexGuard<'_, Running> {
        self.running.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Call it after the stop of the start turned true. It waits for a sign-in that
    /// has changed a user pool, and removes the files.
    pub fn close(&self) {
        if let Some(sign_in) = &self.options.sign_in {
            sign_in.close();
        }
        let running = std::mem::take(&mut *self.running());
        for worker in running.workers {
            let _ = worker.join();
        }
        if let Some(directory) = running.directory {
            files::remove_all(&directory);
        }
    }
}

fn thread(name: &str, work: impl FnOnce() + Send + 'static) -> Result<JoinHandle<()>> {
    Ok(std::thread::Builder::new()
        .name(format!("tenka-{name}"))
        .spawn(work)?)
}

impl Names for Browser {
    fn distributions(&self, answer: Vec<u8>) -> Vec<u8> {
        names::in_answer(answer, self.naming)
    }

    fn records(&self, target: &str, body: &[u8], answer: Vec<u8>) -> Vec<u8> {
        if self.naming != Naming::None && waf::reads_records(target, body) {
            waf::name_records(answer)
        } else {
            answer
        }
    }

    fn function_urls(&self, answer: &[u8]) {
        if let Some(ports) = &self.ports {
            ports.function_urls(answer);
        }
    }

    fn registry(&self, ctx: &Ctx, region: &str) {
        if let Some((ports, registries)) = self.ports.as_ref().zip(self.options.registries.as_ref())
        {
            ports.registry(ctx, region, &**registries);
        }
    }
}
