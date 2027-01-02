//! EC2 Auto Scaling launch configuration checks after Query shape decoding.
//! Storage and authorization are performed by the catalog in the caller.
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig},
};
use rusqlite::Transaction;
use serde_json::Value;

#[derive(Debug, PartialEq)]
pub enum Error {
    InvalidParameterValue(String),
    ResourceInUseFault(String),
    Storage,
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::Storage
    }
}
type Result<T> = std::result::Result<T, Error>;
fn invalid(s: impl Into<String>) -> Error {
    Error::InvalidParameterValue(s.into())
}

pub fn check_create(input: &Value) -> Result<()> {
    if input.get("InstanceId").is_some() {
        return Err(invalid(
            "InstanceId is not supported: specify ImageId and InstanceType instead.",
        ));
    }
    for key in ["ImageId", "InstanceType"] {
        if input.get(key).is_none() {
            return Err(invalid(format!(
                "{key} is required when InstanceId is not specified."
            )));
        }
    }
    if input
        .get("PlacementTenancy")
        .is_some_and(|v| v != "default" && v != "dedicated")
    {
        return Err(invalid("PlacementTenancy must be default or dedicated."));
    }
    if let Some(price) = input["SpotPrice"].as_str() {
        let digits = |v: &str| !v.is_empty() && v.bytes().all(|c| c.is_ascii_digit());
        let decimal = price
            .split_once('.')
            .map_or_else(|| digits(price), |(a, b)| digits(a) && digits(b));
        if !decimal
            || !price
                .parse::<f64>()
                .is_ok_and(|p| p.is_finite() && p >= 0.001)
        {
            return Err(invalid("SpotPrice must be a number of at least 0.001."));
        }
    }
    if let Some(data) = input["UserData"].as_str() {
        // Match encoding/base64.StdEncoding, including CR/LF handling.
        let engine = GeneralPurpose::new(
            &alphabet::STANDARD,
            GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true),
        );
        if !engine
            .decode(data.replace(['\r', '\n'], ""))
            .is_ok_and(|bytes| bytes.len() <= 16384)
        {
            return Err(invalid(
                "UserData must be base64-encoded text of at most 16 KB.",
            ));
        }
    }
    if let Some(devices) = input["BlockDeviceMappings"].as_array() {
        for device in devices {
            check_device(device)?;
        }
    }
    Ok(())
}

fn check_device(device: &Value) -> Result<()> {
    if ["Ebs", "NoDevice", "VirtualName"]
        .iter()
        .filter(|key| device.get(**key).is_some())
        .count()
        != 1
    {
        return Err(invalid(
            "A block device mapping sets the device name and exactly one of Ebs, NoDevice or VirtualName.",
        ));
    }
    if let Some(name) = device["VirtualName"].as_str()
        && !name
            .strip_prefix("ephemeral")
            .is_some_and(|v| !v.is_empty() && v.bytes().all(|c| c.is_ascii_digit()))
    {
        return Err(invalid(
            "VirtualName must be ephemeralX, where X is a number starting from zero.",
        ));
    }
    let Some(ebs) = device.get("Ebs") else {
        return Ok(());
    };
    if ebs.get("VolumeSize").is_none() && ebs.get("SnapshotId").is_none() {
        return Err(invalid("Specify either a VolumeSize or a SnapshotId."));
    }
    let kind = ebs["VolumeType"].as_str();
    let limits = match kind {
        None => None,
        Some("standard") => Some((1, 1024)),
        Some("gp2" | "gp3") => Some((1, 16384)),
        Some("io1") => Some((4, 16384)),
        Some("st1" | "sc1") => Some((125, 16384)),
        _ => {
            return Err(invalid(
                "VolumeType must be one of standard, io1, gp2, st1, sc1, gp3.",
            ));
        }
    };
    let kind = kind.unwrap_or_default();
    if let (Some((lo, hi)), Some(size)) = (limits, ebs["VolumeSize"].as_i64())
        && !(lo..=hi).contains(&size)
    {
        return Err(invalid(format!("A {kind} volume is {lo} to {hi} GiB.")));
    }
    if let Some(n) = ebs["Iops"].as_i64() {
        let (lo, hi) = match kind {
            "gp3" => (3000, 16000),
            "io1" => (100, 64000),
            _ => return Err(invalid("Iops is supported only for io1 and gp3 volumes.")),
        };
        if !(lo..=hi).contains(&n) {
            return Err(invalid(format!(
                "A {kind} volume provisions {lo} to {hi} IOPS."
            )));
        }
    } else if kind == "io1" {
        return Err(invalid("Iops is required for io1 volumes."));
    }
    if ebs.get("Throughput").is_some() && !matches!(kind, "" | "gp3") {
        return Err(invalid("Throughput is supported only for gp3 volumes."));
    }
    Ok(())
}

pub fn check_describe(input: &mut Value) -> Result<()> {
    if input["LaunchConfigurationNames"]
        .as_array()
        .is_some_and(|a| a.len() > 50)
    {
        return Err(invalid(
            "At most 50 launch configuration names may be specified.",
        ));
    }
    match input.get("MaxRecords") {
        None => input["MaxRecords"] = 50.into(),
        Some(n) if n.as_i64().is_some_and(|v| (1..=100).contains(&v)) => {}
        _ => return Err(invalid("MaxRecords must be from 1 to 100.")),
    }
    Ok(())
}

/// Check inside the transaction that removes the authorized launch configuration.
pub fn check_delete(tx: &Transaction<'_>, region: &str, name: &str) -> Result<()> {
    let mut stmt = tx.prepare(
        "SELECT name,document,tags FROM aws_catalog_resources
        WHERE service='autoscaling' AND region=? AND kind='autoScalingGroup' AND parent=''
        ORDER BY seq",
    )?;
    let mut rows = stmt.query([region])?;
    let mut first = None;
    while let Some(row) = rows.next()? {
        let doc: Value =
            serde_json::from_str(&row.get::<_, String>(1)?).map_err(|_| Error::Storage)?;
        let tags: Value =
            serde_json::from_str(&row.get::<_, String>(2)?).map_err(|_| Error::Storage)?;
        if !doc.is_object()
            || !tags
                .as_object()
                .is_some_and(|t| t.values().all(Value::is_string))
        {
            return Err(Error::Storage);
        }
        if first.is_none() && doc["LaunchConfigurationName"] == name {
            first = Some(row.get::<_, String>(0)?);
        }
    }
    if let Some(group) = first {
        return Err(Error::ResourceInUseFault(format!(
            "Cannot delete launch configuration {name} because it is attached to AutoScalingGroup {group}."
        )));
    }
    Ok(())
}
