//! Run Command inside the machines that run. An instance ID alone names no
//! machine: its stack, its plan and its lease in the database have to match the
//! machine that this simulator started. Nothing here starts one.
use super::Instances;
use crate::{
    cfn::{records::Record, vpc},
    ec2::{
        command_journal::{self, INVALID, UNKNOWN, store::Store},
        lease::Lease,
    },
    ssm::commands::{Api, Targets},
};
use anyhow::{Context as _, Result, anyhow, ensure};
use rusqlite::{Transaction, params};
use std::{collections::BTreeMap, sync::Arc};
use tenka_sim_guest::{
    battle::instance::commands::{Backend, Journal, Owner, Provider},
    command::DurableIntent as Intent,
    qga::Context,
};

const KIND: &str = "AWS::EC2::Instance";

/// The commands that the guests of this simulator run.
pub type Running = Backend<Commands>;

/// What the journal of the commands needs from the machines.
pub struct Commands {
    instances: Arc<Instances>,
    now_ms: Box<dyn Fn() -> i64 + Send + Sync>,
}

impl Commands {
    /// Close the returned backend before the machines: it waits for the end of
    /// every command it gave to one.
    pub fn api(
        instances: Arc<Instances>,
        now_ms: impl Fn() -> i64 + Send + Sync + 'static,
    ) -> Result<(Api<Running>, Arc<Running>)> {
        let db = instances.host().db.clone();
        command_journal::initialize(&db)?;
        let backend = Arc::new(Backend::new(Arc::new(Self {
            instances,
            now_ms: Box::new(now_ms),
        })));
        let api = Api::new(Store::new(db, backend.clone())?)?;
        Ok((api, backend))
    }
}

impl Provider for Commands {
    type Lease = Lease;
    fn now_ms(&self) -> i64 {
        (self.now_ms)()
    }
    fn admitted(&self, ctx: &Context, intent: &Intent) -> Result<Lease> {
        command_journal::admitted(&self.instances.host().db, ctx, intent)
    }
    async fn target(&self, ctx: &Context, lease: &Lease) -> Result<Arc<Owner>> {
        let owner = &lease.owner;
        let (receipt, current) = self.instances.held(ctx, &owner.region, &owner.instance)?;
        ensure!(current == *lease, UNKNOWN);
        receipt.commands()
    }
    fn transaction<T>(
        &self,
        ctx: &Context,
        run: impl FnOnce(&mut dyn Journal) -> Result<T>,
    ) -> Result<T> {
        command_journal::transaction(&self.instances.host().db, ctx, run)
    }
}

impl Targets for Backend<Commands> {
    async fn resolve(&self, ctx: &Context, region: &str, id: &str) -> Result<Lease> {
        let held = self.provider().instances.held(ctx, region, id);
        Ok(held.context(UNKNOWN)?.1)
    }
    fn tags(
        &self,
        ctx: &Context,
        tx: &Transaction<'_>,
        lease: &Lease,
    ) -> Result<BTreeMap<String, String>> {
        ctx.check()?;
        tags(tx, lease)
    }
}

/// The tags of an instance, whose complete stack owns it and nothing else does.
pub(super) fn tags(tx: &Transaction<'_>, lease: &Lease) -> Result<BTreeMap<String, String>> {
    let owner = &lease.owner;
    let document: String = tx.query_row(
        "SELECT s.document FROM aws_cfn_stacks s
         JOIN aws_cfn_ownership o ON o.stack_id=s.id
         WHERE s.region=? AND s.id=? AND o.namespace=? AND o.kind=? AND o.physical_id=?",
        params![
            owner.region,
            owner.deployment,
            format!("ec2-instance:{}", owner.region),
            KIND,
            owner.instance
        ],
        |row| row.get(0),
    )?;
    let stack: Record = serde_json::from_str(&document)?;
    let mut instances = stack
        .resources
        .iter()
        .filter(|r| r.kind == KIND && r.physical_id == owner.instance);
    let instance = instances.next().context(INVALID)?;
    ensure!(
        instances.next().is_none()
            && stack.status == "CREATE_COMPLETE"
            && stack.id == owner.deployment
            && stack.region == owner.region
            && instance.properties["IamInstanceProfile"] == *owner.profile_name,
        INVALID
    );
    vpc::tags(&instance.properties["Tags"]).map_err(|_| anyhow!(INVALID))
}
