//! What the simulator does not implement, before anything is authorized.
use super::{Fault, Result, baseline, invalid, limit};
use serde_json::Value;
use std::collections::{BTreeMap, BTreeSet};

pub(super) const ALGORITHM: &str =
    "arn:aws:forecast:::algorithm/TenkaCloudSimulator-Seasonal-Empirical-Baseline";

/// The requested tags. Keys with the prefix of AWS are reserved.
pub(super) fn tags(input: &Value) -> Result<BTreeMap<&str, &str>> {
    let mut tags = BTreeMap::new();
    for item in input["Tags"].as_array().into_iter().flatten() {
        let key = item["Key"].as_str().ok_or(Fault::Storage)?;
        if key
            .get(..4)
            .is_some_and(|start| start.eq_ignore_ascii_case("aws:"))
        {
            return Err(invalid(
                "Tag keys must not start with aws:, which is reserved.",
            ));
        }
        tags.insert(key, item["Value"].as_str().ok_or(Fault::Storage)?);
    }
    if tags.len() > 50 {
        return Err(limit("A resource holds at most 50 tags."));
    }
    Ok(tags)
}

/// Refuse every member the baseline gives no meaning to.
fn only(value: &Value, path: &str, members: &[&str]) -> Result<()> {
    match value
        .as_object()
        .into_iter()
        .flat_map(|object| object.keys())
        .find(|name| !members.contains(&name.as_str()))
    {
        None => Ok(()),
        Some(name) => Err(invalid(format!(
            "{path}{name} is not supported by the simulator's baseline."
        ))),
    }
}

fn types(value: &Value) -> Result<()> {
    let kinds = value.as_array().map(Vec::as_slice).unwrap_or_default();
    if kinds.len() > 5 {
        return Err(invalid("At most 5 forecast types can be specified."));
    }
    let mut seen = BTreeSet::new();
    for kind in kinds {
        let kind = kind.as_str().unwrap_or_default();
        if !baseline::quantile(kind).is_ok_and(|(name, _)| seen.insert(name)) {
            return Err(invalid(format!(
                "Forecast types are mean and distinct quantiles from 0.01 to 0.99; {kind} is zero or repeated."
            )));
        }
    }
    Ok(())
}

pub(super) fn predictor(input: &Value) -> Result<()> {
    for member in ["PerformAutoML", "PerformHPO"] {
        if input[member] == true {
            return Err(invalid(format!(
                "{member} is not supported: the simulator has one baseline and nothing to choose or tune."
            )));
        }
    }
    if input["AlgorithmArn"] != ALGORITHM {
        return Err(invalid(format!(
            "AlgorithmArn must be {ALGORITHM}, the simulator's own baseline; the simulator has none of the Amazon Forecast algorithms."
        )));
    }
    only(
        input,
        "",
        &[
            "PredictorName",
            "AlgorithmArn",
            "ForecastHorizon",
            "ForecastTypes",
            "PerformAutoML",
            "PerformHPO",
            "InputDataConfig",
            "FeaturizationConfig",
            "Tags",
        ],
    )?;
    only(
        &input["InputDataConfig"],
        "InputDataConfig.",
        &["DatasetGroupArn"],
    )?;
    let featurization = &input["FeaturizationConfig"];
    only(
        featurization,
        "FeaturizationConfig.",
        &["ForecastFrequency"],
    )?;
    if !input["ForecastHorizon"]
        .as_i64()
        .is_some_and(|horizon| (1..=500).contains(&horizon))
    {
        return Err(invalid("ForecastHorizon must be 1 to 500."));
    }
    let frequency = featurization["ForecastFrequency"]
        .as_str()
        .unwrap_or_default();
    if baseline::season(frequency).is_err() {
        return Err(invalid(format!(
            "ForecastFrequency {frequency} is not supported by the simulator's baseline: use D, W, Y, or a count of min, H or M that divides an hour, a day or a year."
        )));
    }
    types(&input["ForecastTypes"])?;
    tags(input).map(drop)
}

pub(super) fn forecast(input: &Value) -> Result<()> {
    only(
        input,
        "",
        &["ForecastName", "PredictorArn", "ForecastTypes", "Tags"],
    )?;
    types(&input["ForecastTypes"])?;
    tags(input).map(drop)
}

/// The bucket and the key of a path to one object.
pub(super) fn object(path: &str) -> Option<(&str, &str)> {
    let (bucket, key) = path.strip_prefix("s3://")?.split_once('/')?;
    let inner = |b: u8| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'.' || b == b'-';
    ((3..=63).contains(&bucket.len())
        && bucket.bytes().all(inner)
        && !bucket.starts_with(['.', '-'])
        && !bucket.ends_with(['.', '-'])
        && !key.is_empty()
        && !key.ends_with('/')
        && !key.contains('\n'))
    .then_some((bucket, key))
}

/// The account of the ARN of an IAM role.
pub(super) fn role_account(arn: &str) -> Option<&str> {
    let (account, name) = arn.strip_prefix("arn:aws:iam::")?.split_once(":role/")?;
    (account.len() == 12
        && account.bytes().all(|b| b.is_ascii_digit())
        && (1..=512).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_+=,.@/-".contains(&b)))
    .then_some(account)
}

pub(super) fn import(input: &Value) -> Result<()> {
    let source = &input["DataSource"]["S3Config"];
    if source.get("KMSKeyArn").is_some() {
        return Err(invalid(
            "KMSKeyArn is not supported: the simulator imports unencrypted objects only.",
        ));
    }
    if object(source["Path"].as_str().unwrap_or_default()).is_none() {
        return Err(invalid(
            "Path must name one object as s3://bucket/key; importing a bucket or a folder is not supported by the simulator.",
        ));
    }
    if role_account(source["RoleArn"].as_str().unwrap_or_default()).is_none() {
        return Err(invalid(
            "RoleArn must be the ARN of an IAM role in your account.",
        ));
    }
    for member in ["TimeZone", "GeolocationFormat"] {
        if input.get(member).is_some() {
            return Err(invalid(format!(
                "{member} is not supported by the simulator: timestamps are imported as written."
            )));
        }
    }
    if input["UseGeolocationForTimeZone"] == true {
        return Err(invalid(
            "UseGeolocationForTimeZone is not supported by the simulator.",
        ));
    }
    if let Some(format) = input["Format"].as_str().filter(|format| *format != "CSV") {
        return Err(invalid(format!(
            "Format {format} is not supported by the simulator; only CSV is imported."
        )));
    }
    if input["TimestampFormat"]
        .as_str()
        .is_some_and(|format| !matches!(format, "yyyy-MM-dd" | "yyyy-MM-dd HH:mm:ss"))
    {
        return Err(invalid(
            "TimestampFormat must be yyyy-MM-dd or yyyy-MM-dd HH:mm:ss.",
        ));
    }
    tags(input).map(drop)
}
