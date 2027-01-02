//! One EC2 instance as a real virtual machine on this computer. Its disk, its
//! user data and its network card come from the plan of its stack alone.
//!
//! The order of a start is fixed: reserve the lease, start the process with
//! its processors stopped, connect the network card, let it run, and wait for
//! the agent inside. Every step before the last one leaves only obligations to
//! clean up. Calls of this module may block on the database and the network
//! state, so run a start and a dial outside the threads of the runtime.
mod card;
mod commands;
pub(crate) mod engine;
mod qemu;
mod receipt;
mod shells;
mod stacks;
mod terminals;
pub use card::Card;
pub use commands::Commands;
pub use receipt::Receipt;
pub use shells::Shells;
pub use stacks::Instances;
pub use terminals::Terminals;

use super::{
    completed,
    coordinator::{self, Captured, Coordinator, Window},
    lease::{self, Database, Lease, Owner, Store, attachment::Issuance},
    metadata::{self, Routes},
    network, vm_journal,
};
use crate::cloudformation::machines;
use anyhow::{Context as _, Result, ensure};
use engine::Engine;
use http::{Request, Response};
use qemu::Qemu;
use std::{
    io,
    path::PathBuf,
    sync::{Arc, Mutex},
};
use tenka_sim_guest::{
    battle::instance::{
        Plan,
        backend::Backend,
        fleet::{self, LaunchResult},
        memory_mib, nic,
        sessions::{Entry, Target},
    },
    bundle::Bundle,
    lease::{Disposition, Intent, Observation, Pending},
    probe::{
        attachment::Descriptor,
        nic::{Nic, Serve},
    },
    qga::{self, Context},
    qmp,
    vm::prepare::{Layout, Prepared},
};
use time::OffsetDateTime;

pub type NetworkCard = Nic<Captured<Card>>;
pub type Stream = tenka_sim_guest::probe::nic::Stream<Captured<Card>>;
type Attachments = Coordinator<Backend<Qemu>, Card, NetworkCard>;

/// What a machine reaches at its metadata address beside its own facts.
pub trait Calls: Send + Sync {
    /// Answers a request for an AWS endpoint, or nothing for any other one.
    fn api(
        &self,
        ctx: &Context,
        instance: &str,
        request: &Request<Vec<u8>>,
    ) -> Option<Response<Vec<u8>>>;
    /// Answers a path below the role of the instance profile.
    fn role(&self, ctx: &Context, owner: &Owner, path: &str) -> Result<Option<String>>;
}

type Log = dyn Fn(&str) + Send + Sync;
type Entropy = dyn Fn(&mut [u8]) -> io::Result<()> + Send + Sync;
pub(crate) type Time = dyn Fn() -> Result<OffsetDateTime> + Send + Sync;
/// What all machines of one simulator share. The operator chose every value.
pub struct Host {
    pub db: Database,
    pub networks: Arc<network::Registry>,
    pub lifetime: Context,
    /// The end of `lifetime` on the wall clock.
    pub until: OffsetDateTime,
    pub bundle: Arc<Bundle>,
    pub layout: Layout,
    pub directory: PathBuf,
    /// Empty without terminals.
    pub session_image_sha256: String,
    pub random: Box<Entropy>,
    pub now: Arc<Time>,
    pub calls: Arc<dyn Calls>,
    /// For the operator: what it says can name files of this computer.
    pub log: Arc<Log>,
}
impl Host {
    fn random<const N: usize>(&self) -> io::Result<[u8; N]> {
        let mut bytes = [0; N];
        (self.random)(&mut bytes)?;
        Ok(bytes)
    }
}

/// What a machine is for, which decides what it has beside its own facts.
pub(crate) enum Purpose {
    /// An instance of a stack, perhaps with the database of that stack.
    Instance(Option<Arc<dyn machines::Engine>>),
    /// The shell of a person.
    Shell(Arc<shells::Setup>),
}

struct Facts {
    host: Arc<Host>,
    owner: Owner,
    engine: Option<Arc<Engine>>,
    shell: Option<Arc<shells::Setup>>,
}
impl Routes for Facts {
    fn random(&self, bytes: &mut [u8; 32]) -> Result<()> {
        Ok((self.host.random)(bytes)?)
    }
    fn api(&self, ctx: &Context, id: &str, r: &Request<Vec<u8>>) -> Option<Response<Vec<u8>>> {
        self.host.calls.api(ctx, id, r)
    }
    fn role(&self, ctx: &Context, path: &str) -> Result<Option<String>> {
        match &self.shell {
            Some(shell) => shell.role(ctx, path),
            None => self.host.calls.role(ctx, &self.owner, path),
        }
    }
    fn engine(&self, ctx: &Context, r: &Request<Vec<u8>>) -> Option<Response<Vec<u8>>> {
        self.engine.as_ref()?.serve(ctx, r)
    }
    fn shell(&self, _: &Context, r: &Request<Vec<u8>>) -> Option<Response<Vec<u8>>> {
        self.shell.as_ref()?.serve(r)
    }
}

/// The network may take the card away before there is a process to stop.
#[derive(Default)]
struct Seal(Mutex<(bool, Option<Arc<Backend<Qemu>>>)>);
impl Seal {
    fn seal(&self) {
        let backend = {
            let mut state = self.0.lock().unwrap();
            state.0 = true;
            state.1.clone()
        };
        if let Some(backend) = backend {
            backend.seal_nic();
        }
    }
    fn install(&self, backend: &Arc<Backend<Qemu>>) -> Result<()> {
        let mut state = self.0.lock().unwrap();
        ensure!(!state.0, "the network of the instance has changed");
        state.1 = Some(backend.clone());
        Ok(())
    }
}

pub struct Machine {
    host: Arc<Host>,
    owner: Owner,
    plan: Plan,
    network: Arc<network::Lease>,
    backend: Arc<Backend<Qemu>>,
    descriptor: Descriptor,
    service: Arc<metadata::Service<Facts>>,
    engine: Option<Arc<Engine>>,
    /// Whether it is the shell of a person.
    shell: bool,
}

fn hex(bytes: &[u8]) -> String {
    use std::fmt::Write;
    bytes.iter().fold(String::new(), |mut out, b| {
        let _ = write!(out, "{b:02x}");
        out
    })
}
fn failed<T>(result: network::Result<T>) -> Result<T> {
    result.map_err(|e| anyhow::anyhow!(e))
}

impl Machine {
    /// Takes the network of the plan, but starts nothing.
    pub(crate) fn new(
        ctx: &Context,
        host: &Arc<Host>,
        owner: Owner,
        plan: &Plan,
        purpose: Purpose,
    ) -> Result<Arc<Self>> {
        let d = plan.data();
        let seal = Arc::new(Seal::default());
        let hook = seal.clone();
        let actor = host.networks.actor(&d.region, &d.stack_id);
        let seal_nic = move || hook.seal();
        let (engine, shell) = match purpose {
            Purpose::Instance(engine) => (engine, None),
            Purpose::Shell(setup) => (None, Some(setup)),
        };
        let network = Arc::new(match &shell {
            Some(_) => actor.isolated(seal_nic),
            None => {
                let (subnet, groups) = (&d.subnet_id, &d.security_group_ids);
                failed(actor.lease(ctx, subnet, groups, true, seal_nic))?
            }
        });
        let snapshot = failed(network.transact(ctx, |s| Ok(s.clone())))?;
        let (descriptor, seed) = nic::descriptor(
            &owner.account,
            &owner.deployment,
            &owner.instance,
            &snapshot.subnet_cidr,
            &snapshot.gateway_ipv4,
            snapshot
                .ingress
                .iter()
                .map(|r| (r.protocol.as_str(), r.from_port, r.to_port)),
        )?;
        let qemu = Arc::new(Qemu {
            host: host.clone(),
            user_data: d.user_data.clone(),
            memory_mib: memory_mib(&d.instance_type)?,
            seed,
            descriptor: descriptor.clone(),
        });
        let backend = Arc::new(Backend::new(&host.lifetime, qemu, owner.clone())?);
        let guest = network::PrivateSource {
            address: descriptor.config.nic.peer_ip.into(),
            groups: d.security_group_ids.clone(),
        };
        let engine = engine.map(|e| {
            Arc::new(Engine::new(
                host.db.clone(),
                host.networks.clone(),
                host.now.clone(),
                (d.region.clone(), d.stack_id.clone()),
                guest,
                e,
            ))
        });
        let service = Arc::new(metadata::Service::new(
            &host.lifetime,
            host.lifetime.deadline().context("unbounded lifetime")?,
            owner.clone(),
            descriptor.config.nic.peer_ip,
            d.metadata_hops,
            Facts {
                host: host.clone(),
                owner: owner.clone(),
                engine: engine.clone(),
                shell: shell.clone(),
            },
        )?);
        seal.install(&backend)?;
        Ok(Arc::new(Self {
            host: host.clone(),
            owner,
            plan: plan.clone(),
            network,
            backend,
            descriptor,
            service,
            engine,
            shell: shell.is_some(),
        }))
    }
    pub fn network(&self) -> &Arc<network::Lease> {
        &self.network
    }
    pub fn owner(&self) -> &Owner {
        &self.owner
    }

    fn serve(&self) -> Serve<Captured<Card>> {
        let service = self.service.clone();
        Box::new(move |stream| {
            let service = service.clone();
            Box::pin(async move {
                let hops = stream.hop_limit();
                let ctx = service.lifetime().clone();
                let handler = move |r: &Request<Vec<u8>>| service.handle(&ctx, r, &hops);
                tenka_sim_wire::private::serve(stream, Arc::new(handler)).await;
            })
        })
    }

    async fn start(&self, ctx: &Context, receipt: &mut Option<Arc<Receipt>>) -> Result<()> {
        let store = Arc::new(Store::new(self.host.db.clone(), self.backend.clone())?);
        let random = || self.host.random().map_err(lease::Error::cause);
        let pending = store.acquire(ctx, &self.owner, random).await?;
        let held = store.reconcile(ctx, &pending).await?;
        let prepared = self
            .backend
            .prepared()
            .context("the machine has no files")?;
        let coordinator = Arc::new(Attachments::new(store, hex(&self.host.random::<32>()?))?);
        vm_journal::reserve_nic(&self.host.db, ctx, &held, prepared.record())?;
        let owned = self.host.lifetime.scoped();
        let kept = Receipt::new(owned.clone(), coordinator.clone());
        let close = Arc::downgrade(&kept);
        coordinator.retain_vm(
            &self.owner,
            Arc::new(move || match close.upgrade().is_none_or(|r| r.close()) {
                true => Ok(()),
                false => Err(lease::Error::invalid()),
            }),
        )?;
        *receipt = Some(kept.clone());
        let _starting = receipt::Starting(kept.clone());
        let startup = ctx.scoped();
        let result = tokio::select! {
            biased;
            _ = owned.cancelled() => Err(anyhow::anyhow!("the machine was stopped while it started")),
            result = self.attach(&startup, &held, &prepared, &coordinator, &kept) => result,
        };
        startup.cancel();
        if result.is_err() {
            kept.close();
        }
        result
    }

    fn terminal(&self, prepared: &Prepared, lifetime: &Context) -> Result<Option<Arc<Entry>>> {
        let Some(socket) = prepared.session_socket() else {
            return Ok(None);
        };
        let d = self.plan.data();
        let record = prepared.record();
        Ok(Some(Arc::new(Entry {
            target: Target {
                region: d.region.clone(),
                stack_id: d.stack_id.clone(),
                instance_id: d.instance_id.clone(),
            },
            canonical: self.plan.canonical().to_owned(),
            session_socket: socket.to_str().context("the path is not UTF-8")?.to_owned(),
            uuid: record.uuid.clone(),
            image_sha256: record.session_image_sha256.clone(),
            lifetime: lifetime.clone(),
            resource_closed: lifetime.clone(),
            shell: self.shell,
        })))
    }

    async fn attach(
        &self,
        ctx: &Context,
        held: &Lease,
        prepared: &Arc<Prepared>,
        coordinator: &Attachments,
        receipt: &Arc<Receipt>,
    ) -> Result<()> {
        let incarnation = self.host.random()?;
        let mut descriptor = self.descriptor.clone();
        descriptor.binding.backend_incarnation = incarnation;
        let policy_generation = completed::digest(&coordinator::descriptor(&descriptor)?)?;
        let (process, control) = self
            .backend
            .take_acquired(&self.owner, &held.intent, prepared)?;
        let card = Arc::new(Card::new(
            process,
            self.network.clone(),
            Issuance {
                lease: held.clone(),
                backend_incarnation: incarnation,
                policy_generation,
            },
            descriptor,
        ));
        receipt.keep_card(card.clone())?;
        let window = Window {
            deadline: self.host.until,
            original_lifetime: self.host.until,
        };
        let seed = u64::from_be_bytes(self.host.random()?);
        let serve = self.serve();
        let attached = coordinator.attach(ctx, &receipt.lifetime, held, card, window, |s, d, t| {
            Nic::start(s, d, t, seed, serve)
        });
        match attached {
            Ok(attachment) => receipt.keep_attachment(attachment)?,
            Err(e) => {
                if let Some(attachment) = e.receipt {
                    receipt.keep_attachment(attachment)?;
                }
                return Err(e.error.into());
            }
        }
        let scope = ctx.deadline().map(qmp::Context::until).unwrap_or_default();
        control.activate(&scope).await?;
        // Only the agent shows that the system inside runs. A running process
        // or a connected network card does not.
        let agent = qga::boot::connect(ctx, &prepared.qga_socket(), &self.host.random).await?;
        if let Some(engine) = &self.engine {
            engine.ready(ctx, self.service.lifetime()).await?;
        }
        let terminal = self.terminal(prepared, &receipt.lifetime)?;
        let (log, id) = (self.host.log.clone(), self.owner.instance.clone());
        receipt.publish(agent.patient(), terminal, move |why| {
            log(&format!("Instance {id} was stopped, because the outcome of a Run Command in it is not known: {why}. Delete its stack and create it again."));
        })
    }
}

impl tenka_sim_guest::lease::Backend for Machine {
    type Error = io::Error;
    fn dispatch<'a>(
        &'a self,
        ctx: &'a Context,
        i: Intent,
    ) -> Pending<'a, (Disposition, Option<io::Error>)> {
        self.backend.dispatch(ctx, i)
    }
    fn observe<'a>(&'a self, ctx: &'a Context, i: Intent) -> Pending<'a, io::Result<Observation>> {
        self.backend.observe(ctx, i)
    }
}

impl fleet::Machine for Machine {
    type Receipt = Receipt;
    async fn launch(&self, ctx: &Context, _: &Context, _: &Plan) -> LaunchResult<Receipt> {
        let mut receipt = None;
        let result = self.start(ctx, &mut receipt).await;
        LaunchResult { receipt, result }
    }
    fn seal_nic(&self) {
        self.backend.seal_nic();
        self.network.close();
    }
    async fn wait_cleanup(&self, ctx: &Context, receipt: Option<&Receipt>) -> Result<()> {
        match receipt {
            Some(receipt) if !self.shell => receipt.ended(ctx).await?,
            Some(receipt) if receipt.gone(ctx).await? => {}
            _ => self.backend.wait_cleanup(ctx).await?,
        }
        match self.backend.prepared() {
            Some(p) => {
                vm_journal::record_exit(&self.host.db, ctx, &self.plan, p.record())?;
                // Its disk alone takes gigabytes.
                tokio::task::spawn_blocking(move || p.discard()).await?
            }
            None => Ok(()),
        }
    }
}
