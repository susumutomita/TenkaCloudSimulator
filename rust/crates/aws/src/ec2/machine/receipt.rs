//! What a started machine leaves behind: proof that it runs while it does,
//! and everything that must be closed after it. It is never a way to restart.
use super::{super::coordinator, Attachments, Card, NetworkCard};
use crate::ec2::{lease::Lease, network::PrivateSource};
use anyhow::{Context as _, Result, ensure};
use std::sync::{Arc, Mutex, Weak};
use tenka_sim_guest::{
    battle::{
        capabilities::registry::{Launch, Source},
        instance::{commands, sessions::Entry},
    },
    probe::attachment::{Descriptor, Opened},
    qga::{self, Context},
};
use tenka_sim_rules::aws::ec2::web::Refusal;
use tokio::sync::watch;

const PENDING: &str = "guest attachment is sealed or requires reconciliation";

#[derive(Default)]
struct Parts {
    sealed: bool,
    ready: bool,
    card: Option<Arc<Card>>,
    attachment: Option<coordinator::Receipt<Card, NetworkCard>>,
    commands: Option<Arc<commands::Owner>>,
    terminal: Option<Arc<Entry>>,
}

pub struct Receipt {
    pub(super) lifetime: Context,
    coordinator: Arc<Attachments>,
    parts: Mutex<Parts>,
    done: watch::Sender<bool>,
}

/// Whatever ends a start, its waiters go on.
pub(super) struct Starting(pub Arc<Receipt>);
impl Drop for Starting {
    fn drop(&mut self) {
        self.0.done.send_replace(true);
    }
}

impl Receipt {
    pub(super) fn new(lifetime: Context, coordinator: Arc<Attachments>) -> Arc<Self> {
        Arc::new(Self {
            lifetime,
            coordinator,
            parts: Mutex::default(),
            done: watch::channel(false).0,
        })
    }
    /// Keeps a part, unless a seal came first. Then the part is closed too.
    fn keep(&self, put: impl FnOnce(&mut Parts)) -> Result<()> {
        let sealed = {
            let mut parts = self.parts.lock().unwrap();
            put(&mut parts);
            parts.sealed || self.lifetime.is_cancelled()
        };
        if sealed {
            self.close();
        }
        ensure!(!sealed, PENDING);
        Ok(())
    }
    pub(super) fn keep_card(&self, card: Arc<Card>) -> Result<()> {
        self.keep(|p| p.card = Some(card))
    }
    pub(super) fn keep_attachment(
        &self,
        attachment: coordinator::Receipt<Card, NetworkCard>,
    ) -> Result<()> {
        self.keep(|p| p.attachment = Some(attachment))
    }
    /// The guest's agent has answered, which is the last step of a start.
    pub(super) fn publish(
        self: &Arc<Self>,
        agent: qga::Client,
        terminal: Option<Arc<Entry>>,
    ) -> Result<()> {
        let (current, revoke) = (Arc::downgrade(self), Arc::downgrade(self));
        let commands = commands::Owner::new(
            self.lifetime.clone(),
            agent,
            move || current.upgrade().is_some_and(|r| r.ready()),
            move || {
                let _ = Weak::upgrade(&revoke).map(|r| r.close());
            },
        );
        self.keep(|p| {
            p.commands = Some(commands);
            p.terminal = terminal;
            p.ready = !p.sealed;
        })
    }

    /// Stops the card and everything that uses it. Cleanup is observed later.
    pub(super) fn close(&self) -> bool {
        let (card, commands) = {
            let mut parts = self.parts.lock().unwrap();
            parts.sealed = true;
            (parts.card.clone(), parts.commands.clone())
        };
        self.lifetime.cancel();
        if let Some(commands) = commands {
            commands.request_seal();
        }
        card.is_none_or(|card| card.seal().is_ok())
    }

    fn live(&self) -> Result<(Arc<Card>, coordinator::Receipt<Card, NetworkCard>)> {
        ensure!(self.ready(), PENDING);
        let parts = self.parts.lock().unwrap();
        let card = parts.card.clone().context(PENDING)?;
        Ok((card, parts.attachment.clone().context(PENDING)?))
    }
    pub fn descriptor(&self) -> Result<Descriptor> {
        Ok(self.live()?.0.descriptor.clone())
    }
    /// The lease under which it started.
    pub fn lease(&self) -> Result<Lease> {
        Ok(self.live()?.0.issuance.lease.clone())
    }
    pub fn commands(&self) -> Result<Arc<commands::Owner>> {
        ensure!(self.ready(), PENDING);
        self.parts.lock().unwrap().commands.clone().context(PENDING)
    }
    /// The relay of its shell, if the image has one.
    pub(super) fn terminal(&self) -> Option<Arc<Entry>> {
        if !self.ready() {
            return None;
        }
        self.parts.lock().unwrap().terminal.clone()
    }
    /// Opens a connection to a service of the machine, for a client outside
    /// the VPC or for `source`. The security groups decide, here and again
    /// with the client port of the connection.
    pub async fn dial(
        &self,
        ctx: &Context,
        port: u16,
        source: Option<PrivateSource>,
    ) -> Result<super::Stream, Refusal> {
        let (card, attachment) = self.live().map_err(|_| Refusal::Missing)?;
        match card.opens(ctx, port, source.as_ref()) {
            Ok(true) => {}
            Ok(false) => return Err(Refusal::Closed),
            Err(_) => return Err(Refusal::Broken),
        }
        let scope = ctx.clone();
        let opened: Opened<'_> =
            Box::new(move |client| card.admit(&scope, client, port, source.as_ref()));
        let stream = attachment.dial(ctx, port, Some(opened)).await;
        stream.map_err(|_| Refusal::Broken)
    }
}

impl Receipt {
    /// Waits for the end of everything that the machine used.
    pub(super) async fn ended(&self, ctx: &Context) -> Result<()> {
        let mut done = self.done.subscribe();
        tokio::select! {
            _ = ctx.cancelled() => ctx.check()?,
            result = done.wait_for(|done| *done) => drop(result?),
        }
        ensure!(self.seal(ctx).await, "the network card was not sealed");
        let (card, attachment) = {
            let parts = self.parts.lock().unwrap();
            (parts.card.clone(), parts.attachment.clone())
        };
        if let Some(attachment) = attachment {
            self.coordinator.observe_cleanup(ctx, &attachment).await?;
        }
        let card = card.context("the machine has no network card to stop")?;
        Ok(card.process.wait_cleanup(ctx).await?)
    }
}

impl Source for Receipt {
    fn launch(&self) -> Result<Launch> {
        let (card, attachment) = self.live()?;
        let lease = &card.issuance.lease;
        let d = &card.descriptor;
        Ok(Launch {
            stack: lease.owner.deployment.clone(),
            instance: lease.owner.instance.clone(),
            lease: lease.intent.lease.clone(),
            scope: attachment.scope().context(PENDING)?,
            binding: d.binding,
            services: d.services.clone(),
            nic: d.config.nic.clone(),
        })
    }
    fn ready(&self) -> bool {
        let parts = self.parts.lock().unwrap();
        parts.ready
            && !parts.sealed
            && parts.card.as_ref().is_some_and(|card| !card.sealed())
            && !self.lifetime.is_cancelled()
    }
    async fn seal(&self, ctx: &Context) -> bool {
        let closed = self.close();
        let attachment = self.parts.lock().unwrap().attachment.clone();
        let sealed = attachment.is_none_or(|a| self.coordinator.seal(ctx, &a).is_ok());
        closed && sealed
    }
    async fn wait_cleanup(&self, ctx: &Context) -> bool {
        self.ended(ctx).await.is_ok()
    }
}
