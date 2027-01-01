//! What AWS services need from the computer that runs the instances of stacks.
//! They know nothing else about a virtual machine, and work the same with a fake.
use super::{
    Error, Result, instance, internal,
    records::{Record, Resource},
};
use http::{Request, Response};
use rusqlite::{Transaction, params};
use serde_json::Value;
use std::{sync::Arc, time::Duration};
use tenka_sim_rules::aws::ec2::web::{PrivateSource, Refusal};
use time::OffsetDateTime;

/// The DB instance of a stack. The machine of the only instance of that stack
/// runs its engine.
pub trait Engine: Send + Sync {
    /// Where the engine will listen. An error once it runs.
    fn place(&self, tx: &Transaction<'_>) -> std::result::Result<Place, String>;
    /// What the machine sets up there, with the password.
    fn settings(&self, place: &Place, reachable: bool) -> Value;
    /// Saves that this version accepts connections.
    fn runs(
        &self,
        tx: &Transaction<'_>,
        version: &str,
        now: OffsetDateTime,
    ) -> std::result::Result<(), String>;
}
pub struct Place {
    pub subnet: String,
    pub groups: Vec<String>,
    pub address: String,
    pub endpoint: String,
    pub port: u16,
}

/// One instance of one stack, as its template declares it.
#[derive(Clone)]
pub struct Requested {
    pub region: String,
    pub stack_id: String,
    pub logical_id: String,
    pub physical_id: String,
    pub properties: Value,
    pub engine: Option<Arc<dyn Engine>>,
}
impl Requested {
    pub(super) fn new(stack: &Record, r: &Resource) -> Self {
        Self {
            region: stack.region.clone(),
            stack_id: stack.id.clone(),
            logical_id: r.logical_id.clone(),
            physical_id: r.physical_id.clone(),
            properties: r.properties.clone(),
            #[cfg(feature = "stack-rds")]
            engine: super::rds::engine(stack),
            #[cfg(not(feature = "stack-rds"))]
            engine: None,
        }
    }
}

/// One plain HTTP request to a port of an instance.
pub struct Exchange<'a> {
    pub region: &'a str,
    pub instance: &'a str,
    pub port: u16,
    /// Without it the client is outside the VPC.
    pub source: Option<PrivateSource>,
    /// Its address is a path, and its host a header.
    pub request: Request<Vec<u8>>,
    pub limit: Duration,
}

pub trait Machines: Send + Sync {
    /// The image that stands for a public AMI parameter of AWS.
    fn image(&self, parameter: &str) -> Option<String>;
    /// Refuses what this computer cannot run, before anything is saved.
    fn check(&self, instance: &Requested) -> std::result::Result<(), String>;
    /// Returns when the system inside runs. Ends early once `unwanted` is true.
    fn start(
        &self,
        instance: &Requested,
        unwanted: &dyn Fn() -> bool,
    ) -> std::result::Result<(), String>;
    /// Returns when the machine and its network connection are gone. An error
    /// says why that is not known. Then the stack keeps what the machine uses.
    fn stop(&self, instance: &Requested) -> std::result::Result<(), String>;
    /// Runs a change that takes rules from a security group of a stack. Its
    /// machine takes no packet meanwhile, and follows the new rules after it.
    /// The change does not run when the machine does not pause. It must not
    /// leave a lock on the database behind.
    fn follow(&self, region: &str, stack_id: &str, change: &mut dyn FnMut()) -> bool;
    /// The only way of HTTP into a machine. No address in the exchange can lead
    /// anywhere else. The caller holds no lock on the database.
    fn ask(&self, exchange: Exchange<'_>) -> std::result::Result<Response<Vec<u8>>, Refusal>;
}

/// How far the instance of a stack got, in `Resource::launch`. Empty before
/// its start. A step is saved before its effect, so no stack removes what a
/// machine still uses, also after a restart.
#[cfg(all(feature = "python", not(target_family = "wasm")))]
pub(super) const STARTING: &str = "STARTING";
/// It runs, or nobody knows: stop it before anything is removed.
#[cfg(all(feature = "python", not(target_family = "wasm")))]
pub(super) const LIVE: &str = "LIVE";
pub(super) const STOPPED: &str = "STOPPED";

pub(super) fn of(stack: &Record) -> Option<usize> {
    stack
        .resources
        .iter()
        .position(|r| r.kind == instance::KIND)
}

/// Whether this simulator can create the instance of a new stack.
pub(super) fn admit(machines: Option<&dyn Machines>, stack: &mut Record) -> Result<()> {
    let Some(i) = of(stack) else { return Ok(()) };
    if stack.resources[i + 1..]
        .iter()
        .any(|r| r.kind == instance::KIND)
    {
        return Err(internal());
    }
    let Some(machines) = machines else {
        return Err(Error(
            "NotImplemented",
            "A qualified local instance runtime is not configured.".into(),
        ));
    };
    machines
        .check(&Requested::new(stack, &stack.resources[i]))
        .map_err(Error::validation)?;
    stack.status = "CREATE_IN_PROGRESS".into();
    Ok(())
}

/// Where a virtual machine leaves its records.
pub(crate) const RECORDS: [&str; 5] = [
    "aws_ec2_vm_nic_launches",
    "aws_ec2_guest_attachments",
    "aws_ec2_guest_leases",
    "aws_ec2_vm_backend_intents",
    "aws_ec2_instance_runtime",
];

/// Removes the records of a stopped machine together with its stack.
pub(super) fn retire(tx: &Transaction<'_>, stack: &Record, r: &Resource) -> Result<()> {
    if !matches!(r.launch.as_str(), "" | STOPPED) {
        return Err(internal());
    }
    let runtime = "aws_ec2_instance_runtime";
    if tx.table_exists(None, runtime)?
        && tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_ec2_instance_runtime WHERE region=? AND instance=? AND stack_id<>?)",
            params![stack.region, r.physical_id, stack.id],
            |row| row.get(0),
        )?
    {
        return Err(internal());
    }
    for table in ["aws_ssm_inventory"].iter().chain(&RECORDS) {
        if tx.table_exists(None, *table)? {
            tx.execute(
                &format!("DELETE FROM {table} WHERE region=? AND instance=?"),
                params![stack.region, r.physical_id],
            )?;
        }
    }
    Ok(())
}
