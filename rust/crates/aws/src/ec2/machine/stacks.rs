//! Starts and stops the instances of stacks as machines on this computer. The
//! steps of a stack are made on threads that may block, one at a time for each
//! stack, so a start and a stop of the same instance never overlap.
use super::{Host, Machine, Purpose, Receipt, commands};
use crate::{
    cloudformation::machines::{Exchange, Machines, Requested},
    ec2::{
        completed,
        lease::{self, Lease},
        runtime::Runtime,
        vm_journal,
        web::LIMIT,
    },
    ssm::inventory::{ManagedNodes, Node},
};
use anyhow::{Result, ensure};
use http::Response;
use rusqlite::Transaction;
use std::{sync::Arc, time::Duration};
use tenka_sim_guest::{
    battle::instance::{Images, Plan, fleet::Target},
    net::tcp,
    probe::attachment::DIAL_LIFETIME,
    qga::Context,
    vm::recover::check_exited,
};
use tenka_sim_rules::{
    aws::ec2::web::{self, Refusal},
    inventory::invalid_node,
    parameters::Failure,
};
use tenka_sim_wire::outbound;
use tokio::{runtime::Handle, time::Instant};

/// Without hardware support for virtual machines a start takes minutes.
const START: Duration = Duration::from_secs(900);
const STOP: Duration = Duration::from_secs(15);
/// For the packet that is on its way into a machine.
const PAUSE: Duration = Duration::from_secs(10);
const WATCH: Duration = Duration::from_secs(1);
const _: () = assert!(LIMIT.as_secs() == DIAL_LIFETIME.as_secs());

type Ready = dyn Fn(Arc<Receipt>) -> Result<()> + Send + Sync;
pub struct Instances {
    host: Arc<Host>,
    pub(super) runtime: Runtime<Machine>,
    pub(super) handle: Handle,
    ready: Box<Ready>,
}

/// The lease of a machine that runs, if the database still has it that way.
fn current(
    ctx: &Context,
    tx: &Transaction<'_>,
    target: &Target<Machine>,
    region: &str,
    instance: &str,
) -> Result<Lease> {
    let lease = target.receipt(ctx)?.lease()?;
    ensure!(lease.owner.instance == instance && lease.owner.region == region);
    completed::held(tx, &lease, target.plan().canonical())?;
    Ok(lease)
}

impl Instances {
    /// `ready` learns of each machine before its stack is complete.
    pub fn new(
        host: Arc<Host>,
        images: Vec<String>,
        handle: Handle,
        ready: impl Fn(Arc<Receipt>) -> Result<()> + Send + Sync + 'static,
    ) -> Result<Self> {
        Ok(Self {
            runtime: Runtime::new(host.db.clone(), Images::new(images), host.lifetime.clone())?,
            host,
            handle,
            ready: Box::new(ready),
        })
    }
    /// The machine of an instance, while it runs.
    pub fn receipt(&self, ctx: &Context, region: &str, instance: &str) -> Result<Arc<Receipt>> {
        self.runtime.target(region, instance)?.receipt(ctx)
    }
    /// The machine of an instance while it runs, and the lease under which the
    /// database has it. A machine that is only on its way has neither.
    pub(super) fn held(
        &self,
        ctx: &Context,
        region: &str,
        instance: &str,
    ) -> Result<(Arc<Receipt>, Lease)> {
        let target = self.runtime.target(region, instance)?;
        let lease = {
            let db = self.host.db.lock();
            let mut db = db.map_err(|_| anyhow::anyhow!("the database is not usable"))?;
            ctx.check()?;
            let tx = db.transaction()?;
            let lease = current(ctx, &tx, &target, region, instance)?;
            tx.commit()?;
            lease
        };
        Ok((target.receipt(ctx)?, lease))
    }
    pub(super) fn host(&self) -> &Arc<Host> {
        &self.host
    }
    pub fn configured(&self) -> bool {
        self.runtime.configured()
    }
    /// Stops every machine. Repeat it after an error.
    pub async fn shutdown(&self, ctx: &Context) -> Result<()> {
        self.runtime.shutdown(ctx).await
    }

    fn plan(&self, i: &Requested) -> Result<Plan> {
        self.runtime.images().prepare_resource(
            &i.region,
            &i.stack_id,
            &i.logical_id,
            &i.physical_id,
            &i.properties,
        )
    }
    async fn launch(&self, i: &Requested, unwanted: &dyn Fn() -> bool) -> Result<()> {
        let ctx = self.host.lifetime.child(Instant::now() + START);
        let plan = self.plan(i)?;
        let launch = self.runtime.launch(
            &ctx,
            plan,
            |owner, plan| {
                let purpose = Purpose::Instance(i.engine.clone());
                Machine::new(&ctx, &self.host, owner, plan, purpose)
            },
            async |receipt| (self.ready)(receipt),
        );
        tokio::pin!(launch);
        let mut watch = tokio::time::interval(WATCH);
        loop {
            tokio::select! {
                result = &mut launch => return Ok(result.map(drop)?),
                _ = watch.tick() => if unwanted() { ctx.cancel() },
            }
        }
    }
    async fn end(&self, i: &Requested) -> Result<()> {
        let ctx = Context::until(Instant::now() + STOP);
        // A start that failed early has nothing to seal. The wait decides.
        let _ = self
            .runtime
            .seal(&ctx, &i.region, &i.stack_id, &i.physical_id)
            .await;
        self.runtime
            .wait_cleanup(&ctx, &i.region, &i.stack_id, &i.physical_id)
            .await
    }
    /// Another run of the simulator started this machine.
    fn recover(&self, i: &Requested) -> Result<(), String> {
        let ctx = Context::until(Instant::now() + STOP);
        let id = &i.physical_id;
        let left = vm_journal::left(&self.host.db, &ctx, &i.region, &i.stack_id, id).map_err(
            |e| {
                (self.host.log)(&format!("The records of instance {id} are not usable: {e:#}"));
                format!("The records of the virtual machine of {id} are missing or inconsistent. Check the database of the simulator and the QEMU process before you delete the stack again.")
            },
        )?;
        let vm_journal::Left::Process(record) = left else {
            return Ok(());
        };
        check_exited(&ctx, &record).map_err(|e| {
            (self.host.log)(&format!("Instance {id} may still run: {e:#}"));
            format!("Instance {id} and its stack were kept. Look for a QEMU process with the UUID {} on the computer that started it, stop it if it still runs, and delete the stack again.", record.uuid)
        })
    }
}

impl ManagedNodes for Instances {
    /// The caller has the database, so this waits for nothing.
    fn current(&self, tx: &Transaction<'_>, region: &str, instance: &str) -> Result<Node, Failure> {
        let node = || {
            let target = self.runtime.target(region, instance)?;
            let held = current(&self.host.lifetime, tx, &target, region, instance)?;
            commands::tags(tx, &held)?;
            let (_, record) = lease::read(tx, &held.owner)?;
            anyhow::Ok(Node {
                region: region.into(),
                instance: instance.into(),
                deployment: held.owner.deployment,
                plan: target.plan().canonical().into(),
                fence: held.intent.fence,
                lease: held.intent.lease,
                record,
            })
        };
        node().map_err(|_| invalid_node())
    }
}

/// Whether the card ended a connection that carried too many packets.
fn exhausted(mut e: &(dyn std::error::Error + 'static)) -> bool {
    loop {
        let io = e.downcast_ref::<std::io::Error>();
        if let Some(inner) = io.and_then(std::io::Error::get_ref) {
            return inner.downcast_ref() == Some(&tcp::Error::Budget);
        }
        let Some(next) = e.source() else { return false };
        e = next;
    }
}

impl Machines for Instances {
    fn image(&self, parameter: &str) -> Option<String> {
        self.runtime
            .images()
            .public_parameter(parameter)
            .map(str::to_owned)
    }
    fn check(&self, i: &Requested) -> Result<(), String> {
        let check = || {
            ensure!(
                self.configured(),
                "The simulator stops its virtual machines."
            );
            self.plan(i).map(drop)
        };
        check().map_err(|e| e.to_string())
    }
    fn start(&self, i: &Requested, unwanted: &dyn Fn() -> bool) -> Result<(), String> {
        self.handle.block_on(self.launch(i, unwanted)).map_err(|e| {
            (self.host.log)(&format!("Instance {} did not start: {e:#}", i.physical_id));
            "The local virtual machine did not become ready. The log of the simulator says why."
                .into()
        })
    }
    fn stop(&self, i: &Requested) -> Result<(), String> {
        if !self.runtime.reserved(&i.physical_id) {
            return self.recover(i);
        }
        self.handle.block_on(self.end(i)).map_err(|e| {
            (self.host.log)(&format!("Instance {} did not stop: {e:#}", i.physical_id));
            "The simulator cannot tell whether the instance has stopped. Its log says why.".into()
        })
    }
    fn follow(&self, region: &str, stack_id: &str, change: &mut dyn FnMut()) -> bool {
        let ctx = self.host.lifetime.child(Instant::now() + PAUSE);
        let actor = self.host.networks.actor(region, stack_id);
        let mut ran = false;
        let followed = self.handle.block_on(actor.follow(&ctx, || {
            ran = true;
            change();
        }));
        if let (true, Err(e)) = (ran, followed) {
            // The next packet closes the network of the machine.
            (self.host.log)(&format!("The machine of {stack_id} lost its network: {e}"));
        }
        ran
    }
    fn ask(&self, exchange: Exchange<'_>) -> Result<Response<Vec<u8>>, Refusal> {
        let ctx = self.host.lifetime.child(Instant::now() + exchange.limit);
        let silent = Refusal::Silent(exchange.limit);
        let answer = async {
            let receipt = self.receipt(&ctx, exchange.region, exchange.instance);
            let receipt = receipt.map_err(|_| Refusal::Missing)?;
            let stream = receipt.dial(&ctx, exchange.port, exchange.source).await?;
            outbound::exchange(stream, exchange.request, web::ANSWER)
                .await
                .map_err(|e| match e {
                    outbound::Error::Connection(e) if !exhausted(&e) => Refusal::Broken,
                    _ => Refusal::Answer,
                })
        };
        self.handle.block_on(async {
            tokio::select! {
                answer = answer => match answer {
                    Err(Refusal::Broken) if ctx.is_cancelled() => Err(silent),
                    answer => answer,
                },
                _ = ctx.cancelled() => Err(silent),
            }
        })
    }
}
