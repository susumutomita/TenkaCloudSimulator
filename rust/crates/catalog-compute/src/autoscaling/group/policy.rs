//! Auto Scaling policy adapters. Query shape checks precede these calls.
use super::{
    AuthorizedGroup, Error, Result, check_range, invalid, list, number, set_desired, state,
};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use tenka_sim_rules::aws::autoscaling::{self as rules, Adjustment, Step};

const TYPES: [&str; 4] = [
    "SimpleScaling",
    "StepScaling",
    "TargetTrackingScaling",
    "PredictiveScaling",
];
const STORED: [&str; 8] = [
    "AdjustmentType",
    "MinAdjustmentMagnitude",
    "ScalingAdjustment",
    "Cooldown",
    "MetricAggregationType",
    "StepAdjustments",
    "EstimatedInstanceWarmup",
    "Enabled",
];

fn text<'a>(v: &'a Value, k: &str) -> Result<&'a str> {
    v[k].as_str().ok_or(Error::Corrupt)
}
fn optional(v: &Value, k: &str) -> Result<Option<i64>> {
    v.get(k)
        .map(|_| {
            let n = number(v, k)?;
            check_range(k, n, 0)?;
            Ok(n)
        })
        .transpose()
}

enum Mode {
    Simple(i64, Option<i64>),
    Steps(Vec<Step>),
}
struct Policy {
    adjustment: Adjustment,
    minimum: i64,
    mode: Mode,
    enabled: bool,
}

fn steps(input: &Value, adjustment: Adjustment, stored: bool) -> Result<Vec<Step>> {
    let items = input["StepAdjustments"]
        .as_array()
        .map_or(&[][..], Vec::as_slice);
    if !stored && items.len() > 20 {
        return Err(Error::PolicyLimit(
            "A step scaling policy has at most 20 step adjustments.",
        ));
    }
    let mut steps = Vec::with_capacity(items.len());
    for item in items {
        let bound = |key: &str| match &item[key] {
            Value::Null => Ok(None),
            v => v.as_f64().map(Some).ok_or(Error::Corrupt),
        };
        steps.push(Step {
            lower: bound("MetricIntervalLowerBound")?,
            upper: bound("MetricIntervalUpperBound")?,
            delta: number(item, "ScalingAdjustment")?,
        });
    }
    rules::validate_steps(&mut steps, adjustment).map_err(invalid)?;
    Ok(steps)
}

fn parse(input: &Value, stored: bool) -> Result<Policy> {
    let kind = input["PolicyType"].as_str().unwrap_or("SimpleScaling");
    if !TYPES.contains(&kind) {
        return Err(invalid(format!(
            "PolicyType must be one of {}.",
            TYPES.join(", ")
        )));
    }
    let simple = kind == "SimpleScaling";
    if !simple && kind != "StepScaling" {
        return Err(invalid(format!(
            "{kind} policies are not supported by the simulator: it has no CloudWatch metric, alarm or forecast to scale on."
        )));
    }
    if !stored {
        for key in [
            "TargetTrackingConfiguration",
            "PredictiveScalingConfiguration",
            "MinAdjustmentStep",
        ] {
            if input.get(key).is_some() {
                return Err(invalid(format!(
                    "{key} is not supported by PutScalingPolicy in the simulator."
                )));
            }
        }
        if text(input, "PolicyName")?.starts_with("arn:") {
            return Err(invalid(
                "PolicyName must not start with arn: in the simulator, which tells policy names from policy ARNs by that prefix.",
            ));
        }
    }
    let adjustment = match input["AdjustmentType"].as_str() {
        Some("ChangeInCapacity") => Adjustment::Change,
        Some("ExactCapacity") => Adjustment::Exact,
        Some("PercentChangeInCapacity") => Adjustment::Percent,
        None => {
            return Err(invalid(
                "AdjustmentType is required if the policy type is StepScaling or SimpleScaling.",
            ));
        }
        _ => {
            return Err(invalid(
                "AdjustmentType must be one of ChangeInCapacity, ExactCapacity, PercentChangeInCapacity.",
            ));
        }
    };
    let minimum = optional(input, "MinAdjustmentMagnitude")?.unwrap_or(0);
    if !stored {
        let forbidden: &[&str] = if simple {
            &[
                "StepAdjustments",
                "MetricAggregationType",
                "EstimatedInstanceWarmup",
            ]
        } else {
            &["ScalingAdjustment", "Cooldown"]
        };
        for key in forbidden {
            if input.get(*key).is_some() {
                return Err(invalid(format!("{key} is not valid for a {kind} policy.")));
            }
        }
    }
    let mode = if simple {
        let delta = input["ScalingAdjustment"].as_i64().ok_or_else(|| {
            invalid("ScalingAdjustment is required if the policy type is SimpleScaling.")
        })?;
        let cooldown = optional(input, "Cooldown")?;
        adjustment.validate(delta).map_err(invalid)?;
        Mode::Simple(delta, cooldown)
    } else {
        if !stored {
            if input["MetricAggregationType"]
                .as_str()
                .is_some_and(|s| !matches!(s, "Minimum" | "Maximum" | "Average"))
            {
                return Err(invalid(
                    "MetricAggregationType must be one of Minimum, Maximum, Average.",
                ));
            }
            optional(input, "EstimatedInstanceWarmup")?;
        }
        Mode::Steps(steps(input, adjustment, stored)?)
    };
    Ok(Policy {
        adjustment,
        minimum,
        mode,
        enabled: input["Enabled"].as_bool().unwrap_or(true),
    })
}
fn stored_policy(doc: &Value) -> Result<Policy> {
    if text(doc, "AutoScalingGroupName")?.is_empty()
        || !doc["Enabled"].is_boolean()
        || !doc["PolicyType"].is_string()
    {
        return Err(Error::Corrupt);
    }
    parse(doc, true).map_err(|_| Error::Corrupt)
}

/// Validate before the caller resolves and authorizes the owning group.
pub struct Put<'a>(&'a Value);
pub fn check_put(input: &Value) -> Result<Put<'_>> {
    parse(input, false)?;
    Ok(Put(input))
}

/// A missing generation denotes insertion. The catalog writer allocates seq,
/// enforces the shared budget and checks the observed generation on update.
pub struct Write {
    pub parent: String,
    pub id: String,
    pub arn: String,
    pub generation: Option<i64>,
    pub document: Value,
}
impl Put<'_> {
    pub fn apply(
        self,
        tx: &Transaction<'_>,
        group: &AuthorizedGroup<'_>,
        account: &str,
        new_id: impl FnOnce() -> String,
        persist: impl FnOnce(&Transaction<'_>, Write) -> Result<()>,
    ) -> Result<Value> {
        let input = self.0;
        let name = text(input, "PolicyName")?;
        if text(input, "AutoScalingGroupName")? != group.name {
            return Err(Error::Denied);
        }
        let current = group.current(tx)?;
        state(&current.doc)?;
        let parent = current.id;
        let existing=tx.query_row("SELECT id,arn,generation FROM aws_catalog_resources WHERE service='autoscaling' AND region=? AND kind='scalingPolicy' AND parent=? AND name=?",params![group.region,parent,name],|r|Ok((r.get::<_,String>(0)?,r.get::<_,String>(1)?,r.get::<_,i64>(2)?))).optional()?;
        let (id, arn, generation) = if let Some((id, arn, g)) = existing {
            (id, arn, Some(g))
        } else {
            let count:i64=tx.query_row("SELECT count(*) FROM aws_catalog_resources WHERE service='autoscaling' AND region=? AND kind='scalingPolicy' AND parent=?",params![group.region,parent],|r|r.get(0))?;
            if count >= 50 {
                return Err(Error::PolicyLimit(
                    "An Auto Scaling group has at most 50 scaling policies.",
                ));
            }
            let id = new_id();
            let arn = format!(
                "arn:aws:autoscaling:{}:{account}:scalingPolicy:{id}:autoScalingGroupName/{}:policyName/{name}",
                group.region, group.name
            );
            (id, arn, None)
        };
        let kind = input["PolicyType"].as_str().unwrap_or("SimpleScaling");
        let mut document = json!({"AutoScalingGroupName":group.name,"PolicyName":name,"PolicyType":kind,"Enabled":true,"PolicyARN":arn});
        if kind == "StepScaling" {
            document["MetricAggregationType"] = "Average".into();
        }
        for key in STORED {
            if let Some(v) = input.get(key) {
                document[key] = v.clone();
            }
        }
        let output = json!({"PolicyARN":arn,"Alarms":[]});
        persist(
            tx,
            Write {
                parent,
                id,
                arn,
                generation,
                document,
            },
        )?;
        Ok(output)
    }
}

pub fn describe(
    db: &Connection,
    region: &str,
    input: &Value,
    authorize: impl FnOnce(&str, &str) -> bool,
) -> Result<Value> {
    let limit = input
        .get("MaxRecords")
        .map_or(Some(50), Value::as_u64)
        .filter(|n| (1..=100).contains(n))
        .ok_or_else(|| invalid("MaxRecords must be from 1 to 100."))? as usize;
    let names = input["PolicyNames"]
        .as_array()
        .map_or(&[][..], Vec::as_slice);
    if names.len() > 50 {
        return Err(invalid("At most 50 policy names may be specified."));
    }
    let types = input["PolicyTypes"]
        .as_array()
        .map_or(&[][..], Vec::as_slice);
    if types
        .iter()
        .any(|v| !TYPES.contains(&v.as_str().unwrap_or_default()))
    {
        return Err(invalid(format!(
            "PolicyTypes accepts {}.",
            TYPES.join(", ")
        )));
    }
    if !authorize("autoscaling:DescribePolicies", "*") {
        return Err(Error::Denied);
    }
    let scope = list::scope("DescribePolicies", region, input)?;
    let after = list::position(input, &scope)?;
    let group = input["AutoScalingGroupName"].as_str().unwrap_or_default();
    let mut stmt=db.prepare("SELECT name,seq,document,tags FROM aws_catalog_resources WHERE service='autoscaling' AND region=? AND kind='scalingPolicy' AND (?2='' OR json_extract(document,'$.AutoScalingGroupName')=?2) ORDER BY seq")?;
    let mut rows = stmt.query(params![region, group])?;
    let mut page = Vec::new();
    let mut out = json!({});
    let mut last = 0;
    while let Some(row) = rows.next()? {
        let name: String = row.get(0)?;
        let seq: i64 = row.get(1)?;
        let mut doc: Value =
            serde_json::from_str(&row.get::<_, String>(2)?).map_err(|_| Error::Corrupt)?;
        let tags: Value =
            serde_json::from_str(&row.get::<_, String>(3)?).map_err(|_| Error::Corrupt)?;
        if !doc.is_object()
            || !tags
                .as_object()
                .is_some_and(|v| v.values().all(Value::is_string))
        {
            return Err(Error::Corrupt);
        }
        if seq <= after
            || (!names.is_empty() && !names.iter().any(|n| n == &name))
            || (!types.is_empty() && !types.contains(&doc["PolicyType"]))
        {
            continue;
        }
        if page.len() == limit {
            out["NextToken"] = URL_SAFE_NO_PAD.encode(format!("{scope}:{last}")).into();
            continue;
        }
        stored_policy(&doc)?;
        doc.as_object_mut()
            .unwrap()
            .entry("Alarms")
            .or_insert(json!([]));
        page.push(doc);
        last = seq;
    }
    out["ScalingPolicies"] = Value::Array(page);
    Ok(out)
}

fn missing(identifier: &str) -> Error {
    invalid(format!(
        "No scaling policy {identifier} exists for this request in this Region."
    ))
}

struct Target {
    identifier: String,
    region: String,
    arn: String,
    seq: i64,
    group_name: String,
    group_arn: String,
    group_seq: i64,
}

fn resolve(
    db: &Connection,
    region: &str,
    account: &str,
    input: &Value,
    mut authorize: impl FnMut(&str) -> bool,
) -> Result<Target> {
    let identifier = text(input, "PolicyName")?;
    let group = input["AutoScalingGroupName"].as_str();
    let mut stmt=db.prepare("SELECT p.arn,p.seq,g.name,g.arn,g.seq
      FROM aws_catalog_resources p LEFT JOIN aws_catalog_resources g ON
      g.service=p.service AND g.region=p.region AND g.kind='autoScalingGroup' AND g.parent='' AND g.id=p.parent
      WHERE p.service='autoscaling' AND p.kind='scalingPolicy' AND p.region=?1
      AND (?2='' OR json_extract(p.document,'$.AutoScalingGroupName')=?2)
      AND (CASE WHEN ?3 THEN p.arn ELSE p.name END)=?4 ORDER BY p.seq")?;
    let mut rows = stmt.query(params![
        region,
        group.unwrap_or_default(),
        identifier.starts_with("arn:"),
        identifier
    ])?;
    let mut found = None;
    let mut multiple = false;
    while let Some(row) = rows.next()? {
        let Some(group_arn) = row.get::<_, Option<String>>(3)? else {
            found = None;
            break;
        };
        if !authorize(&group_arn) {
            return Err(Error::Denied);
        }
        multiple |= found.is_some();
        found = Some(Target {
            region: region.into(),
            identifier: identifier.into(),
            arn: row.get(0)?,
            seq: row.get(1)?,
            group_name: row.get(2)?,
            group_arn,
            group_seq: row.get(4)?,
        });
    }
    let Some(target) = found else {
        let wildcard = format!(
            "arn:aws:autoscaling:{region}:{account}:autoScalingGroup:*:autoScalingGroupName/{}",
            group.unwrap_or("*")
        );
        if !authorize(&wildcard) {
            return Err(Error::Denied);
        }
        return Err(missing(identifier));
    };
    if multiple {
        return Err(invalid(format!(
            "Several Auto Scaling groups have a policy named {identifier}: specify AutoScalingGroupName or the policy ARN."
        )));
    }
    Ok(target)
}

pub struct Delete(Target);
pub fn authorize_delete(
    db: &Connection,
    region: &str,
    account: &str,
    input: &Value,
    authorize: impl FnMut(&str) -> bool,
) -> Result<Delete> {
    resolve(db, region, account, input, authorize).map(Delete)
}
impl Delete {
    pub fn apply(self, tx: &Transaction<'_>) -> Result<()> {
        let t = self.0;
        if tx.execute("DELETE FROM aws_catalog_resources WHERE service='autoscaling' AND region=? AND kind='scalingPolicy' AND arn=? AND seq=?",params![t.region,t.arn,t.seq])?!=1{return Err(missing(&t.identifier));}
        Ok(())
    }
}

pub struct Execute<'a>(Target, &'a Value);
pub fn authorize_execute<'a>(
    db: &Connection,
    region: &str,
    account: &str,
    input: &'a Value,
    authorize: impl FnMut(&str) -> bool,
) -> Result<Execute<'a>> {
    Ok(Execute(
        resolve(db, region, account, input, authorize)?,
        input,
    ))
}
impl Execute<'_> {
    pub fn apply(
        self,
        tx: &Transaction<'_>,
        now_ms: i64,
        persist: impl FnOnce(&Transaction<'_>, &str, i64, Value) -> Result<()>,
    ) -> Result<()> {
        let Self(t, input) = self;
        let (name,raw)=tx.query_row("SELECT name,document FROM aws_catalog_resources WHERE service='autoscaling' AND region=? AND kind='scalingPolicy' AND arn=? AND seq=?",params![t.region,t.arn,t.seq],|r|Ok((r.get::<_,String>(0)?,r.get::<_,String>(1)?))).optional()?.ok_or_else(||missing(&t.identifier))?;
        let owner = AuthorizedGroup {
            region: &t.region,
            name: &t.group_name,
            seq: t.group_seq,
            arn: &t.group_arn,
        };
        let current = owner.current(tx)?;
        let old = state(&current.doc)?;
        let p = stored_policy(&serde_json::from_str(&raw).map_err(|_| Error::Corrupt)?)?;
        if !p.enabled {
            return Err(invalid(format!(
                "Scaling policy {name} is disabled and does not change the capacity of the group."
            )));
        }
        let metric = input["MetricValue"].as_f64();
        let threshold = input["BreachThreshold"].as_f64();
        let honor = input["HonorCooldown"].as_bool();
        let (delta, cooldown) = match p.mode {
            Mode::Simple(n, cooldown) => {
                if metric.is_some() || threshold.is_some() {
                    return Err(invalid(
                        "MetricValue and BreachThreshold are supported only if the policy type is StepScaling.",
                    ));
                }
                (n, cooldown)
            }
            Mode::Steps(steps) => {
                if honor.is_some() {
                    return Err(invalid(
                        "HonorCooldown is valid only if the policy type is SimpleScaling.",
                    ));
                }
                let (Some(metric), Some(threshold)) = (metric, threshold) else {
                    return Err(invalid(
                        "MetricValue and BreachThreshold are required if the policy type is StepScaling.",
                    ));
                };
                let n=rules::select(&steps,metric-threshold).ok_or_else(||invalid(format!("The metric value does not correspond to a step adjustment of policy {name}.")))?;
                (n, None)
            }
        };
        let target = p
            .adjustment
            .target(old.desired, delta, p.minimum)
            .clamp(old.low, old.high);
        if let Some(mut doc) = set_desired(&current.doc, target, honor.unwrap_or(false), now_ms)? {
            if let Some(seconds) = cooldown {
                doc["CooldownUntil"] = now_ms
                    .checked_add(seconds * 1000)
                    .ok_or(Error::Corrupt)?
                    .into();
            }
            persist(tx, &t.group_arn, current.generation, doc)?;
        }
        Ok(())
    }
}
