//! CloudHSM rules after AWS shape validation. The caller supplies a single
//! region in catalog sequence order, then commits all changes atomically.
pub mod backups;
mod serve;
pub(crate) use serve::HOOKS;

use std::collections::BTreeMap;
use std::time::Duration;

#[derive(Debug, PartialEq)]
pub enum Invalid {
    MissingPolicy,
    Retention,
    Hardware,
    Mode,
    DualStack,
    Filter(String),
}
pub fn retention(policy: Option<(&str, &str)>) -> Result<u16, Invalid> {
    let (kind, value) = policy.ok_or(Invalid::MissingPolicy)?;
    value
        .parse::<u16>()
        .ok()
        .filter(|n| kind == "DAYS" && (7..=379).contains(n))
        .ok_or(Invalid::Retention)
}
pub fn cluster(
    hardware: &str,
    mode: Option<&str>,
    network: Option<&str>,
    policy: Option<(&str, &str)>,
) -> Result<(), Invalid> {
    if hardware != "hsm2m.medium" {
        return Err(Invalid::Hardware);
    }
    if !matches!(mode, Some("FIPS" | "NON_FIPS")) {
        return Err(Invalid::Mode);
    }
    if network == Some("DUALSTACK") {
        return Err(Invalid::DualStack);
    }
    if policy.is_some() {
        retention(policy)?;
    }
    Ok(())
}
#[derive(Clone, Copy)]
pub enum Resource {
    Cluster,
    Backup,
}
pub struct Filters<'a>(Vec<(&'static str, &'a [String])>);
impl<'a> Filters<'a> {
    pub fn parse(
        resource: Resource,
        input: &'a BTreeMap<String, Vec<String>>,
    ) -> Result<Self, Invalid> {
        let mut terms = Vec::new();
        for (name, values) in input {
            let key = match (resource, name.as_str()) {
                (_, "clusterIds") => "ClusterId",
                (Resource::Cluster, "vpcIds") => "VpcId",
                (Resource::Cluster, "states") => "State",
                (Resource::Backup, "backupIds") => "BackupId",
                (Resource::Backup, "sourceBackupIds") => "SourceBackup",
                (Resource::Backup, "states") => "BackupState",
                (Resource::Backup, "neverExpires") => "NeverExpires",
                _ => return Err(Invalid::Filter(name.clone())),
            };
            terms.push((key, values.as_slice()));
        }
        Ok(Self(terms))
    }
    pub fn matches<'b>(&self, field: impl Fn(&str) -> Option<&'b str>) -> bool {
        self.0.iter().all(|(key, values)| {
            field(key).is_some_and(|value| values.iter().any(|v| v.eq_ignore_ascii_case(value)))
        })
    }
}
pub struct Backup<'a> {
    pub id: &'a str,
    pub cluster: &'a str,
    pub ready: bool,
    pub copy: bool,
    pub never_expires: bool,
    pub created: Option<Duration>,
    pub delete_at: Option<Duration>,
}
#[derive(Debug, PartialEq)]
pub enum Change<'a> {
    Purge(&'a str),
    Retire { id: &'a str, delete_at: Duration },
}
const DAY: u64 = 86400;
/// Times are elapsed since the Unix epoch. Copies neither protect nor
/// displace the newest native READY backup of a cluster.
pub fn age<'a>(
    now: Duration,
    policies: &BTreeMap<&str, u16>,
    backups: &[Backup<'a>],
) -> Vec<Change<'a>> {
    let mut newest = BTreeMap::new();
    for entry in backups.iter().filter(|b| b.ready && !b.copy) {
        newest.insert(entry.cluster, entry.id);
    }
    let mut changes = Vec::new();
    for b in backups {
        if b.delete_at.is_some_and(|at| at <= now) {
            changes.push(Change::Purge(b.id));
            continue;
        }
        if !b.ready || b.copy || b.never_expires || newest.get(b.cluster) == Some(&b.id) {
            continue;
        }
        let Some(&days) = policies.get(b.cluster) else {
            continue;
        };
        if days > 0
            && b.created
                .and_then(|t| t.checked_add(Duration::from_secs(u64::from(days) * DAY)))
                .is_some_and(|expiry| expiry <= now)
        {
            changes.push(Change::Retire {
                id: b.id,
                delete_at: now.saturating_add(Duration::from_secs(7 * DAY)),
            });
        }
    }
    changes
}

/// One regional subnet per zone, all in the same VPC.
#[derive(Default)]
pub struct Placement {
    pub vpc: String,
    pub zones: BTreeMap<String, String>,
}
impl Placement {
    pub fn add(&mut self, id: &str, vpc: &str, zone: &str) -> bool {
        if vpc.is_empty()
            || zone.is_empty()
            || self.zones.len() >= 10
            || (!self.vpc.is_empty() && self.vpc != vpc)
            || self.zones.contains_key(zone)
        {
            return false;
        }
        self.vpc = vpc.into();
        self.zones.insert(zone.into(), id.into());
        true
    }
}
