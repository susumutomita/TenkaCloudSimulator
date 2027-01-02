//! Read-only readiness for a retained CloudFormation generation. This is
//! never a grant for later I/O. Run on a blocking worker, like Lease::transact.
#[cfg(test)]
mod tests;
use super::{
    coordinator,
    lease::{
        self, Database, Error, Lease, Owner, Result, State,
        attachment::{self, Issuance},
    },
    network::{self, Snapshot},
};
use rusqlite::{Transaction, params};
use sha2::{Digest, Sha256};
use std::{
    net::Ipv4Addr,
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
};
use tenka_sim_guest::{
    battle::instance::{Plan, nic},
    probe::attachment::Descriptor,
    qga::Context,
};

pub trait Receipt {
    fn ready(&self) -> bool;
    fn issuance(&self) -> Option<Issuance>;
    /// Capture the actual resource while the receipt is ready and unsealed.
    /// Keep the original seal flag and lease, never recreate them from SQL.
    fn resource(&self) -> Option<Resource>;
}

pub struct Resource {
    pub network: Arc<network::Lease>,
    pub descriptor: Descriptor,
    pub issuance: Issuance,
    pub sealed: Arc<AtomicBool>,
}

pub trait Live<S: Receipt> {
    type Runtime;
    /// Look up the deployment in this stack store's live attempts. Hold its
    /// attempt guard throughout inspect. The target must come from the
    /// canonical command runtime, never from an SQL row or a shell session.
    fn with_attempt(
        &self,
        owner: &Owner,
        inspect: impl FnOnce(Retained<'_, Self::Runtime, S>) -> Result<()>,
    ) -> Result<()>;
}

pub struct Retained<'a, T, S> {
    pub database: &'a Database,
    pub runtime: &'a Arc<T>,
    pub command_runtime: &'a Arc<T>,
    pub network_database: &'a Database,
    pub registry: &'a network::Registry,
    pub attempt_runtime: &'a Arc<T>,
    pub revoked: bool,
    pub plan: &'a Plan,
    pub logical: &'a str,
    pub physical: &'a str,
    pub target_plan: &'a Plan,
    pub source: &'a Arc<S>,
    pub network: &'a Arc<network::Lease>,
    pub backend_network: &'a Arc<network::Lease>,
    pub backend_owner: &'a Owner,
    /// Recheck retained target identity, shutdown and sealing under the fleet lock.
    pub current: &'a dyn Fn() -> bool,
}
pub type Check<'a> = dyn FnMut(&Owner, &Snapshot, Ipv4Addr) -> Result<()> + 'a;

fn require(ok: bool) -> Result<()> {
    ok.then_some(()).ok_or_else(Error::invalid)
}

pub fn verify<S: Receipt>(
    ctx: &Context,
    db: &Database,
    source: &Arc<S>,
    live: &impl Live<S>,
    check: Option<&mut Check<'_>>,
) -> Result<()> {
    require(!ctx.is_cancelled() && source.ready())?;
    let issued = source.issuance().ok_or_else(Error::invalid)?;
    let owner = &issued.lease.owner;
    let mut checked = false;
    live.with_attempt(owner, |r| {
        let plan = r.plan.data();
        require(
            !r.revoked
                && Arc::ptr_eq(db, r.database)
                && Arc::ptr_eq(r.runtime, r.attempt_runtime)
                && Arc::ptr_eq(r.runtime, r.command_runtime)
                && plan.stack_id == owner.deployment
                && plan.region == owner.region
                && plan.instance_id == owner.instance
                && r.physical == owner.instance
                && Arc::ptr_eq(source, r.source)
                && r.target_plan.canonical() == r.plan.canonical()
                && (r.current)()
                && source.ready(),
        )?;
        readback(ctx, db, &issued, r.logical, r.plan.canonical())?;
        require(
            (r.current)()
                && source.ready()
                && Arc::ptr_eq(db, r.network_database)
                && r.registry.owns(r.network, &owner.region, &owner.deployment)
                && Arc::ptr_eq(r.network, r.backend_network)
                && r.backend_owner == owner,
        )?;
        let resource = source.resource().ok_or_else(Error::invalid)?;
        require(
            Arc::ptr_eq(r.network, &resource.network)
                && resource.issuance == issued
                && issued.backend_incarnation != [0; 32]
                && !resource.sealed.load(Ordering::SeqCst)
                && !ctx.is_cancelled(),
        )?;
        membership(ctx, &r, &resource, check)?;
        checked = !ctx.is_cancelled() && (r.current)() && source.ready();
        require(checked)
    })
    .map_err(|_| Error::invalid())?;
    require(checked)
}

/// The machine of this plan still runs under this lease.
pub(super) fn held(tx: &Transaction<'_>, lease: &Lease, canonical: &str) -> Result<()> {
    let owner = &lease.owner;
    let (state, plan): (String, String) = tx.query_row(
        "SELECT state,plan FROM aws_ec2_instance_runtime WHERE region=? AND stack_id=? AND instance=?",
        params![owner.region, owner.deployment, owner.instance],
        |row| Ok((row.get(0)?, row.get(1)?)),
    )?;
    require(
        state == "ready"
            && plan == canonical
            && lease.state == State::Held
            && lease::read(tx, owner)?.0 == *lease,
    )
}

fn readback(
    ctx: &Context,
    db: &Database,
    issued: &Issuance,
    logical: &str,
    canonical: &str,
) -> Result<()> {
    let owner = &issued.lease.owner;
    let raw: String = {
        let mut conn = db.lock().map_err(|_| Error::invalid())?;
        require(!ctx.is_cancelled())?;
        let tx = conn.transaction()?;
        held(&tx, &issued.lease, canonical)?;
        tx.commit()?;
        conn.query_row(
            "SELECT s.document FROM aws_cfn_stacks s
 JOIN aws_cfn_ownership o ON o.stack_id=s.id
 WHERE s.region=? AND s.id=? AND o.namespace=?
 AND o.kind='AWS::EC2::Instance' AND o.physical_id=?",
            params![
                owner.region,
                owner.deployment,
                format!("ec2-instance:{}", owner.region),
                owner.instance
            ],
            |row| row.get(0),
        )?
    };
    let stack: crate::cfn::records::Record =
        serde_json::from_str(&raw).map_err(|_| Error::invalid())?;
    let mut instances = stack
        .resources
        .iter()
        .filter(|r| r.kind == "AWS::EC2::Instance");
    require(
        stack.status == "CREATE_COMPLETE"
            && stack.region == owner.region
            && stack.id == owner.deployment
            && instances
                .next()
                .is_some_and(|r| r.physical_id == owner.instance && r.logical_id == logical)
            && instances.next().is_none(),
    )
}

pub(super) fn digest(d: &attachment::Descriptor) -> Result<String> {
    use std::fmt::Write;
    let mut hex = String::with_capacity(64);
    for byte in Sha256::digest(lease::canonical(d)?) {
        write!(hex, "{byte:02x}").expect("format hex");
    }
    Ok(hex)
}

fn membership<S: Receipt, T>(
    ctx: &Context,
    r: &Retained<'_, T, S>,
    resource: &Resource,
    check: Option<&mut Check<'_>>,
) -> Result<()> {
    let issued = &resource.issuance;
    let owner = &issued.lease.owner;
    let plan = r.target_plan.data();
    let mut groups = plan.security_group_ids.clone();
    groups.sort();
    r.network
        .transact(ctx, |s| {
            require(
                r.network.matches_membership(s)
                    && s.region == owner.region
                    && s.stack_id == owner.deployment
                    && !s.vpc_id.is_empty()
                    && s.subnet_id == plan.subnet_id
                    && lease::hex(&s.seal)
                    && groups == s.security_group_ids,
            )?;
            let (mut d, _) = nic::descriptor(
                &owner.account,
                &owner.deployment,
                &owner.instance,
                &s.subnet_cidr,
                &s.gateway_ipv4,
                s.ingress
                    .iter()
                    .map(|rule| (rule.protocol.as_str(), rule.from_port, rule.to_port)),
            )
            .map_err(|_| Error::invalid())?;
            d.binding.backend_incarnation = issued.backend_incarnation;
            // A later ingress removal changes admission, not the original NIC port list.
            d.config
                .nic
                .service_ports
                .clone_from(&resource.descriptor.config.nic.service_ports);
            let canonical = coordinator::descriptor(&d)?;
            require(
                canonical == coordinator::descriptor(&resource.descriptor)?
                    && digest(&canonical)? == issued.policy_generation
                    && !resource.sealed.load(Ordering::SeqCst)
                    && !ctx.is_cancelled(),
            )?;
            if let Some(check) = check {
                check(owner, s, d.config.nic.peer_ip)?;
                require(r.network.active() && r.source.ready() && !ctx.is_cancelled())?;
            }
            Ok(())
        })
        .map_err(|_| Error::invalid())
}
