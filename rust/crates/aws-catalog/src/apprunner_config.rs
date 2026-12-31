//! App Runner configuration hooks. The catalog owns shape checks, IAM,
//! identity generation, writes and projection. No service deployment here.
use regex::Regex;
use rusqlite::{Connection, Transaction};
use serde_json::Value;
use std::{collections::BTreeSet, sync::LazyLock};

#[derive(Debug, PartialEq)]
pub enum Error {
    InvalidRequest(&'static str),
    Storage,
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::Storage
    }
}
type Result<T> = std::result::Result<T, Error>;

pub fn check_tags(input: &Value) -> Result<()> {
    let mut keys = BTreeSet::new();
    if let Some(tags) = input.get("Tags") {
        for item in tags
            .as_array()
            .ok_or(Error::InvalidRequest("Expected Tags."))?
        {
            let key = item["Key"].as_str().unwrap_or_default();
            if key.is_empty() || key.starts_with("aws:") || !keys.insert(key) {
                return Err(Error::InvalidRequest(
                    "Tag keys must be unique, not empty and must not start with aws:.",
                ));
            }
        }
    }
    Ok(())
}

pub fn check_scaling(input: &Value) -> Result<()> {
    check_tags(input)?;
    if input["MinSize"].as_i64().unwrap_or(1) > input["MaxSize"].as_i64().unwrap_or(25) {
        return Err(Error::InvalidRequest("MinSize must not exceed MaxSize."));
    }
    Ok(())
}

#[derive(Clone, Copy)]
pub enum Configuration {
    Scaling,
    Observability,
    Vpc,
}
impl Configuration {
    fn fields(self) -> (&'static str, &'static str) {
        match self {
            Self::Scaling => (
                "autoScalingConfiguration",
                "AutoScalingConfigurationRevision",
            ),
            Self::Observability => (
                "observabilityConfiguration",
                "ObservabilityConfigurationRevision",
            ),
            Self::Vpc => ("vpcConnector", "VpcConnectorRevision"),
        }
    }
}

static ARN: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
    r"^arn:aws:apprunner:([a-z0-9-]+):([0-9]{12}):(autoscalingconfiguration|observabilityconfiguration|vpcconnector)/([^/]+)(?:/([0-9]+)(?:/([0-9a-f]{32}))?)?$"
).unwrap()
});

/// Match name, revision or full ARN. The caller handles the built-in default
/// only after the stored configuration lookup returns None.
pub fn stored(
    db: &Connection,
    region: &str,
    account: &str,
    kind: Configuration,
    arn: &str,
) -> Result<Option<Value>> {
    let (resource, revision) = kind.fields();
    let Some(parts) = ARN.captures(arn) else {
        return Ok(None);
    };
    if &parts[1] != region || &parts[2] != account || parts[3] != resource.to_ascii_lowercase() {
        return Ok(None);
    }
    let mut query = db.prepare(
        "SELECT id,document FROM aws_catalog_resources
        WHERE service='apprunner' AND region=? AND kind=? AND parent='' AND name=? ORDER BY seq",
    )?;
    let mut rows = query.query((region, resource, &parts[4]))?;
    while let Some(row) = rows.next()? {
        let id: String = row.get(0)?;
        let doc: Value =
            serde_json::from_str(&row.get::<_, String>(1)?).map_err(|_| Error::Storage)?;
        if !doc.is_object() {
            return Err(Error::Storage);
        }
        if doc["Status"] == "ACTIVE"
            && parts.get(5).is_none_or(|m| {
                doc[revision]
                    .as_u64()
                    .is_some_and(|n| n.to_string() == m.as_str())
            })
            && parts.get(6).is_none_or(|m| m.as_str() == id)
        {
            return Ok(Some(doc));
        }
    }
    Ok(None)
}

/// The old configuration is still in use until a pending replacement can
/// no longer roll back. A delete operation keeps its references for 3 s.
pub fn associated(db: &Connection, region: &str, arn: &str, now_ms: i64) -> Result<bool> {
    let cutoff = now_ms.checked_sub(3000).ok_or(Error::Storage)?;
    Ok(db.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources r
         WHERE r.service='apprunner' AND r.region=?1 AND r.kind='service'
           AND NOT EXISTS(SELECT 1 FROM aws_apprunner_operations o
             WHERE o.service_arn=r.arn AND o.type='DELETE_SERVICE' AND o.started_ms<=?2)
           AND ?3 IN (
             json_extract(r.document,'$.AutoScalingConfigurationArn'),
             json_extract(r.document,'$.NetworkConfiguration.EgressConfiguration.VpcConnectorArn'),
             json_extract(r.document,'$.ObservabilityConfiguration.ObservabilityConfigurationArn'),
             json_extract(r.document,'$._rollback.AutoScalingConfigurationArn'),
             json_extract(r.document,'$._rollback.NetworkConfiguration.EgressConfiguration.VpcConnectorArn'),
             json_extract(r.document,'$._rollback.ObservabilityConfiguration.ObservabilityConfigurationArn')
           ))",
        (region,cutoff,arn),|r|r.get(0)
    )?)
}

/// Invoke inside the catalog delete transaction, before the guarded removal.
pub fn check_delete(tx: &Transaction<'_>, region: &str, arn: &str, now_ms: i64) -> Result<()> {
    if associated(tx, region, arn, now_ms)? {
        return Err(Error::InvalidRequest(
            "The configuration is used by an App Runner service and cannot be deleted.",
        ));
    }
    Ok(())
}
