//! After shape validation, under the caller's transaction. Region, account,
//! generated IDs and time come from catalog dispatch, never request fields.
use super::super::cloudhsm::{self, Filters, Placement, Resource};
use super::{Fault, Result, Row, budget, rows, save, stamp};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use std::{collections::BTreeMap, time::Duration};

pub struct Scope<'a> {
    pub account: &'a str,
    pub region: &'a str,
}

fn arn(scope: &Scope<'_>, kind: &str, id: &str) -> String {
    format!(
        "arn:aws:cloudhsm:{}:{}:{kind}/{id}",
        scope.region, scope.account
    )
}
fn policy(input: &Value) -> Result<(&str, &str)> {
    let p = &input["BackupRetentionPolicy"];
    Ok((
        p["Type"].as_str().ok_or(Fault::Invalid)?,
        p["Value"].as_str().ok_or(Fault::Invalid)?,
    ))
}
fn place(tx: &Transaction<'_>, region: &str, ids: &[Value]) -> Result<Placement> {
    if !(1..=10).contains(&ids.len()) {
        return Err(Fault::Invalid);
    }
    let mut placement = Placement::default();
    for value in ids {
        let id = value.as_str().ok_or(Fault::Invalid)?;
        let (text, owner, revision): (String, String, i64) = tx
            .query_row(
                "SELECT document,stack_id,revision FROM aws_ec2_network_resources
             WHERE region=? AND id=? AND kind='AWS::EC2::Subnet'",
                [region, id],
                |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
            )
            .optional()?
            .ok_or(Fault::Invalid)?;
        let doc: Value = serde_json::from_str(&text)?;
        if doc["ID"] != id
            || doc["Region"] != region
            || doc["StackID"] != owner
            || doc["Kind"] != "AWS::EC2::Subnet"
            || doc["Revision"] != revision
        {
            return Err(Fault::Storage);
        }
        if !placement.add(
            id,
            doc["VPCID"].as_str().ok_or(Fault::Storage)?,
            doc["AvailabilityZone"].as_str().ok_or(Fault::Storage)?,
        ) {
            return Err(Fault::Invalid);
        }
    }
    Ok(placement)
}

fn view(tx: &Transaction<'_>, scope: &Scope<'_>, row: &Row) -> Result<Value> {
    if row.doc["ClusterId"] != row.id || row.arn != arn(scope, "cluster", &row.id) {
        return Err(Fault::Storage);
    }
    let mut out = row.doc.clone();
    let tags: String = tx.query_row(
        "SELECT tags FROM aws_catalog_resources WHERE arn=?",
        [&row.arn],
        |r| r.get(0),
    )?;
    let tags: BTreeMap<String, String> = serde_json::from_str(&tags)?;
    out["TagList"] = Value::Array(
        tags.into_iter()
            .map(|(k, v)| json!({"Key":k,"Value":v}))
            .collect(),
    );
    let mut stmt = tx.prepare(
        "SELECT document FROM aws_catalog_resources WHERE service='cloudhsmv2'
        AND kind='hsm' AND region=? AND parent=? ORDER BY seq",
    )?;
    let mut hsms = Vec::new();
    for item in stmt.query_map([scope.region, &row.id], |r| r.get::<_, String>(0))? {
        let hsm: Value = serde_json::from_str(&item?)?;
        if hsm["ClusterId"] != row.id {
            return Err(Fault::Storage);
        }
        hsms.push(hsm);
    }
    out["Hsms"] = Value::Array(hsms);
    Ok(out)
}

pub fn create(
    tx: &Transaction<'_>,
    scope: &Scope<'_>,
    input: &Value,
    id: &str,
    now: Duration,
    allow: impl Fn(&str, &str) -> bool,
) -> Result<Value> {
    let mode = input["Mode"].as_str().ok_or(Fault::Invalid)?;
    let retention = input
        .get("BackupRetentionPolicy")
        .map(|_| policy(input))
        .transpose()?;
    cloudhsm::cluster(
        input["HsmType"].as_str().unwrap_or_default(),
        Some(mode),
        input["NetworkType"].as_str(),
        retention,
    )
    .map_err(|_| Fault::Invalid)?;
    let source = input["SourceBackupId"].as_str().map(|s| {
        if s.starts_with("arn:") {
            s.into()
        } else {
            arn(scope, "backup", s)
        }
    });
    if !allow("cloudhsm:CreateCluster", source.as_deref().unwrap_or("*")) {
        return Err(Fault::Denied);
    }
    let target = arn(scope, "cluster", id);
    let mut tags = BTreeMap::new();
    if let Some(items) = input.get("TagList") {
        for tag in items.as_array().ok_or(Fault::Invalid)? {
            let key = tag["Key"].as_str().ok_or(Fault::Invalid)?;
            if tags
                .insert(key, tag["Value"].as_str().ok_or(Fault::Invalid)?)
                .is_some()
            {
                return Err(Fault::Invalid);
            }
        }
    }
    if !tags.is_empty() && !allow("cloudhsm:TagResource", &target) {
        return Err(Fault::Denied);
    }
    if rows(tx, scope.region, "cluster")?.len() >= 4 {
        return Err(Fault::Limit);
    }
    let location = place(
        tx,
        scope.region,
        input["SubnetIds"].as_array().ok_or(Fault::Invalid)?,
    )?;
    let mut doc = json!({"ClusterId":id,"CreateTimestamp":stamp(now)?,"BackupPolicy":"DEFAULT",
        "BackupRetentionPolicy":{"Type":"DAYS","Value":retention.map_or("90",|(_,v)|v)},
        "HsmType":"hsm2m.medium","Mode":mode,"NetworkType":"IPV4","State":"UNINITIALIZED",
        "StateMessage":"No HSM exists in this simulator: this cluster protects no key and performs no cryptographic operation.",
        "VpcId":location.vpc,"SubnetMapping":location.zones});
    if let Some(source) = source {
        let backup = rows(tx, scope.region, "backup")?
            .into_iter()
            .find(|b| b.arn == source && b.arn == arn(scope, "backup", &b.id))
            .ok_or(Fault::Missing)?;
        if backup.doc["BackupState"] != "READY" || backup.doc["Mode"] != mode {
            return Err(Fault::Invalid);
        }
        let certificate = backup.doc["simulatorClusterCertificate"]
            .as_str()
            .ok_or(Fault::Storage)?;
        doc["SourceBackupId"] = json!(backup.id);
        doc["State"] = json!("INITIALIZED");
        doc["Certificates"] = json!({"ClusterCertificate":certificate});
    }
    let text = serde_json::to_string(&doc)?;
    if text.len() > 65536 {
        return Err(Fault::Limit);
    }
    let seq: i64 = tx.query_row(
        "SELECT next FROM aws_catalog_sequence WHERE id=1",
        [],
        |r| r.get(0),
    )?;
    let before = tx.total_changes();
    if tx.execute(
        "UPDATE aws_catalog_sequence SET next=? WHERE id=1 AND next=?",
        params![seq.checked_add(1).ok_or(Fault::Storage)?, seq],
    )? != 1
        || tx.execute(
            "INSERT INTO aws_catalog_resources VALUES('cloudhsmv2',?,'cluster','',?,?,?,?,?,?,1)",
            params![
                scope.region,
                id,
                id,
                target,
                text,
                serde_json::to_string(&tags)?,
                seq
            ],
        )? != 1
        || tx.total_changes() - before != 2
    {
        return Err(Fault::Storage);
    }
    budget(tx)?;
    let saved = rows(tx, scope.region, "cluster")?
        .into_iter()
        .find(|r| r.id == id && r.seq == seq && r.doc == doc)
        .ok_or(Fault::Storage)?;
    Ok(json!({"Cluster":view(tx,scope,&saved)?}))
}

pub fn modify(
    tx: &Transaction<'_>,
    scope: &Scope<'_>,
    input: &Value,
    allow: impl FnOnce(&str, &str) -> bool,
) -> Result<Value> {
    if input.get("HsmType").is_some() {
        return Err(Fault::Invalid);
    }
    let id = input["ClusterId"].as_str().ok_or(Fault::Invalid)?;
    cloudhsm::retention(Some(policy(input)?)).map_err(|_| Fault::Invalid)?;
    let target = arn(scope, "cluster", id);
    if !allow("cloudhsm:ModifyCluster", &target) {
        return Err(Fault::Denied);
    }
    let mut row = rows(tx, scope.region, "cluster")?
        .into_iter()
        .find(|r| r.arn == target && r.id == id)
        .ok_or(Fault::Missing)?;
    row.doc["BackupRetentionPolicy"] = input["BackupRetentionPolicy"].clone();
    let before = tx.total_changes();
    save(tx, &row)?;
    if tx.total_changes() - before != 1 {
        return Err(Fault::Storage);
    }
    Ok(json!({"Cluster":view(tx,scope,&row)?}))
}

pub fn describe(
    tx: &Transaction<'_>,
    scope: &Scope<'_>,
    filters: &BTreeMap<String, Vec<String>>,
    allow: impl FnOnce(&str, &str) -> bool,
) -> Result<Vec<Value>> {
    let filter = Filters::parse(Resource::Cluster, filters).map_err(|_| Fault::Invalid)?;
    if !allow("cloudhsm:DescribeClusters", "*") {
        return Err(Fault::Denied);
    }
    rows(tx, scope.region, "cluster")?
        .iter()
        .filter(|r| filter.matches(|key| r.doc[key].as_str()))
        .map(|r| view(tx, scope, r))
        .collect()
}
