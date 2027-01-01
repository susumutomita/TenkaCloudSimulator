//! Auto Scaling group document transitions, applied after catalog shape
//! checks. Callers supply the authorized identity and simulator clock, check
//! launch references inside the transaction, then commit with generation CAS.
pub mod list;
pub mod policy;
use regex::Regex;
use serde_json::{Value, json};
use std::{collections::BTreeSet, sync::LazyLock};

#[derive(Debug, PartialEq)]
pub enum Error {
    Validation(String),
    LimitExceeded,
    AlreadyExists(String),
    GroupLimit(&'static str),
    PolicyLimit(&'static str),
    Cooling { group: String, until_ms: i64 },
    Corrupt,
    Storage,
    Conflict,
    Denied,
    InvalidNextToken,
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::Storage
    }
}
type Result<T> = std::result::Result<T, Error>;
fn invalid(s: impl Into<String>) -> Error {
    Error::Validation(s.into())
}
const FIELDS: &[&str] = &[
    "LaunchConfigurationName",
    "MinSize",
    "MaxSize",
    "DesiredCapacity",
    "DefaultCooldown",
    "AvailabilityZones",
    "HealthCheckType",
    "HealthCheckGracePeriod",
    "PlacementGroup",
    "VPCZoneIdentifier",
    "TerminationPolicies",
    "NewInstancesProtectedFromScaleIn",
    "CapacityRebalance",
    "MaxInstanceLifetime",
    "Context",
    "DesiredCapacityType",
    "DefaultInstanceWarmup",
];
const POLICIES: &[&str] = &[
    "Default",
    "AllocationStrategy",
    "ClosestToNextInstanceHour",
    "NewestInstance",
    "OldestInstance",
    "OldestLaunchConfiguration",
    "OldestLaunchTemplate",
];
static ALIAS: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^arn:aws:lambda:[a-z0-9-]+:[0-9]{12}:function:[A-Za-z0-9_-]+:[A-Za-z0-9_$-]+$")
        .unwrap()
});

fn number(v: &Value, key: &str) -> Result<i64> {
    v[key].as_i64().ok_or(Error::Corrupt)
}
fn sizes(low: i64, high: i64, desired: i64) -> Result<()> {
    if low > high {
        return Err(invalid("MinSize must be less than or equal to MaxSize."));
    }
    if !(low..=high).contains(&desired) {
        return Err(invalid(
            "DesiredCapacity must be greater than or equal to MinSize and less than or equal to MaxSize.",
        ));
    }
    Ok(())
}

fn check_range(key: &str, n: i64, min: i64) -> Result<()> {
    if !(min..=i64::from(i32::MAX)).contains(&n) {
        return Err(invalid(format!("{key} must be from {min} to 2147483647.")));
    }
    Ok(())
}
fn settings(v: &Value, create: bool) -> Result<()> {
    let operation = if create {
        "CreateAutoScalingGroup"
    } else {
        "UpdateAutoScalingGroup"
    };
    let fields = v
        .as_object()
        .ok_or_else(|| invalid("Expected group settings."))?;
    // Report the first unsupported member in the same order as the Go
    // service, independent of the JSON object's key ordering.
    let unsupported = [
        "LaunchTemplate",
        "MixedInstancesPolicy",
        "InstanceId",
        "LoadBalancerNames",
        "TargetGroupARNs",
        "TrafficSources",
        "LifecycleHookSpecificationList",
        "ServiceLinkedRoleARN",
        "InstanceMaintenancePolicy",
        "AvailabilityZoneDistribution",
        "AvailabilityZoneImpairmentPolicy",
        "SkipZonalShiftValidation",
        "CapacityReservationSpecification",
        "InstanceLifecyclePolicy",
    ];
    if let Some(key) = unsupported.iter().find(|key| fields.contains_key(**key)) {
        return Err(invalid(format!(
            "{key} is not supported by {operation} in the simulator."
        )));
    }
    for key in fields.keys() {
        if key != "AutoScalingGroupName"
            && !(create && key == "Tags")
            && !FIELDS.contains(&key.as_str())
        {
            return Err(invalid(format!(
                "{key} is not supported by {operation} in the simulator."
            )));
        }
    }
    if create {
        let name = v["AutoScalingGroupName"].as_str().unwrap_or_default();
        if name.is_empty() || !name.bytes().all(|b| b.is_ascii_graphic() && b != b':') {
            return Err(invalid(
                "AutoScalingGroupName can contain only ASCII characters 33 to 126 and no colon.",
            ));
        }
        if v.get("LaunchConfigurationName").is_none() {
            return Err(invalid(
                "LaunchConfigurationName is required: the simulator has no launch template or instance to take the configuration from.",
            ));
        }
    }
    for key in [
        "MinSize",
        "MaxSize",
        "DesiredCapacity",
        "DefaultCooldown",
        "HealthCheckGracePeriod",
        "DefaultInstanceWarmup",
    ] {
        if let Some(value) = v.get(key) {
            check_range(
                key,
                value
                    .as_i64()
                    .ok_or_else(|| invalid(format!("{key} must be an integer.")))?,
                if key == "DefaultInstanceWarmup" {
                    -1
                } else {
                    0
                },
            )?;
        }
    }
    if let Some(n) = v["MaxInstanceLifetime"].as_i64()
        && n != 0
        && !(86400..=i64::from(i32::MAX)).contains(&n)
    {
        return Err(invalid(
            "MaxInstanceLifetime must be 0 or at least 86400 seconds.",
        ));
    }
    if let Some(text) = v["HealthCheckType"].as_str()
        && !text
            .split(',')
            .all(|t| matches!(t, "EC2" | "EBS" | "ELB" | "VPC_LATTICE"))
    {
        return Err(invalid(
            "HealthCheckType is a comma-separated list of EC2, EBS, ELB, VPC_LATTICE.",
        ));
    }
    if let Some(kind) = v["DesiredCapacityType"].as_str()
        && !matches!(kind, "units" | "vcpu" | "memory-mib")
    {
        return Err(invalid(
            "DesiredCapacityType must be one of units, vcpu, memory-mib.",
        ));
    }
    if let Some(list) = v["TerminationPolicies"].as_array() {
        for value in list {
            let name = value.as_str().unwrap_or_default();
            if !POLICIES.contains(&name) && !ALIAS.is_match(name) {
                return Err(invalid(format!(
                    "TerminationPolicies accepts {} or the ARN of a Lambda function alias.",
                    POLICIES.join(", ")
                )));
            }
        }
    }
    Ok(())
}

fn apply(doc: &mut Value, input: &Value) {
    for &key in FIELDS {
        if let Some(v) = input.get(key) {
            doc[key] = v.clone();
        }
    }
    if doc["DefaultInstanceWarmup"] == -1 {
        doc.as_object_mut().unwrap().remove("DefaultInstanceWarmup");
    }
}
fn tags(name: &str, input: &Value) -> Result<Value> {
    let mut seen = BTreeSet::new();
    let mut out = Vec::new();
    let list = input["Tags"].as_array().map_or(&[][..], Vec::as_slice);
    if list.len() > 50 {
        return Err(Error::LimitExceeded);
    }
    for tag in list {
        let key = tag["Key"].as_str().unwrap_or_default();
        let value = tag["Value"].as_str().unwrap_or_default();
        if [key, value]
            .iter()
            .any(|s| s.get(..4).is_some_and(|p| p.eq_ignore_ascii_case("aws:")))
        {
            return Err(invalid(
                "Tag keys and values must not use the reserved aws: prefix.",
            ));
        }
        if !seen.insert(key) {
            return Err(invalid(format!("Tag key {key} is given more than once.")));
        }
        if tag.get("ResourceId").is_some_and(|v| v != name) {
            return Err(invalid(
                "Tag ResourceId must be the name of the Auto Scaling group.",
            ));
        }
        if tag
            .get("ResourceType")
            .is_some_and(|v| v != "auto-scaling-group")
        {
            return Err(invalid("Tag ResourceType must be auto-scaling-group."));
        }
        let mut described =
            json!({"ResourceId":name,"ResourceType":"auto-scaling-group","Key":key,"Value":value});
        if let Some(v) = tag.get("PropagateAtLaunch") {
            described["PropagateAtLaunch"] = v.clone();
        }
        out.push(described);
    }
    Ok(Value::Array(out))
}

pub fn create(input: &Value, arn: &str, created: &str) -> Result<Value> {
    settings(input, true)?;
    let name = input["AutoScalingGroupName"]
        .as_str()
        .ok_or(Error::Corrupt)?;
    let low = number(input, "MinSize")?;
    sizes(
        low,
        number(input, "MaxSize")?,
        input["DesiredCapacity"].as_i64().unwrap_or(low),
    )?;
    let mut doc = json!({
        "AutoScalingGroupName":name,"AutoScalingGroupARN":arn,"CreatedTime":created,
        "DesiredCapacity":low,"DefaultCooldown":300,"AvailabilityZones":[],"HealthCheckType":"EC2",
        "HealthCheckGracePeriod":0,"TerminationPolicies":["Default"],"NewInstancesProtectedFromScaleIn":false,
        "CooldownUntil":0,"Tags":tags(name,input)?
    });
    apply(&mut doc, input);
    Ok(doc)
}

/// Refuse settings of a change before anyone is asked about them.
pub fn check_update(input: &Value) -> Result<()> {
    settings(input, false)
}

/// Refuse a capacity before anyone is asked about it.
pub fn check_desired(capacity: i64) -> Result<()> {
    check_range("DesiredCapacity", capacity, 0)
}

struct State {
    low: i64,
    high: i64,
    desired: i64,
    until: i64,
}
fn state(doc: &Value) -> Result<State> {
    let low = number(doc, "MinSize")?;
    let high = number(doc, "MaxSize")?;
    let desired = number(doc, "DesiredCapacity")?;
    let until = number(doc, "CooldownUntil")?;
    if low < 0
        || high > i64::from(i32::MAX)
        || !(low..=high).contains(&desired)
        || until < 0
        || number(doc, "DefaultCooldown")? < 0
    {
        return Err(Error::Corrupt);
    }
    Ok(State {
        low,
        high,
        desired,
        until,
    })
}
fn change(doc: &mut Value, old: &State, desired: i64, now_ms: i64) -> Result<()> {
    doc["DesiredCapacity"] = desired.into();
    if desired != old.desired {
        let duration = number(doc, "DefaultCooldown")?
            .checked_mul(1000)
            .ok_or(Error::Corrupt)?;
        doc["CooldownUntil"] = now_ms.checked_add(duration).ok_or(Error::Corrupt)?.into();
    }
    Ok(())
}

pub fn update(current: &Value, input: &Value, now_ms: i64) -> Result<Value> {
    settings(input, false)?;
    let old = state(current)?;
    let low = input["MinSize"].as_i64().unwrap_or(old.low);
    let high = input["MaxSize"].as_i64().unwrap_or(old.high);
    let desired = input["DesiredCapacity"]
        .as_i64()
        .unwrap_or(old.desired.max(low).min(high));
    sizes(low, high, desired)?;
    let mut doc = current.clone();
    apply(&mut doc, input);
    if input["PlacementGroup"] == "" {
        doc.as_object_mut().unwrap().remove("PlacementGroup");
    }
    if input["MaxInstanceLifetime"] == 0 {
        doc.as_object_mut().unwrap().remove("MaxInstanceLifetime");
    }
    change(&mut doc, &old, desired, now_ms)?;
    Ok(doc)
}

/// None means no write, including no generation change.
pub fn set_desired(
    current: &Value,
    desired: i64,
    honor: bool,
    now_ms: i64,
) -> Result<Option<Value>> {
    check_range("DesiredCapacity", desired, 0)?;
    let old = state(current)?;
    if !(old.low..=old.high).contains(&desired) {
        return Err(invalid(format!(
            "New SetDesiredCapacity value {desired} is outside the group's MinSize {} and MaxSize {}.",
            old.low, old.high
        )));
    }
    if honor && now_ms < old.until {
        return Err(Error::Cooling {
            group: current["AutoScalingGroupName"]
                .as_str()
                .ok_or(Error::Corrupt)?
                .to_owned(),
            until_ms: old.until,
        });
    }
    if desired == old.desired {
        return Ok(None);
    }
    let mut doc = current.clone();
    change(&mut doc, &old, desired, now_ms)?;
    Ok(Some(doc))
}

pub fn describe(current: &Value, instances: bool) -> Result<Value> {
    state(current)?;
    let mut doc = current.clone();
    doc.as_object_mut().unwrap().remove("CooldownUntil");
    for key in [
        "LoadBalancerNames",
        "TargetGroupARNs",
        "SuspendedProcesses",
        "EnabledMetrics",
        "TrafficSources",
    ] {
        doc[key] = json!([]);
    }
    if instances {
        doc["Instances"] = json!([]);
    }
    Ok(doc)
}

/// Only the IAM-selected group can be read again during a change. Settings
/// may have changed after authorization; a replacement with the same name
/// must never inherit authorization for the original group.
pub struct AuthorizedGroup<'a> {
    pub region: &'a str,
    pub name: &'a str,
    pub seq: i64,
    pub arn: &'a str,
}

struct Current {
    id: String,
    generation: i64,
    doc: Value,
}

impl AuthorizedGroup<'_> {
    fn current(&self, tx: &rusqlite::Transaction<'_>) -> Result<Current> {
        use rusqlite::{OptionalExtension, params};
        let name = self.name;
        let row = tx
            .query_row(
                "SELECT id,generation,document,tags FROM aws_catalog_resources
         WHERE service='autoscaling' AND kind='autoScalingGroup' AND parent=''
           AND region=? AND name=? AND seq=? AND arn=?",
                params![self.region, name, self.seq, self.arn],
                |r| {
                    Ok((
                        r.get::<_, String>(0)?,
                        r.get::<_, i64>(1)?,
                        r.get::<_, String>(2)?,
                        r.get::<_, String>(3)?,
                    ))
                },
            )
            .optional()
            .map_err(|_| Error::Storage)?;
        let Some((id, generation, text, tags)) = row else {
            return Err(invalid(format!(
                "AutoScalingGroup name not found - no Auto Scaling group named {name} exists in this Region."
            )));
        };
        let doc: Value = serde_json::from_str(&text).map_err(|_| Error::Corrupt)?;
        let tags: Value = serde_json::from_str(&tags).map_err(|_| Error::Corrupt)?;
        if !doc.is_object()
            || !tags
                .as_object()
                .is_some_and(|v| v.values().all(Value::is_string))
        {
            return Err(Error::Corrupt);
        }

        Ok(Current {
            id,
            generation,
            doc,
        })
    }

    /// Run the service transition and pass the exact observed generation to
    /// the catalog writer. The writer enforces the shared metadata budget.
    pub fn change(
        &self,
        tx: &rusqlite::Transaction<'_>,
        change: Change<'_>,
        now_ms: i64,
        persist: impl FnOnce(&rusqlite::Transaction<'_>, i64, Value) -> Result<()>,
    ) -> Result<()> {
        let current = self.current(tx)?;
        state(&current.doc)?;
        let next = match change {
            Change::Settings(input) => {
                if let Some(name) = input["LaunchConfigurationName"].as_str() {
                    require_launch(tx, self.region, name)?;
                }
                update(&current.doc, input, now_ms)?
            }
            Change::Desired {
                capacity,
                honor_cooldown,
            } => {
                let Some(doc) = set_desired(&current.doc, capacity, honor_cooldown, now_ms)? else {
                    return Ok(());
                };
                doc
            }
        };
        persist(tx, current.generation, next)
    }
}

pub enum Change<'a> {
    Settings(&'a Value),
    Desired { capacity: i64, honor_cooldown: bool },
}

/// Delete only the incarnation observed by the IAM lookup. The Go operation
/// re-reads generation inside the transaction, since settings may have changed
/// after the grant. Child policies belong to this group's immutable ID.
pub fn delete_authorized(
    tx: &rusqlite::Transaction<'_>,
    region: &str,
    name: &str,
    authorized_seq: i64,
    authorized_arn: &str,
) -> Result<()> {
    use rusqlite::params;
    let Current { id, generation, .. } = AuthorizedGroup {
        region,
        name,
        seq: authorized_seq,
        arn: authorized_arn,
    }
    .current(tx)?;
    tx.execute(
        "DELETE FROM aws_catalog_resources WHERE service='autoscaling' AND region=?
          AND kind='scalingPolicy' AND parent=?",
        params![region, id],
    )
    .map_err(|_| Error::Storage)?;
    let changed = tx
        .execute(
            "DELETE FROM aws_catalog_resources WHERE service='autoscaling' AND region=?
          AND kind='autoScalingGroup' AND parent='' AND arn=? AND seq=? AND generation=?",
            params![region, authorized_arn, authorized_seq, generation],
        )
        .map_err(|_| Error::Storage)?;
    if changed != 1 {
        return Err(Error::Conflict);
    }
    Ok(())
}

/// Called after IAM, in the write transaction for a create or a change
/// of LaunchConfigurationName. It must not accept a reference in another Region.
pub fn require_launch(tx: &rusqlite::Transaction<'_>, region: &str, name: &str) -> Result<()> {
    use rusqlite::OptionalExtension;
    let record = tx
        .query_row(
            "SELECT document,tags FROM aws_catalog_resources
          WHERE service='autoscaling' AND kind='launchConfiguration'
            AND region=? AND parent='' AND name=? ORDER BY seq LIMIT 1",
            (region, name),
            |row| Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?)),
        )
        .optional()?;
    let Some((document, tags)) = record else {
        return Err(invalid(format!(
            "Launch configuration name not found - no launch configuration named {name} exists in this Region."
        )));
    };
    let document: Value = serde_json::from_str(&document).map_err(|_| Error::Corrupt)?;
    let tags: Value = serde_json::from_str(&tags).map_err(|_| Error::Corrupt)?;
    if !document.is_object()
        || !tags
            .as_object()
            .is_some_and(|t| t.values().all(Value::is_string))
    {
        return Err(Error::Corrupt);
    }
    Ok(())
}

/// Call after Query validation and the group and tag grants. The catalog
/// writer assigns the sequence and enforces its budget in this transaction.
pub fn create_authorized(
    tx: &rusqlite::Transaction<'_>,
    region: &str,
    input: &Value,
    arn: &str,
    created: &str,
    persist: impl FnOnce(&rusqlite::Transaction<'_>, Value, Value) -> Result<()>,
) -> Result<()> {
    let doc = create(input, arn, created)?;
    let name = doc["AutoScalingGroupName"].as_str().ok_or(Error::Corrupt)?;
    let launch = doc["LaunchConfigurationName"]
        .as_str()
        .ok_or(Error::Corrupt)?;
    require_launch(tx, region, launch)?;
    let (count, taken): (i64, bool) = tx.query_row(
        "SELECT count(*), count(*) FILTER (WHERE name=?1) > 0
         FROM aws_catalog_resources WHERE service='autoscaling'
         AND region=?2 AND kind='autoScalingGroup' AND parent=''",
        (name, region),
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if taken {
        return Err(Error::AlreadyExists(format!(
            "AutoScalingGroup by this name already exists - A group with the name {name} already exists."
        )));
    }
    if count >= 500 {
        return Err(Error::GroupLimit(
            "The quota of 500 Auto Scaling groups per Region is reached.",
        ));
    }
    // Describe filters use the plain tag map, while Query returns the full list.
    let mut plain = json!({});
    for tag in doc["Tags"].as_array().ok_or(Error::Corrupt)? {
        plain[tag["Key"].as_str().ok_or(Error::Corrupt)?] = tag["Value"].clone();
    }
    persist(tx, doc, plain)
}
