//! Starts and stops the instances of stacks as machines on this computer. The
//! steps of a stack are made on threads that may block, one at a time for each
//! stack, so a start and a stop of the same instance never overlap.
use super::{Host, Machine, Receipt};
use crate::{
    cloudformation::machines::{Machines, Requested},
    ec2::{completed, lease::Lease, runtime::Runtime, vm_journal},
};
use anyhow::{Result, ensure};
use std::{sync::Arc, time::Duration};
use tenka_sim_guest::{
    battle::instance::{Images, Plan},
    qga::Context,
    vm::recover::check_exited,
};
use tokio::{runtime::Handle, time::Instant};

/// Without hardware support for virtual machines a start takes minutes.
const START: Duration = Duration::from_secs(900);
const STOP: Duration = Duration::from_secs(15);
const WATCH: Duration = Duration::from_secs(1);

type Ready = dyn Fn(Arc<Receipt>) -> Result<()> + Send + Sync;
type Log = dyn Fn(&str) + Send + Sync;
pub struct Instances {
    host: Arc<Host>,
    runtime: Runtime<Machine>,
    handle: Handle,
    ready: Box<Ready>,
    log: Box<Log>,
}

impl Instances {
    /// `ready` learns of each machine before its stack is complete. `log` is
    /// for the operator: the reasons in it can name files of this computer.
    pub fn new(
        host: Arc<Host>,
        images: Vec<String>,
        handle: Handle,
        ready: impl Fn(Arc<Receipt>) -> Result<()> + Send + Sync + 'static,
        log: impl Fn(&str) + Send + Sync + 'static,
    ) -> Result<Self> {
        Ok(Self {
            runtime: Runtime::new(host.db.clone(), Images::new(images), host.lifetime.clone())?,
            host,
            handle,
            ready: Box::new(ready),
            log: Box::new(log),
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
        let lease = target.receipt(ctx)?.lease()?;
        ensure!(lease.owner.instance == instance && lease.owner.region == region);
        {
            let db = self.host.db.lock();
            let mut db = db.map_err(|_| anyhow::anyhow!("the database is not usable"))?;
            ctx.check()?;
            let tx = db.transaction()?;
            completed::held(&tx, &lease, target.plan().canonical())?;
            tx.commit()?;
        }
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
            |owner, plan| Machine::new(&ctx, &self.host, owner, plan),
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
                (self.log)(&format!("The records of instance {id} are not usable: {e:#}"));
                format!("The records of the virtual machine of {id} are missing or inconsistent. Check the database of the simulator and the QEMU process before you delete the stack again.")
            },
        )?;
        let vm_journal::Left::Process(record) = left else {
            return Ok(());
        };
        check_exited(&ctx, &record).map_err(|e| {
            (self.log)(&format!("Instance {id} may still run: {e:#}"));
            format!("Instance {id} and its stack were kept. Look for a QEMU process with the UUID {} on the computer that started it, stop it if it still runs, and delete the stack again.", record.uuid)
        })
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
            (self.log)(&format!("Instance {} did not start: {e:#}", i.physical_id));
            "The local virtual machine did not become ready. The log of the simulator says why."
                .into()
        })
    }
    fn stop(&self, i: &Requested) -> Result<(), String> {
        if !self.runtime.reserved(&i.physical_id) {
            return self.recover(i);
        }
        self.handle.block_on(self.end(i)).map_err(|e| {
            (self.log)(&format!("Instance {} did not stop: {e:#}", i.physical_id));
            "The simulator cannot tell whether the instance has stopped. Its log says why.".into()
        })
    }
}
