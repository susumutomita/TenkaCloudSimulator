//! Follows the resources of the emulator and lets a browser reach them by their names
//! in AWS.
use super::{
    Browser, distribution,
    entra::SignInPages,
    files::{self, Key, Settings},
    inventory::Inventory,
    outside,
    route::{Entry, Pages},
    site::{self, Body, Ending, Later, Site, bare},
    thread,
};
use crate::{clock::Ctx, ports::Naming};
use anyhow::{Context, Result};
use http::StatusCode;
use hyper::Request;
use openssl::ssl::{NameType, SniError, SslAcceptor, SslContext};
use std::{
    collections::BTreeSet,
    path::{Path, PathBuf},
    sync::{Arc, PoisonError, RwLock},
    thread::JoinHandle,
    time::Duration,
};

/// The time between two looks at the resources.
const POLL: Duration = Duration::from_secs(3);

/// What the listener serves now.
struct Snapshot {
    settings: Settings,
    /// For the names, if there are any.
    tls: Option<SslContext>,
    entry: Arc<Entry>,
}

#[derive(Default)]
struct Current(RwLock<Option<Arc<Snapshot>>>);

impl Current {
    fn get(&self) -> Option<Arc<Snapshot>> {
        self.0
            .read()
            .unwrap_or_else(PoisonError::into_inner)
            .clone()
    }

    fn set(&self, snapshot: Option<Arc<Snapshot>>) {
        *self.0.write().unwrap_or_else(PoisonError::into_inner) = snapshot;
    }
}

impl Site for Current {
    fn handle<'a>(&'a self, request: Request<Body>) -> Later<'a> {
        let snapshot = self.get();
        Box::pin(async move {
            match snapshot {
                Some(snapshot) => snapshot.entry.handle(request).await,
                None => bare(StatusCode::SERVICE_UNAVAILABLE),
            }
        })
    }
}

/// The server side whose certificate has the names of the present resources. Nobody
/// gets an answer under another name.
fn acceptor(current: &Arc<Current>) -> Result<SslAcceptor> {
    let (mut tls, current) = (files::tls()?, current.clone());
    tls.set_servername_callback(move |ssl, _| {
        let name = ssl.servername(NameType::HOST_NAME).unwrap_or_default();
        let found = current
            .get()
            .filter(|snapshot| snapshot.settings.names.iter().any(|one| one == name));
        let context = found.as_ref().and_then(|snapshot| snapshot.tls.as_ref());
        match context.map(|context| ssl.set_ssl_context(context)) {
            Some(Ok(())) => Ok(()),
            _ => Err(SniError::ALERT_FATAL),
        }
    });
    Ok(tls.build())
}

/// What stays the same in every look.
struct Publisher {
    browser: Arc<Browser>,
    directory: PathBuf,
    key: Key,
    fixed: Settings,
    current: Arc<Current>,
}

impl Publisher {
    fn look(&self, ctx: &Ctx, told: &mut BTreeSet<String>) -> Result<()> {
        let browser = &self.browser;
        let call = ctx.within(Duration::from_secs(8));
        let inventory = Inventory::read(&call, &browser.emulator, browser.naming)
            .context("incomplete local service inventory")?;
        let (names, pages) = (inventory.names(), inventory.pages());
        let old = self.current.get();
        let known = old.as_ref().filter(|old| old.settings.names == names);
        // A page alone needs no certificate for a name.
        if names.is_empty() && pages.is_empty() && known.is_none() {
            self.current.set(None);
            return Ok(());
        }
        let (certificate, tls) = match known {
            Some(old) => (old.settings.certificate.clone(), old.tls.clone()),
            None if names.is_empty() => (None, None),
            None => {
                let certificate = files::certificate(&self.key, &names)?;
                let tls = files::acceptor(&self.key, &certificate)?.into_context();
                (Some(certificate), Some(tls))
            }
        };
        // The local Entra directory can start or restart at any time.
        let entra = browser
            .options
            .entra
            .as_ref()
            .map_or_else(SignInPages::default, |entra| entra.sign_in_pages());
        let settings = Settings {
            names,
            pages,
            certificate,
            entra,
            ..self.fixed.clone()
        };
        let same = known.is_some_and(|old| {
            old.settings.entra == settings.entra && old.settings.pages == settings.pages
        });
        if !same {
            settings.publish(&self.directory)?;
        }
        if let Some(tell) = &browser.options.tell_page {
            let command = self.directory.join(files::OPEN);
            for page in &settings.pages {
                if told.insert(page.clone()) {
                    tell(page, &command.to_string_lossy());
                }
            }
        }
        let entry = Arc::new(browser.entry(inventory));
        let snapshot = Snapshot {
            settings,
            tls,
            entry,
        };
        self.current.set(Some(Arc::new(snapshot)));
        Ok(())
    }

    fn follow(&self, ctx: &Ctx) {
        let mut told = BTreeSet::new();
        loop {
            if self.look(ctx, &mut told).is_err() {
                self.current.set(None);
            }
            if ctx.pause(POLL).is_err() {
                return;
            }
        }
    }
}

impl Browser {
    /// One state of the resources for the pages of a browser.
    pub(super) fn entry(&self, inventory: Inventory) -> Entry {
        let sites = if self.naming == Naming::None {
            Default::default()
        } else {
            let mut named = inventory.origins.clone();
            named.retain(|name, _| super::names::named(name));
            distribution::sites(&self.emulator, named)
        };
        let sign_in = self.options.sign_in.as_ref();
        let pages = Pages {
            inventory,
            receipts: self.receipts.clone(),
            emulator: self.emulator.clone(),
            sign_in: sign_in.map_or_else(String::new, |service| service.origin()),
        };
        Entry {
            pages: Arc::new(pages),
            distributions: sites,
        }
    }

    pub(super) fn publish(
        self: &Arc<Self>,
        directory: &Path,
        authority: &str,
        viewer: &SslAcceptor,
    ) -> Result<JoinHandle<()>> {
        let runtime = self.emulator.runtime();
        let key = files::new_key()?;
        let viewer = viewer
            .context()
            .certificate()
            .context("the listeners have no certificate")?;
        let backend = self.emulator.certificate()?;
        let pin = |certificate: &openssl::x509::X509Ref| files::pin(&*certificate.public_key()?);
        let pins = format!("{},{}", pin(viewer)?, pin(&backend)?);
        let mut authorities = authority.to_owned();
        if let Some(sign_in) = &self.options.sign_in {
            authorities += &sign_in.open(directory, &key)?;
        }
        let listener = site::bind(runtime, 0)?;
        let address = listener.local_addr()?;
        let outside = if self.options.outside {
            let listener = site::bind(runtime, 0)?;
            let address = listener.local_addr()?;
            let entra = self.options.entra.is_some();
            runtime.spawn(outside::serve(listener, entra, self.stop.clone()));
            Some(address)
        } else {
            None
        };
        let current = Arc::new(Current::default());
        let (tls, stop) = (Some(acceptor(&current)?), self.stop.clone());
        let site: Arc<dyn Site> = current.clone();
        runtime.spawn(site::serve(listener, tls, site, stop, Ending::AtOnce));
        let publisher = Publisher {
            browser: self.clone(),
            directory: directory.into(),
            key,
            current,
            fixed: Settings {
                names: Vec::new(),
                pages: Vec::new(),
                address,
                outside,
                authorities,
                pins,
                certificate: None,
                entra: SignInPages::default(),
            },
        };
        let ctx = Ctx::until_stopped(self.stop.clone());
        thread("browser", move || publisher.follow(&ctx))
    }
}
