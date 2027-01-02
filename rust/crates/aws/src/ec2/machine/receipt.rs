//! What a started machine leaves behind: proof that it runs while it does,
//! and everything that must be closed after it. It is never a way to restart.
use super::{super::coordinator, Attachments, Card, NetworkCard};
use crate::ec2::{lease::Lease, network::PrivateSource};
use anyhow::{Context as _, Result, ensure};
use std::sync::{Arc, Mutex};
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

type Attachment = coordinator::Receipt<Card, NetworkCard>;
/// Whether the card is sealed, and what is still to end.
type Left = (bool, Option<Arc<Card>>, Option<Attachment>);

#[derive(Default)]
struct Parts {
    sealed: bool,
    ready: bool,
    card: Option<Arc<Card>>,
    attachment: Option<Attachment>,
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
    pub(super) fn keep_attachment(&self, attachment: Attachment) -> Result<()> {
        self.keep(|p| p.attachment = Some(attachment))
    }
    /// The guest's agent has answered, which is the last step of a start.
    pub(super) fn publish(
        self: &Arc<Self>,
        agent: qga::Client,
        terminal: Option<Arc<Entry>>,
        lost: impl Fn(&str) + Send + Sync + 'static,
    ) -> Result<()> {
        let (current, revoke) = (Arc::downgrade(self), Arc::downgrade(self));
        let commands = commands::Owner::new(
            self.lifetime.clone(),
            agent,
            move || current.upgrade().is_some_and(|r| r.ready()),
            move |why| {
                if let Some(receipt) = revoke.upgrade() {
                    if let Some(why) = why {
                        lost(why);
                    }
                    receipt.close();
                }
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

    fn live(&self) -> Result<(Arc<Card>, Attachment)> {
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
    /// Waits for the end of everything that the machine used, and for the
    /// record of each step.
    pub(super) async fn ended(&self, ctx: &Context) -> Result<()> {
        let (sealed, card, attachment) = self.left(ctx).await?;
        ensure!(sealed, "the network card was not sealed");
        if let Some(attachment) = attachment {
            self.coordinator.observe_cleanup(ctx, &attachment).await?;
        }
        let card = card.context("the machine has no network card to stop")?;
        Ok(card.process.wait_cleanup(ctx).await?)
    }
    /// The same for a machine whose records are deleted with it. It may be
    /// stopped at any moment of its start, and then it lacks some of them.
    /// False if its process, if there is one, is still with the backend.
    pub(super) async fn gone(&self, ctx: &Context) -> Result<bool> {
        let (_, card, attachment) = self.left(ctx).await?;
        if let Some(attachment) = attachment {
            self.coordinator.drained(ctx, &attachment).await?;
        }
        let Some(card) = card else {
            return Ok(false);
        };
        card.process.wait_cleanup(ctx).await?;
        Ok(true)
    }
    async fn left(&self, ctx: &Context) -> Result<Left> {
        let mut done = self.done.subscribe();
        tokio::select! {
            _ = ctx.cancelled() => ctx.check()?,
            result = done.wait_for(|done| *done) => drop(result?),
        }
        let sealed = self.seal(ctx).await;
        let parts = self.parts.lock().unwrap();
        Ok((sealed, parts.card.clone(), parts.attachment.clone()))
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
