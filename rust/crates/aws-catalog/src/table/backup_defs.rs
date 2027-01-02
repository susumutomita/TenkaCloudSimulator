//! Saved local plan and vault metadata only. Never runs maintenance or jobs.
use crate::{
    attach::{self, Attachment, Hook, Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    store::{self, Row, read},
    tagging,
    value::Failure,
};
use rusqlite::Connection;
use serde_json::{Value, json};

pub(crate) const HOOKS: &[Attachment] = &[
    ("backup.DescribeBackupVault", Hook::Handle(read_saved)),
    ("backup.ListBackupVaults", Hook::Handle(read_saved)),
    ("backup.GetBackupPlan", Hook::Handle(read_saved)),
    ("backup.ListBackupPlans", Hook::Handle(read_saved)),
    ("backup.ListBackupPlanVersions", Hook::Handle(read_saved)),
    ("backup.TagResource", Hook::Handle(labels)),
    ("backup.UntagResource", Hook::Handle(labels)),
    ("backup.ListTags", Hook::Handle(labels)),
];

fn missing(message: String) -> Failure {
    attach::fault("notfound", "ResourceNotFoundException", message)
}

fn unavailable() -> Failure {
    attach::fault(
        "unimplemented",
        "",
        "Only single-page saved plan and empty vault metadata and local plan or vault tags are supported.",
    )
}

fn plan_id(id: &str) -> bool {
    id.len() == 36
        && id.bytes().enumerate().all(|(i, b)| match i {
            8 | 13 | 18 | 23 => b == b'-',
            _ => b.is_ascii_digit() || matches!(b, b'a'..=b'f'),
        })
}

fn prefix(q: &Lookup) -> String {
    let region = if q.call.region == "aws-global" {
        ""
    } else {
        &q.call.region
    };
    format!("arn:aws:backup:{region}:{}:", q.env.account)
}

fn labels(q: &mut Lookup, _: &Input, projection: &mut Projection) -> Result<Fields> {
    let target = text(q.input, "ResourceArn");
    match target
        .strip_prefix(&prefix(q))
        .and_then(|s| s.split_once(':'))
    {
        Some(("backup-plan", id)) if plan_id(id) => (),
        Some(("backup-vault", name))
            if (2..=50).contains(&name.len())
                && name
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-')) => {}
        _ => return Err(unavailable().into()),
    }
    tagging::run(q, projection)
}

fn vault(db: &Connection, row: &Row) -> Result<Value> {
    // Counting live points requires lifecycle/expiry processing outside this subset.
    if read::count_kind(db, "backup", &row.region, "recoveryPoint", &row.name)? != 0 {
        return Err(unavailable().into());
    }
    let mut doc = attach::plain(&row.document)?;
    doc["NumberOfRecoveryPoints"] = json!(0);
    Ok(doc)
}

fn summary(mut plan: Value) -> Result<Value> {
    let fields = plan.as_object_mut().ok_or_else(internal)?;
    let definition = fields.remove("BackupPlan").ok_or_else(internal)?;
    let name = definition["BackupPlanName"].as_str().ok_or_else(internal)?;
    fields.insert("BackupPlanName".into(), json!(name));
    Ok(plan)
}

fn plan(row: &Row) -> Result<Value> {
    let mut doc = attach::plain(&row.document)?;
    doc["BackupPlanId"] = json!(row.id);
    doc["BackupPlanArn"] = json!(row.arn);
    Ok(doc)
}

fn version(base: &Value, record: &rusqlite::Row) -> Result<Value> {
    let mut doc = base.clone();
    let raw = record.get::<_, String>(1)?;
    let stored: serde_json::Map<String, Value> =
        serde_json::from_str(&raw).map_err(|_| internal())?;
    doc["BackupPlan"] = Value::Object(stored);
    doc["VersionId"] = json!(record.get::<_, String>(0)?);
    doc["CreationDate"] = json!(record.get::<_, i64>(2)? as f64 / 1000.);
    Ok(doc)
}

fn versions(db: &Connection, row: &Row, requested: Option<&str>) -> Result<Value> {
    let base = plan(row)?;
    let mut stmt = db.prepare(
        "SELECT version, plan, created_ms FROM aws_backup_plan_versions
         WHERE plan_arn=?1 AND (?2 IS NULL OR version=?2) ORDER BY seq",
    )?;
    let mut records = stmt.query((&row.arn, requested))?;
    if let Some(id) = requested {
        let r = records
            .next()?
            .ok_or_else(|| missing(format!("Backup plan {} has no version {id}.", row.id)))?;
        return version(&base, r);
    }
    let mut items = vec![];
    while let Some(r) = records.next()? {
        items.push(summary(version(&base, r)?)?);
    }
    Ok(Value::Array(items))
}

fn read_saved(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let body = attach::plain(q.input)?;
    if body["MaxScheduledRunsPreview"]
        .as_i64()
        .is_some_and(|n| n > 0)
    {
        return Err(attach::fault("validation","InvalidParameterValueException","MaxScheduledRunsPreview is not supported by the simulator: backup rules never run on their schedule.").into());
    }
    let region = &q.call.region;
    let tx = q.db.unchecked_transaction()?;
    let (member, items) = match q.call.name {
        "ListBackupPlans" => {
            q.auth.authorize("*")?;
            let rows = read::list(&tx, "backup", region, "backupPlan", "")?;
            let plans = rows
                .iter()
                .map(|r| plan(r).and_then(summary))
                .collect::<Result<Vec<_>>>()?;
            ("BackupPlansList", Value::Array(plans))
        }
        "ListBackupVaults" => {
            q.auth.authorize("*")?;
            let mut items = vec![];
            if body["ByShared"] != true {
                for row in read::list(&tx, "backup", region, "backupVault", "")? {
                    if body
                        .get("ByVaultType")
                        .is_some_and(|v| v != text(&row.document, "VaultType"))
                    {
                        continue;
                    }
                    items.push(vault(&tx, &row)?);
                }
            }
            ("BackupVaultList", Value::Array(items))
        }
        "DescribeBackupVault" => {
            let name = text(q.input, "BackupVaultName");
            let arn = format!("{}backup-vault:{name}", prefix(q));
            q.auth.authorize(&arn)?;
            let row = find(
                &tx,
                region,
                "backupVault",
                name,
                "name",
                format!("Backup vault {name} does not exist."),
            )?;
            if row.arn != arn {
                return Err(unavailable().into());
            }
            return attach::reply(q, &vault(&tx, &row)?);
        }
        "GetBackupPlan" | "ListBackupPlanVersions" => {
            let id = text(q.input, "BackupPlanId");
            let msg = format!("Backup plan {id} does not exist.");
            if !plan_id(id) {
                return Err(missing(msg).into());
            }
            let arn = format!("{}backup-plan:{id}", prefix(q));
            q.auth.authorize(&arn)?;
            let row = find(&tx, region, "backupPlan", id, "id", msg)?;
            if row.arn != arn {
                return Err(unavailable().into());
            }
            if q.call.name == "GetBackupPlan" {
                let mut doc = plan(&row)?;
                if let Some(v) = body["VersionId"].as_str()
                    && doc["VersionId"] != v
                {
                    doc = versions(&tx, &row, Some(v))?;
                }
                return attach::reply(q, &doc);
            }
            ("BackupPlanVersionsList", versions(&tx, &row, None)?)
        }
        _ => return Err(unavailable().into()),
    };
    // Do not issue or consume a substitute for Backup's principal-bound signed token.
    if body.get("NextToken").is_some()
        || items.as_array().ok_or_else(internal)?.len()
            > body["MaxResults"].as_u64().unwrap_or(1000) as usize
    {
        return Err(unavailable().into());
    }
    attach::reply(q, &json!({(member):items}))
}

fn find(
    db: &Connection,
    region: &str,
    kind: &str,
    id: &str,
    column: &str,
    message: String,
) -> Result<Row> {
    match read::find_by(db, "backup", region, kind, "", id, column) {
        Ok(r) => Ok(r),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(missing(message).into())
        }
        Err(e) => Err(e.into()),
    }
}
