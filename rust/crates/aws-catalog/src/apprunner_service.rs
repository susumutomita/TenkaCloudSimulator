//! Service metadata after catalog shape validation. No deployment, worker,
//! source ingestion or container execution. Projection to wire is external.
use super::{Configuration, Error, Result, apply_scaling, default_scaling, stored};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::fmt::Write;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

fn fill(input: &Value, defaults: Value) -> Result<Value> {
    let mut result = input.clone();
    let map = result.as_object_mut().ok_or(Error::Storage)?;
    for (k, v) in defaults.as_object().ok_or(Error::Storage)? {
        map.entry(k).or_insert_with(|| v.clone());
    }
    Ok(result)
}

fn instance(input: &Value) -> Result<Value> {
    let config = fill(input, json!({"Cpu":"1 vCPU","Memory":"2 GB"}))?;
    let cpu = config["Cpu"].as_str().ok_or(Error::Storage)?;
    let memory = config["Memory"].as_str().ok_or(Error::Storage)?;
    let valid = match cpu {
        "256" | "0.25 vCPU" => matches!(memory, "512" | "0.5 GB" | "1024" | "1 GB"),
        "512" | "0.5 vCPU" => matches!(memory, "1024" | "1 GB"),
        "1024" | "1 vCPU" => matches!(memory, "2048" | "2 GB" | "3072" | "3 GB" | "4096" | "4 GB"),
        "2048" | "2 vCPU" => matches!(memory, "4096" | "4 GB" | "6144" | "6 GB"),
        "4096" | "4 vCPU" => matches!(
            memory,
            "8192" | "8 GB" | "10240" | "10 GB" | "12288" | "12 GB"
        ),
        _ => false,
    };
    if !valid {
        return Err(Error::InvalidSize(format!(
            "Cpu {cpu} with Memory {memory} is not a supported App Runner size."
        )));
    }
    Ok(config)
}

/// Merge only the configuration members owned by this hook. The caller
/// handles a source separately and checks each referenced ARN before use.
pub fn settings(
    tx: &Transaction<'_>,
    region: &str,
    account: &str,
    document: &Value,
    input: &Value,
) -> Result<Value> {
    let mut next = document.clone();
    if !next.is_object() {
        return Err(Error::Storage);
    }
    if let Some(v) = input.get("InstanceConfiguration") {
        next["InstanceConfiguration"] = instance(v)?;
    }
    if let Some(v) = input.get("HealthCheckConfiguration") {
        next["HealthCheckConfiguration"] = fill(
            v,
            json!({
                "Protocol":"TCP","Path":"/","Interval":5,"Timeout":2,"HealthyThreshold":1,"UnhealthyThreshold":5
            }),
        )?;
    }
    if let Some(v) = input.get("NetworkConfiguration") {
        let mut network = fill(
            v,
            json!({
                "EgressConfiguration":{"EgressType":"DEFAULT"},
                "IngressConfiguration":{"IsPubliclyAccessible":true},"IpAddressType":"IPV4"
            }),
        )?;
        let egress = &mut network["EgressConfiguration"];
        let vpc = egress["EgressType"] == "VPC";
        if let Some(arn) = egress["VpcConnectorArn"].as_str() {
            if !vpc {
                return Err(Error::InvalidRequest(
                    "VpcConnectorArn is valid only when EgressType is VPC.",
                ));
            }
            let connector = stored(tx, region, account, Configuration::Vpc, arn)?.ok_or(
                Error::InvalidRequest("The referenced vpcConnector does not exist in this Region."),
            )?;
            egress["VpcConnectorArn"] = connector["VpcConnectorArn"]
                .as_str()
                .ok_or(Error::Storage)?
                .into();
        } else if vpc {
            return Err(Error::InvalidRequest(
                "EgressType VPC requires VpcConnectorArn.",
            ));
        }
        next["NetworkConfiguration"] = network;
    }
    if let Some(v) = input.get("ObservabilityConfiguration") {
        let arn = v["ObservabilityConfigurationArn"].as_str();
        if (v["ObservabilityEnabled"] == true) != arn.is_some() {
            return Err(Error::InvalidRequest(
                "ObservabilityConfigurationArn is required when ObservabilityEnabled is true and is not allowed otherwise.",
            ));
        }
        let mut config = v.clone();
        if let Some(arn) = arn {
            let found = stored(tx, region, account, Configuration::Observability, arn)?.ok_or(
                Error::InvalidRequest(
                    "The referenced observabilityConfiguration does not exist in this Region.",
                ),
            )?;
            config["ObservabilityConfigurationArn"] = found["ObservabilityConfigurationArn"]
                .as_str()
                .ok_or(Error::Storage)?
                .into();
        }
        next["ObservabilityConfiguration"] = config;
    }
    if let Some(arn) = input["AutoScalingConfigurationArn"].as_str() {
        apply_scaling(tx, region, account, arn, &mut next)?;
    }
    Ok(next)
}

struct Operation {
    kind: String,
    started: i64,
    deployment: bool,
    ended: Option<i64>,
    failed: bool,
}
impl Operation {
    fn latest(db: &Connection, arn: &str) -> Result<Self> {
        Ok(db.query_row("SELECT o.type,o.started_ms,d.operation_id IS NOT NULL,d.ended_ms,COALESCE(d.failed,0)
            FROM aws_apprunner_operations o LEFT JOIN aws_apprunner_deployments d ON d.operation_id=o.id
            WHERE o.service_arn=? ORDER BY o.seq DESC LIMIT 1",[arn],|r|Ok(Self{
                kind:r.get(0)?,started:r.get(1)?,deployment:r.get(2)?,ended:r.get(3)?,failed:r.get(4)?,
            }))?)
    }
    fn state(&self, doc: &Value, now: i64) -> Result<(&'static str, i64)> {
        let end = if self.deployment {
            self.ended
        } else {
            let until = self.started.checked_add(3000).ok_or(Error::Storage)?;
            (now >= until).then_some(until)
        };
        let Some(at) = end else {
            return Ok(("OPERATION_IN_PROGRESS", self.started));
        };
        let status = match self.kind.as_str() {
            "PAUSE_SERVICE" => "PAUSED",
            "RESUME_SERVICE" if self.failed => "PAUSED",
            "DELETE_SERVICE" => "DELETED",
            "RESUME_SERVICE" if self.ended.is_some() => "RUNNING",
            "RESUME_SERVICE" => "CREATE_FAILED",
            _ if !doc["_instance"].is_null() => "RUNNING",
            _ => "CREATE_FAILED",
        };
        Ok((status, at))
    }
}

fn timestamp(ms: i64) -> Result<String> {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000)
        .map_err(|_| Error::Storage)?
        .format(&Rfc3339)
        .map_err(|_| Error::Storage)
}

fn view(
    db: &Connection,
    doc: &Value,
    region: &str,
    account: &str,
    now: i64,
    summary: bool,
) -> Result<Value> {
    let arn = doc["ServiceArn"].as_str().ok_or(Error::Storage)?;
    let (status, updated) = Operation::latest(db, arn)?.state(doc, now)?;
    let mut out = json!({"Status":status,"UpdatedAt":timestamp(updated)?});
    for key in [
        "ServiceName",
        "ServiceId",
        "ServiceArn",
        "ServiceUrl",
        "CreatedAt",
    ] {
        if let Some(v) = doc.get(key) {
            out[key] = v.clone();
        }
    }
    if summary {
        return Ok(out);
    }
    for key in [
        "SourceConfiguration",
        "InstanceConfiguration",
        "EncryptionConfiguration",
        "HealthCheckConfiguration",
        "NetworkConfiguration",
        "ObservabilityConfiguration",
    ] {
        if let Some(v) = doc.get(key) {
            out[key] = v.clone();
        }
    }
    if status == "DELETED" {
        out["DeletedAt"] = timestamp(updated)?.into();
    }
    let mut scaling = if let Some(v) = doc.get("AutoScalingConfigurationSummary") {
        if !v.is_object() {
            return Err(Error::Storage);
        }
        let mut explicit = v.clone();
        explicit["IsDefault"] = false.into();
        explicit
    } else {
        let mut builtin = default_scaling(region, account);
        builtin["CreatedAt"] = doc["CreatedAt"].clone();
        builtin
    };
    let active = if let Some(reference) = doc["AutoScalingConfigurationArn"].as_str() {
        db.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service='apprunner' AND arn=?)",
            [reference],
            |r|r.get::<_,bool>(0),
        )?
    } else {
        true
    };
    scaling["Status"] = if active { "ACTIVE" } else { "INACTIVE" }.into();
    scaling["HasAssociatedService"] = (status != "DELETED").into();
    out["AutoScalingConfigurationSummary"] = scaling;
    Ok(out)
}

fn decode(text: &str, tags: &str) -> Result<Value> {
    let doc: Value = serde_json::from_str(text).map_err(|_| Error::Storage)?;
    let tags: Value = serde_json::from_str(tags).map_err(|_| Error::Storage)?;
    if !doc.is_object()
        || !tags
            .as_object()
            .is_some_and(|o| o.values().all(Value::is_string))
    {
        return Err(Error::Storage);
    }
    Ok(doc)
}
fn find(db: &Connection, region: &str, arn: &str) -> Result<Value> {
    let (doc,tags)=db.query_row(
        "SELECT document,tags FROM aws_catalog_resources WHERE service='apprunner' AND region=? AND kind='service' AND arn=?",
        (region,arn),|r|Ok((r.get::<_,String>(0)?,r.get::<_,String>(1)?))
    ).optional()?.ok_or(Error::MissingService)?;
    let doc = decode(&doc, &tags)?;
    if doc["ServiceArn"] != arn {
        return Err(Error::Storage);
    }
    Ok(doc)
}
fn prefix(region: &str) -> String {
    let digest = Sha256::digest(format!("ListServices\0{region}\0"));
    let mut prefix = String::with_capacity(16);
    for byte in &digest[..8] {
        write!(&mut prefix, "{byte:02x}").unwrap();
    }
    prefix
}

pub struct Services<'a> {
    pub db: &'a mut Connection,
    pub region: &'a str,
    pub account: &'a str,
    pub now_ms: i64,
}
impl Services<'_> {
    pub fn describe(&self, arn: &str, authorize: impl FnOnce(&str, &str) -> bool) -> Result<Value> {
        if !authorize("apprunner:DescribeService", arn) {
            return Err(Error::Denied);
        }
        let doc = find(self.db, self.region, arn)?;
        Ok(json!({"Service":view(self.db,&doc,self.region,self.account,self.now_ms,false)?}))
    }

    pub fn list(&self, input: &Value, authorize: impl FnOnce(&str, &str) -> bool) -> Result<Value> {
        if !authorize("apprunner:ListServices", "*") {
            return Err(Error::Denied);
        }
        let prefix = prefix(self.region);
        let limit = input["MaxResults"].as_u64().unwrap_or(0);
        let after = match input.get("NextToken") {
            None => 0,
            Some(v) => v
                .as_str()
                .and_then(|s| s.strip_prefix(&prefix))
                .filter(|s| {
                    s.len() == 16
                        && s.bytes()
                            .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
                })
                .and_then(|s| i64::from_str_radix(s, 16).ok())
                .ok_or(Error::InvalidRequest(
                    "The NextToken is not valid for this request.",
                ))?,
        };
        let cutoff = self.now_ms.checked_sub(3000).ok_or(Error::Storage)?;
        let mut query = self.db.prepare(
            "SELECT seq,document,tags,arn FROM aws_catalog_resources r
             WHERE service='apprunner' AND kind='service' AND region=?
             AND NOT EXISTS(SELECT 1 FROM aws_apprunner_operations o
               WHERE o.service_arn=r.arn AND o.type='DELETE_SERVICE' AND o.started_ms<=?)
             ORDER BY seq",
        )?;
        let mut rows = query.query((self.region, cutoff))?;
        let mut items = Vec::new();
        let mut out = json!({});
        let mut last = 0;
        while let Some(r) = rows.next()? {
            let seq: i64 = r.get(0)?;
            let doc = decode(&r.get::<_, String>(1)?, &r.get::<_, String>(2)?)?;
            if doc["ServiceArn"] != r.get::<_, String>(3)? {
                return Err(Error::Storage);
            }
            if seq <= after {
                continue;
            }
            if limit > 0 && items.len() as u64 == limit {
                out["NextToken"] = format!("{prefix}{last:016x}").into();
                continue;
            }
            items.push(view(
                self.db,
                &doc,
                self.region,
                self.account,
                self.now_ms,
                true,
            )?);
            last = seq;
        }
        out["ServiceSummaryList"] = Value::Array(items);
        Ok(out)
    }

    /// operation_id comes from the host. A delete starts a timed transition,
    /// retaining the service and its history for DescribeService.
    pub fn delete(
        &mut self,
        arn: &str,
        operation_id: &str,
        authorize: impl FnOnce(&str, &str) -> bool,
    ) -> Result<Value> {
        if !authorize("apprunner:DeleteService", arn) {
            return Err(Error::Denied);
        }
        let tx = self.db.transaction()?;
        let doc = find(&tx, self.region, arn)?;
        let (status, _) = Operation::latest(&tx, arn)?.state(&doc, self.now_ms)?;
        if !matches!(status, "RUNNING" | "PAUSED" | "CREATE_FAILED") {
            return Err(Error::InvalidState(format!(
                "DeleteService cannot run while the service status is {status}."
            )));
        }
        let seq: i64 = tx.query_row(
            "SELECT MAX(seq)+1 FROM aws_apprunner_operations WHERE service_arn=?",
            [arn],
            |r| r.get(0),
        )?;
        let inserted = tx.execute(
            "INSERT INTO aws_apprunner_operations(service_arn,seq,id,type,started_ms)
             VALUES(?,?,?,'DELETE_SERVICE',?)",
            params![arn, seq, operation_id, self.now_ms],
        )?;
        if inserted != 1 {
            return Err(Error::Storage);
        }
        tx.execute(
            "DELETE FROM aws_apprunner_operations WHERE service_arn=? AND seq<=?",
            (arn, seq - 100),
        )?;
        let result = view(&tx, &doc, self.region, self.account, self.now_ms, false)?;
        tx.commit()?;
        Ok(json!({"Service":result,"OperationId":operation_id}))
    }
}
