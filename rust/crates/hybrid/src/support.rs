//! A private directory for what the simulator prepares next to the AWS Emulator, so
//! that whoever starts both does not have to. It holds the packages of public Lambda
//! layers and the settings that an AWS account keeps. Container images that the
//! simulator builds stay in the container engine.
#![expect(
    clippy::disallowed_methods,
    reason = "the worker of a native simulator"
)]
mod account;
mod files;
mod kept;
mod restore;
mod setting;
#[cfg(test)]
mod tests;

use crate::{clock::Ctx, public_layers::Layers, start::Start};
use account::Account;
use anyhow::{Context, Result, ensure};
use files::{SettingFiles, is_private, private_directory};
use kept::{Kept, State};
use restore::{Times, Waits, restore};
use setting::{Lack, Setting};
use std::{
    path::{Path, PathBuf},
    sync::{Arc, Mutex, PoisonError},
    thread::{Builder, JoinHandle},
};
use tokio::sync::watch;

pub use files::replace_file;

pub struct Support {
    settings: SettingFiles,
    layers: PathBuf,
    yields: bool, // see `accompany`
}

impl Support {
    /// Uses the directory of an earlier start or creates it. Only the owner may read
    /// it, because it holds the values of secret parameters.
    pub fn open(path: &Path) -> Result<Self> {
        ensure!(
            path.is_absolute(),
            "--aws-support-dir must be an absolute path"
        );
        private_directory(path).context("--aws-support-dir")?;
        ensure!(
            is_private(path),
            "--aws-support-dir must be a directory that only its owner can read"
        );
        let layers = path.join("layers");
        private_directory(&layers).context("--aws-support-dir")?;
        Ok(Self {
            settings: SettingFiles::open(path)?,
            layers,
            yields: false,
        })
    }

    /// Prepares for a program that sets up its own account and knows nothing of this
    /// directory. The account has a Shield Advanced subscription, and a parameter of an
    /// earlier start does not refuse the same one of this start. Call it before `keep`.
    pub fn accompany(&mut self) -> Result<()> {
        self.yields = true;
        self.settings.write(&Setting::subscription())
    }

    /// The public layers whose packages this directory keeps.
    pub fn layers(&self, start: &Start) -> Layers {
        Layers::new(self.layers.clone(), start.emulator.runtime().clone())
    }

    /// Returns the settings of earlier starts to the AWS Emulator and keeps the ones
    /// that the operator adds.
    pub fn keep(self, start: &Start) -> Result<Arc<KeptSettings>> {
        let delegated = |service: &str| start.routes.delegated(service);
        let ctx = Ctx::until_stopped(start.stop.clone());
        KeptSettings::new(
            self,
            start.emulator.clone(),
            &delegated,
            ctx,
            Times::default(),
        )
    }
}

/// The settings of earlier starts, and the worker that gives them to the emulator.
pub struct KeptSettings {
    kept: Arc<Kept>,
    stop: watch::Sender<bool>,
    worker: Mutex<Option<JoinHandle<()>>>,
}

impl KeptSettings {
    fn new(
        support: Support,
        account: Arc<dyn Account>,
        delegated: &dyn Fn(&str) -> bool,
        ctx: Ctx,
        times: Times,
    ) -> Result<Arc<Self>> {
        let kept = support.settings.read()?;
        // A policy can have given a service to Tenka since the last start.
        let pending = kept
            .iter()
            .filter(|(_, one)| delegated(&one.service))
            .map(|(id, _)| id.clone())
            .collect::<Vec<_>>();
        let state = State {
            lacking: pending.iter().map(|id| (id.clone(), Lack::Owed)).collect(),
            kept,
            ..State::default()
        };
        let waits = Waits::new(times);
        let kept = Arc::new(Kept::new(
            account,
            support.settings,
            support.yields,
            waits,
            state,
        ));
        let (stop, stopped) = watch::channel(false);
        let (own, ctx) = (kept.clone(), ctx.stopped_by(stopped));
        let worker = Builder::new()
            .name("settings".into())
            .spawn(move || restore(&own, &ctx, pending))?;
        Ok(Arc::new(Self {
            kept,
            stop,
            worker: Mutex::new(Some(worker)),
        }))
    }

    /// Ends the worker. It does not wait for a change that a request makes.
    pub fn close(&self) {
        self.stop.send_replace(true);
        let worker = self
            .worker
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .take();
        if let Some(worker) = worker {
            let _ = worker.join();
        }
    }
}

impl Drop for KeptSettings {
    fn drop(&mut self) {
        self.close();
    }
}

impl crate::ports::Settings for KeptSettings {
    fn changes(&self, service: &str, target: &str) -> bool {
        self.kept.changes(service, target)
    }

    fn through(
        &self,
        ctx: &Ctx,
        signature: &crate::sign::Signature,
        target: &str,
        body: &[u8],
        send: &dyn Fn() -> Result<crate::Reply>,
    ) -> Result<crate::Reply> {
        self.kept.through(ctx, signature, target, body, send)
    }
}
