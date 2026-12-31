//! Local recorder and channel metadata. No role assumption or bucket delivery.
use super::{Context, Fault, Result, capture, rules};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeSet;

const ALL: &str = "ALL_SUPPORTED_RESOURCE_TYPES";
const INCLUDE: &str = "INCLUSION_BY_RESOURCE_TYPES";
const EXCLUDE: &str = "EXCLUSION_BY_RESOURCE_TYPES";

fn types(v: &Value) -> Result<Vec<&str>> {
    let mut seen = BTreeSet::new();
    v.as_array()
        .into_iter()
        .flatten()
        .map(|t| {
            let name = t.as_str().ok_or(Fault::Invalid)?;
            if !seen.insert(name) {
                return Err(Fault::InvalidRecordingGroup);
            }
            Ok(name)
        })
        .collect()
}
fn group(g: &Value) -> Result<Value> {
    let all = g["allSupported"].as_bool().unwrap_or(g.is_null());
    let global = g["includeGlobalResourceTypes"].as_bool().unwrap_or(false);
    let included = types(&g["resourceTypes"])?;
    let excluded = types(&g["exclusionByResourceTypes"]["resourceTypes"])?;
    let strategy = match g["recordingStrategy"]["useOnly"].as_str().unwrap_or("") {
        "" if all => ALL,
        "" => INCLUDE,
        s => s,
    };
    let valid = match strategy {
        ALL => all && included.is_empty() && excluded.is_empty(),
        INCLUDE => !all && !global && !included.is_empty() && excluded.is_empty(),
        EXCLUDE => !all && !global && included.is_empty() && !excluded.is_empty(),
        _ => false,
    };
    if !valid {
        return Err(Fault::InvalidRecordingGroup);
    }
    let mut result = json!({"allSupported":all,"includeGlobalResourceTypes":global,"resourceTypes":included,"recordingStrategy":{"useOnly":strategy}});
    if strategy == EXCLUDE {
        result["exclusionByResourceTypes"] = json!({"resourceTypes":excluded})
    }
    Ok(result)
}
fn mode(m: &Value) -> Result<Value> {
    let mut result = json!({"recordingFrequency":"CONTINUOUS"});
    if !m.is_null() && m["recordingFrequency"] != "CONTINUOUS" {
        return Err(Fault::Unsupported);
    }
    if let Some(overrides) = m["recordingModeOverrides"].as_array() {
        if overrides
            .iter()
            .any(|o| o["recordingFrequency"] != "CONTINUOUS")
        {
            return Err(Fault::Unsupported);
        }
        result["recordingModeOverrides"] = json!(overrides);
    }
    Ok(result)
}
struct Recorder {
    name: String,
    arn: String,
    document: String,
}
fn recorder(tx: &Transaction<'_>, region: &str) -> Result<Option<Recorder>> {
    Ok(tx.query_row("SELECT name,arn,document FROM aws_catalog_resources
 WHERE service='config' AND region=? AND kind='configurationRecorder' AND parent='' ORDER BY seq LIMIT 1",[region],
 |r|Ok(Recorder{name:r.get(0)?,arn:r.get(1)?,document:r.get(2)?})).optional()?)
}
fn sync(tx: &Transaction<'_>, ctx: &Context<'_>) -> Result<()> {
    capture(tx, ctx)?;
    rules::evaluate(tx, ctx)
}
fn authorize(allow: &impl Fn(&str, &str) -> bool, action: &str, resource: &str) -> Result<()> {
    if !allow(action, resource) {
        return Err(Fault::Denied);
    }
    Ok(())
}
fn put(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    prefix: &str,
    input: &Value,
    allow: &impl Fn(&str, &str) -> bool,
    new_id: impl FnOnce() -> String,
) -> Result<Value> {
    let v = &input["ConfigurationRecorder"];
    let name = v["name"].as_str().unwrap_or("default");
    if name.starts_with("AWSConfigurationRecorderFor") {
        return Err(Fault::InvalidRecorderName);
    }
    if v.get("servicePrincipal").is_some() {
        return Err(Fault::UnmodifiableEntity);
    }
    let role = v["roleARN"]
        .as_str()
        .filter(|s| !s.is_empty())
        .ok_or(Fault::InvalidRole)?;
    let group = group(&v["recordingGroup"])?;
    let mode = mode(&v["recordingMode"])?;
    let current = recorder(tx, ctx.region)?;
    let existing = current.as_ref().filter(|r| r.name == name);
    let id = existing.is_none().then(new_id);
    let arn = match existing {
        Some(r) => r.arn.clone(),
        None => {
            let suffix = id.as_deref().ok_or(Fault::Storage)?;
            if suffix.len() != 16 || !suffix.bytes().all(|b| b.is_ascii_alphanumeric()) {
                return Err(Fault::Storage);
            }
            format!("{prefix}{name}/{suffix}")
        }
    };
    authorize(allow, "config:PutConfigurationRecorder", &arn)?;
    authorize(allow, "iam:PassRole", role)?;
    let tags = if existing.is_none() {
        rules::definitions::tags(input)?
    } else {
        Default::default()
    };
    if !tags.is_empty() {
        authorize(allow, "config:TagResource", &arn)?
    }
    if current.is_some() && existing.is_none() {
        return Err(Fault::RecorderQuota);
    }
    if v["arn"]
        .as_str()
        .is_some_and(|a| existing.is_none() || a != arn)
        || v["recordingScope"].as_str().is_some_and(|s| s != "PAID")
    {
        return Err(Fault::Invalid);
    }
    let text = rules::go_json(
        &json!({"name":name,"roleARN":role,"recordingGroup":group,"recordingMode":mode}),
    )?;
    if text.len() > 64 * 1024 {
        return Err(Fault::MetadataLimit);
    }
    if let Some(id) = id {
        let seq = rules::definitions::next_seq(tx)?;
        one(tx.execute("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
 VALUES('config',?,'configurationRecorder','',?,?,?,?,?,?,1)",params![ctx.region,id,name,arn,text,rules::go_json(&json!(tags))?,seq])?)?;
        one(tx.execute("INSERT INTO aws_config_recorder_status(region,recording,last_status) VALUES(?,0,'')
 ON CONFLICT(region) DO UPDATE SET recording=0,last_start_ms=NULL,last_stop_ms=NULL,last_status='',last_change_ms=NULL",[ctx.region])?)?;
    } else {
        sync(tx, ctx)?;
        one(tx.execute("UPDATE aws_catalog_resources SET document=?,generation=generation+1 WHERE service='config' AND arn=?",params![text,arn])?)?;
        sync(tx, ctx)?;
    }
    rules::definitions::check_capacity(tx)?;
    Ok(json!({}))
}
use rules::definitions::one;
fn running(tx: &Transaction<'_>, region: &str) -> Result<Option<bool>> {
    Ok(tx
        .query_row(
            "SELECT recording FROM aws_config_recorder_status WHERE region=?",
            [region],
            |r| r.get(0),
        )
        .optional()?)
}
fn channel(
    tx: &Transaction<'_>,
    region: &str,
    op: &str,
    input: &Value,
    allow: &impl Fn(&str, &str) -> bool,
) -> Result<Value> {
    let v = &input["DeliveryChannel"];
    if op == "PutDeliveryChannel"
        && v.as_object()
            .ok_or(Fault::Invalid)?
            .keys()
            .any(|k| !matches!(k.as_str(), "name" | "s3BucketName" | "s3KeyPrefix"))
    {
        return Err(Fault::Unsupported);
    }
    authorize(allow, &format!("config:{op}"), "*")?;
    let current: Option<(String, String, Option<String>)> = tx
        .query_row(
            "SELECT name,bucket,prefix FROM aws_config_delivery_channels WHERE region=?",
            [region],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )
        .optional()?;
    let stored = current.as_ref().map(|c| c.0.as_str());
    match op {
        "PutDeliveryChannel" => {
            let name = v["name"].as_str().unwrap_or("default");
            let bucket = v["s3BucketName"]
                .as_str()
                .filter(|s| !s.is_empty())
                .ok_or(Fault::NoSuchBucket)?;
            if recorder(tx, region)?.is_none() {
                return Err(Fault::NoRecorder);
            }
            if stored.is_some_and(|s| s != name) {
                return Err(Fault::ChannelQuota);
            }
            one(tx.execute("INSERT INTO aws_config_delivery_channels(region,name,bucket,prefix) VALUES(?,?,?,?)
 ON CONFLICT(region) DO UPDATE SET bucket=excluded.bucket,prefix=excluded.prefix",params![region,name,bucket,v["s3KeyPrefix"].as_str()])?)?;
        }
        "DescribeDeliveryChannels" => {
            for n in input["DeliveryChannelNames"]
                .as_array()
                .into_iter()
                .flatten()
            {
                if stored.is_none() || stored != n.as_str() {
                    return Err(Fault::NoSuchChannel);
                }
            }
            let mut channels = Vec::new();
            if let Some((name, bucket, prefix)) = current {
                let mut item = json!({"name":name,"s3BucketName":bucket});
                if let Some(p) = prefix {
                    item["s3KeyPrefix"] = json!(p)
                }
                channels.push(item);
            }
            return Ok(json!({"DeliveryChannels":channels}));
        }
        "DeleteDeliveryChannel" => {
            if stored.is_none() || stored != input["DeliveryChannelName"].as_str() {
                return Err(Fault::NoSuchChannel);
            }
            if running(tx, region)? == Some(true) {
                return Err(Fault::ChannelInUse);
            }
            one(tx.execute(
                "DELETE FROM aws_config_delivery_channels WHERE region=?",
                [region],
            )?)?;
        }
        _ => return Err(Fault::Unsupported),
    }
    Ok(json!({}))
}

fn status(tx: &Transaction<'_>, ctx: &Context<'_>, r: &Recorder) -> Result<Value> {
    sync(tx, ctx)?;
    let mut item = json!({"arn":r.arn,"name":r.name});
    tx.query_row(
        "SELECT recording,last_start_ms,last_stop_ms,last_status,last_change_ms
         FROM aws_config_recorder_status WHERE region=?",
        [ctx.region],
        |row| {
            item["recording"] = json!(row.get::<_, bool>(0)?);
            let state: String = row.get(3)?;
            if !state.is_empty() {
                item["lastStatus"] = json!(state);
            }
            for (col, key) in [
                (1, "lastStartTime"),
                (2, "lastStopTime"),
                (4, "lastStatusChangeTime"),
            ] {
                if (col != 4 || !state.is_empty())
                    && let Some(ms) = row.get::<_, Option<i64>>(col)?
                {
                    item[key] = json!(ms as f64 / 1000.0);
                }
            }
            Ok(())
        },
    )?;
    Ok(item)
}
/// Call after model validation with a trusted partition and Host generator for
/// a 16-character alphanumeric recorder ID. Roll back on every error.
pub fn execute(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    partition: &str,
    op: &str,
    input: &Value,
    allow: impl Fn(&str, &str) -> bool,
    new_id: impl FnOnce() -> String,
) -> Result<Value> {
    let prefix = format!(
        "arn:{partition}:config:{}:{}:configuration-recorder/",
        ctx.region, ctx.account
    );
    let describe = match op {
        "PutDeliveryChannel" | "DescribeDeliveryChannels" | "DeleteDeliveryChannel" => {
            return channel(tx, ctx.region, op, input, &allow);
        }
        "PutConfigurationRecorder" => return put(tx, ctx, &prefix, input, &allow, new_id),
        "DescribeConfigurationRecorders" | "DescribeConfigurationRecorderStatus" => true,
        "StartConfigurationRecorder"
        | "StopConfigurationRecorder"
        | "DeleteConfigurationRecorder" => false,
        _ => return Err(Fault::Unsupported),
    };
    let (name, arn) = if describe {
        if input.get("ServicePrincipal").is_some() {
            return Err(Fault::Unsupported);
        }
        let names = input["ConfigurationRecorderNames"]
            .as_array()
            .map_or(&[][..], Vec::as_slice);
        let arn = input["Arn"].as_str();
        if names.len() > 1 || !names.is_empty() && arn.is_some() {
            return Err(Fault::Invalid);
        }
        (names.first().and_then(Value::as_str).unwrap_or(""), arn)
    } else {
        (
            input["ConfigurationRecorderName"]
                .as_str()
                .ok_or(Fault::Invalid)?,
            None,
        )
    };
    let current = recorder(tx, ctx.region)?;
    let matched = current
        .as_ref()
        .filter(|r| name.is_empty() || r.name == name);
    let wildcard = format!("{prefix}{}/*", if name.is_empty() { "*" } else { name });
    let target = arn.unwrap_or_else(|| matched.map_or(wildcard.as_str(), |r| r.arn.as_str()));
    authorize(&allow, &format!("config:{op}"), target)?;
    if describe {
        let mut items = Vec::new();
        if let Some(r) = matched.filter(|r| arn.is_none_or(|a| a == r.arn)) {
            let item = if op == "DescribeConfigurationRecorders" {
                let doc: Value = serde_json::from_str(&r.document)?;
                json!({"name":r.name,"arn":r.arn,"roleARN":doc["roleARN"],"recordingMode":doc["recordingMode"],"recordingGroup":doc["recordingGroup"],"recordingScope":"PAID"})
            } else {
                status(tx, ctx, r)?
            };
            items.push(item)
        } else if !name.is_empty() || arn.is_some() {
            return Err(Fault::NoSuchRecorder);
        }
        return Ok(if op == "DescribeConfigurationRecorders" {
            json!({"ConfigurationRecorders":items})
        } else {
            json!({"ConfigurationRecordersStatus":items})
        });
    }
    let r = matched
        .filter(|r| r.name == name)
        .ok_or(Fault::NoSuchRecorder)?;
    let active = running(tx, ctx.region)?.ok_or(Fault::Storage)?;
    match op {
        "StartConfigurationRecorder" => {
            let available: bool = tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM aws_config_delivery_channels WHERE region=?)",
                [ctx.region],
                |r| r.get(0),
            )?;
            if !available {
                return Err(Fault::NoChannel);
            }
            if !active {
                one(tx.execute("UPDATE aws_config_recorder_status SET recording=1,last_start_ms=? WHERE region=?",params![ctx.now_ms,ctx.region])?)?
            }
            sync(tx, ctx)?;
        }
        "StopConfigurationRecorder" => {
            sync(tx, ctx)?;
            if active {
                one(tx.execute("UPDATE aws_config_recorder_status SET recording=0,last_stop_ms=? WHERE region=?",params![ctx.now_ms,ctx.region])?)?
            }
        }
        "DeleteConfigurationRecorder" => {
            sync(tx, ctx)?;
            one(tx.execute(
                "DELETE FROM aws_config_recorder_status WHERE region=?",
                [ctx.region],
            )?)?;
            one(tx.execute(
                "DELETE FROM aws_catalog_resources WHERE service='config' AND arn=?",
                [&r.arn],
            )?)?;
        }
        _ => return Err(Fault::Unsupported),
    }
    Ok(json!({}))
}

/// Config-specific checks for the generic catalog create and delete handlers.
/// These do not perform authorization or write any resource.
pub fn check_stored_query(input: &Value) -> Result<()> {
    if input["StoredQuery"].get("Expression").is_none() {
        return Err(Fault::Invalid);
    }
    Ok(())
}

pub fn check_retention_name(input: &Value) -> Result<()> {
    if input["RetentionConfigurationName"] != "default" {
        return Err(Fault::NoSuchRetentionConfiguration);
    }
    Ok(())
}
