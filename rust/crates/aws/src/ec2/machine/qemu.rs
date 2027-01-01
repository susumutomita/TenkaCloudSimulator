//! One QEMU process for one instance: its files, its start and its control.
use super::{
    super::{lease::Owner, vm_journal},
    Host,
};
use anyhow::{Context as _, Result};
use std::{io::ErrorKind, sync::Arc, time::Duration};
use tenka_sim_guest::{
    battle::instance::backend::{self, Receipt},
    lease::Intent,
    probe::attachment::Descriptor,
    process::NicLaunch,
    qga::Context,
    qmp,
    seed::Ipv4Network,
    vm::{
        network::{prepare_with_network, prepare_with_network_and_session},
        prepare::{Prepared, Record},
    },
};
use tokio::{net::UnixStream, time::sleep};

/// The process exists before its control socket does.
const CONTROL_STARTUP: Duration = Duration::from_secs(10);

pub struct Qemu {
    pub(super) host: Arc<Host>,
    pub(super) user_data: Vec<u8>,
    pub(super) memory_mib: u32,
    pub(super) seed: Ipv4Network,
    pub(super) descriptor: Descriptor,
}

impl Qemu {
    fn materialize(&self) -> impl FnOnce(&Context, Intent) -> Result<Prepared> + Send + 'static {
        let (host, user_data) = (self.host.clone(), self.user_data.clone());
        let (seed, memory) = (self.seed.clone(), self.memory_mib);
        move |ctx, intent| {
            let entropy = |b: &mut [u8; 16]| (host.random)(b);
            let (dir, bundle, layout) = (&host.directory, &host.bundle, &host.layout);
            let image = &host.session_image_sha256;
            let mut prepared = if image.is_empty() {
                prepare_with_network(ctx, dir, bundle, layout, intent, &user_data, seed, entropy)
            } else {
                prepare_with_network_and_session(
                    ctx, dir, bundle, layout, intent, &user_data, seed, image, entropy,
                )
            }?;
            if let Err(e) = prepared.set_memory(memory.into()) {
                prepared.discard()?;
                return Err(e);
            }
            Ok(prepared)
        }
    }
}

async fn dial(ctx: &Context, prepared: &Prepared) -> Result<UnixStream> {
    let ctx = ctx.child(tokio::time::Instant::now() + CONTROL_STARTUP);
    let path = prepared.qmp_socket();
    let connect = async {
        loop {
            match UnixStream::connect(&path).await {
                Err(e)
                    if matches!(e.kind(), ErrorKind::NotFound | ErrorKind::ConnectionRefused) =>
                {
                    sleep(Duration::from_millis(50)).await;
                }
                result => return result,
            }
        }
    };
    tokio::select! {
        biased;
        _ = ctx.cancelled() => { ctx.check()?; unreachable!("a cancelled context has a reason") }
        stream = connect => Ok(stream?),
    }
}

impl backend::Provider for Qemu {
    type Owner = Owner;
    type Prepared = Prepared;
    type Process = NicLaunch;
    type Control = qmp::Client;
    fn initialize(&self, owner: &Owner) -> Result<()> {
        vm_journal::initialize(&self.host.db, owner)
    }
    fn reserve(
        &self,
        ctx: &Context,
        owner: &Owner,
        prior: Option<&Intent>,
        next: &Intent,
        limit: usize,
    ) -> Result<()> {
        vm_journal::reserve(&self.host.db, ctx, owner, prior, next, limit)
    }
    async fn prepare(&self, ctx: &Context, intent: &Intent) -> Receipt<Prepared> {
        let (work, ctx, intent) = (self.materialize(), ctx.clone(), intent.clone());
        let result = tokio::task::spawn_blocking(move || work(&ctx, intent)).await;
        match result
            .context("the files of the machine were not written")
            .flatten()
        {
            Ok(prepared) => (Some(Arc::new(prepared)), None),
            Err(e) => (None, Some(e)),
        }
    }
    fn matches_nic(&self, prepared: &Prepared) -> bool {
        self.descriptor
            .arp
            .as_ref()
            .is_some_and(|arp| prepared.matches_nic(&self.descriptor.config.nic, arp))
    }
    fn persist_prepared(
        &self,
        ctx: &Context,
        owner: &Owner,
        intent: &Intent,
        record: &Record,
    ) -> Result<()> {
        vm_journal::persist_prepared(&self.host.db, ctx, owner, intent, record)
    }
    fn launch(&self, lifetime: &Context, prepared: &Prepared) -> Receipt<NicLaunch> {
        match prepared.launch_persistent_nic(lifetime, self.descriptor.config.nic.peer_mac) {
            Ok(process) => (Some(Arc::new(process)), None),
            Err(e) => (e.launch.map(Arc::new), Some(e.error.into())),
        }
    }
    async fn control(&self, ctx: &Context, prepared: &Prepared) -> Receipt<qmp::Client> {
        let connect = async {
            let stream = dial(ctx, prepared).await?;
            Ok(prepared
                .open_control(ctx, stream, qmp::Options::default())
                .await?)
        };
        match connect.await {
            Ok(client) => (Some(Arc::new(client)), None),
            Err(e) => (None, Some(e)),
        }
    }
}
