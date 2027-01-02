//! Durable EC2 launch boundary. SQL guards the reservation and publication.
//! The fleet retains cleanup authority even when the caller drops its future.
#[cfg(test)]
pub(super) mod tests;

use super::lease::{ACCOUNT, Database, LIMIT, Owner};
use anyhow::{Context as _, Result, ensure};
use rusqlite::{Connection, params};
use std::sync::{Arc, MutexGuard};
use tenka_sim_guest::{
    battle::instance::{
        Images, Plan,
        fleet::{Fleet, Machine, Target},
    },
    qga::Context,
};

/// Carries the retained receipt even on a failed VM start or publication.
pub struct LaunchFailure<R> {
    pub receipt: Option<Arc<R>>,
    pub cause: anyhow::Error,
}
impl<R> std::fmt::Display for LaunchFailure<R> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        std::fmt::Display::fmt(&self.cause, f)
    }
}
impl<R> std::fmt::Debug for LaunchFailure<R> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("LaunchFailure")
            .field("retained", &self.receipt.is_some())
            .field("cause", &self.cause)
            .finish()
    }
}
impl<R> std::error::Error for LaunchFailure<R> {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        Some(self.cause.as_ref())
    }
}
fn checked<'a>(db: &'a Database, ctx: &Context) -> Result<MutexGuard<'a, Connection>> {
    ctx.check()?;
    let guard = lock(db)?;
    ctx.check()?;
    Ok(guard)
}

pub struct Runtime<M: Machine> {
    db: Database,
    fleet: Arc<Fleet<M>>,
}
fn lock(db: &Database) -> Result<MutexGuard<'_, Connection>> {
    db.lock()
        .map_err(|_| anyhow::anyhow!("EC2 runtime database poisoned"))
}
impl<M: Machine> Runtime<M> {
    pub fn new(db: Database, images: Images, lifetime: Context) -> Result<Self> {
        let journal = db.clone();
        let fleet = Fleet::with_journal(
            images,
            lifetime,
            Arc::new(move |ctx: &Context, plan: &Plan| {
                ctx.check()?;
                let d = plan.data();
                checked(&journal,ctx)?.execute("UPDATE aws_ec2_instance_runtime SET state='seal_pending' WHERE region=? AND instance=? AND stack_id=?",params![d.region,d.instance_id,d.stack_id])?;
                Ok(())
            }),
        )?;
        lock(&db)?.execute_batch(include_str!(
            "../../../../generated/schema/source-aws_ec2_instance_runtime.sql"
        ))?;
        Ok(Self { db, fleet })
    }
    pub fn images(&self) -> &Images {
        self.fleet.images()
    }
    pub fn configured(&self) -> bool {
        self.fleet.configured()
    }
    pub fn reserved(&self, instance: &str) -> bool {
        self.fleet.reserved(instance)
    }
    fn owner(&self, ctx: &Context, plan: &Plan) -> Result<Owner> {
        let d = plan.data();
        let mut db = checked(&self.db, ctx)?;
        let tx = db.transaction()?;
        // Only a machine outside every stack has no profile.
        let profile_id = match d.profile_name.as_str() {
            "" => String::new(),
            name => {
                let found = crate::roles::guest_profile(&tx, name)?;
                found.context("The instance profile does not exist.")?.1
            }
        };
        tx.commit()?;
        Ok(Owner {
            account: ACCOUNT.into(),
            region: d.region.clone(),
            instance: d.instance_id.clone(),
            deployment: d.stack_id.clone(),
            profile_name: d.profile_name.clone(),
            profile_id,
        })
    }
    pub async fn launch(
        &self,
        ctx: &Context,
        plan: Plan,
        make: impl FnOnce(Owner, &Plan) -> Result<Arc<M>>,
        on_ready: impl AsyncFnOnce(Arc<M::Receipt>) -> Result<()>,
    ) -> Result<Arc<M::Receipt>, LaunchFailure<M::Receipt>> {
        let mut attempt = self.fleet.begin(plan).map_err(|cause| LaunchFailure {
            receipt: None,
            cause,
        })?;
        let result:Result<()> = async {
            let d=attempt.plan().data();
            let rows=checked(&self.db,ctx)?.execute(
                "INSERT INTO aws_ec2_instance_runtime(region,stack_id,instance,plan,state)
                 SELECT ?,?,?,?,'launch_pending' WHERE (SELECT count(*) FROM aws_ec2_instance_runtime)<?",
                params![d.region,d.stack_id,d.instance_id,attempt.plan().canonical(),i64::try_from(LIMIT)?],
            )?;
            ensure!(rows==1,"EC2 launch reservation failed");
            attempt.reserve()?;
            let owner=self.owner(ctx,attempt.plan())?;
            ctx.check()?;
            let machine=make(owner,attempt.plan())?;
            attempt.install(machine)?;
            let receipt=attempt.launch(ctx).await?;
            on_ready(receipt).await?;
            let d=attempt.plan().data();
            let rows=checked(&self.db,ctx)?.execute(
                "UPDATE aws_ec2_instance_runtime SET state='ready'
                 WHERE region=? AND instance=? AND stack_id=? AND plan=? AND state='launch_pending'",
                params![d.region,d.instance_id,d.stack_id,attempt.plan().canonical()],
            )?;
            ensure!(rows==1,"EC2 launch reservation changed");
            Ok(())
        }.await;
        let receipt = attempt.receipt();
        if let Err(cause) = result {
            let _ = attempt.abort(ctx).await;
            return Err(LaunchFailure { receipt, cause });
        }
        attempt
            .finish_or_abort(ctx)
            .await
            .map_err(|cause| LaunchFailure { receipt, cause })
    }
    pub fn target(&self, region: &str, instance: &str) -> Result<Target<M>> {
        self.fleet.target(region, instance)
    }
    pub async fn seal(
        &self,
        ctx: &Context,
        region: &str,
        stack: &str,
        instance: &str,
    ) -> Result<()> {
        self.fleet.seal(ctx, region, stack, instance).await
    }
    pub async fn wait_cleanup(
        &self,
        ctx: &Context,
        region: &str,
        stack: &str,
        instance: &str,
    ) -> Result<()> {
        self.fleet.wait_cleanup(ctx, region, stack, instance).await
    }
    /// See [`Fleet::forget`].
    pub fn forget(&self, region: &str, stack: &str, instance: &str) -> Result<()> {
        self.fleet.forget(region, stack, instance)
    }
    pub async fn shutdown(&self, ctx: &Context) -> Result<()> {
        self.fleet.shutdown(ctx).await
    }
}
