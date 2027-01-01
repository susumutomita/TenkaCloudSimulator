//! Interrupted stack launch after acquisition and before NIC reservation.
//! An existing NIC always needs the ordinary reservation/attachment checks.
//! No host lookup, lease transition, or launch is allowed during retirement.
use super::{Compiled, LEASE};
use crate::{
    lease::Intent,
    vm::{prepare::Record, recover::valid_receipt},
};
use anyhow::{Result, ensure};
use serde::Deserialize;

#[cfg(test)]
mod tests;

/// Only a successful schema lookup can establish TableAbsent. A failed query
/// must propagate an error, never RowAbsent. An attachment table is required.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Reservation {
    TableAbsent,
    RowAbsent,
    Present,
}

/// Read by the trusted adapter under the stack deletion transaction. The
/// adapter must use the ordinary canonical lease read (including validation
/// of profile generation, account, key and lease column) and inventory proof.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Snapshot {
    pub stack_status: String,
    pub claimed_stack: String,
    pub runtime_state: String,
    pub plan: String,
    pub prepared: String,
    pub backend_intent: String,
    pub owner_account: String,
    pub owner_region: String,
    pub owner_instance: String,
    pub owner_deployment: String,
    pub owner_profile: String,
    pub lease_state: String,
    pub lease_intent: Intent,
    pub reservation: Reservation,
    pub attached: bool,
}

/// Fixed key for the stack claim, runtime and VM journal lookups.
pub struct Key<'a> {
    pub region: &'a str,
    pub stack: &'a str,
    pub instance: &'a str,
}

/// Both calls must use the same transaction. A failed call aborts deletion.
/// Read the ec2-instance:<region> claim for AWS::EC2::Instance and the
/// account 000000000000 rows. Keep the lease until inventory is verified.
/// Compare the full snapshot, delete only this launch's three journal rows,
/// and check affected rows and absence before returning success.
pub trait RetirementTransaction {
    fn read(&self, key: &Key<'_>) -> Result<Snapshot>;
    fn retire_exact(&mut self, key: &Key<'_>, expected: &Snapshot) -> Result<()>;
}

// Historical plans can predate MetadataHops. Do not re-plan against current
// aliases or require a currently installed bundle for an exited process.
#[derive(Deserialize)]
struct Identity {
    #[serde(rename = "StackID")]
    stack: String,
    #[serde(rename = "Region")]
    region: String,
    #[serde(rename = "LogicalID")]
    logical: String,
    #[serde(rename = "InstanceID")]
    instance: String,
    #[serde(rename = "ProfileName")]
    profile: String,
}

pub(super) fn stopped(record: &Record) -> String {
    format!("stopped:{}", record.uuid)
}

impl Compiled {
    /// This special case does not replace DeleteStack authorization or the
    /// inventory proof. Recheck TerminateInstances before reading the journal.
    pub fn retire_before_nic(
        &self,
        region: &str,
        physical_id: &str,
        tx: &mut impl RetirementTransaction,
        authorize: impl FnMut(&str, &str) -> Result<()>,
    ) -> Result<()> {
        ensure!(
            !region.is_empty()
                && !self.stack.is_empty()
                && !self.logical.is_empty()
                && self.id == physical_id,
            LEASE
        );
        self.authorize(region, true, &[], authorize)?;
        let key = Key {
            region,
            stack: &self.stack,
            instance: physical_id,
        };
        let s = tx.read(&key)?;
        ensure!(
            s.stack_status == "CREATE_FAILED"
                && s.claimed_stack == self.stack
                && s.reservation != Reservation::Present
                && !s.attached,
            LEASE
        );
        let plan: Identity = serde_json::from_str(&s.plan)?;
        ensure!(
            plan.stack == self.stack
                && plan.region == region
                && plan.logical == self.logical
                && plan.instance == physical_id
                && self.properties["IamInstanceProfile"].as_str() == Some(plan.profile.as_str()),
            LEASE
        );
        ensure!(
            s.owner_account == "000000000000"
                && s.owner_region == region
                && s.owner_instance == physical_id
                && s.owner_deployment == self.stack
                && s.owner_profile == plan.profile
                && s.lease_state == "held",
            LEASE
        );
        let prepared: Record = serde_json::from_str(&s.prepared)?;
        ensure!(
            valid_receipt(&prepared)
                && serde_json::to_string(&prepared)? == s.prepared
                && serde_json::to_string(&prepared.intent)? == s.backend_intent
                && s.runtime_state == stopped(&prepared),
            LEASE
        );
        let mut held = prepared.intent;
        held.lease = prepared.lease;
        ensure!(s.lease_intent == held, LEASE);
        tx.retire_exact(&key, &s)
    }
}
