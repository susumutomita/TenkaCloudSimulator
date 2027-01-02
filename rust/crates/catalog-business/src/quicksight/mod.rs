//! QuickSight metadata and lifecycle operations on local catalog state.
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{Attachment, Checked, Hook, Input, fault},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{self, Raw},
    references::{Error, Result},
    store::{self, page, write},
    value,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

mod dashboard;
mod datasets;
mod definition;
mod delimited;
mod manifest;
mod metadata;
mod sharing;
#[cfg(test)]
mod tests;

pub(crate) const HOOKS: &[Attachment] = &[
    ("quicksight.CreateFolder.check", Hook::Check(check_folder)),
    ("quicksight.CreateGroup.handle", Hook::Handle(serve)),
    ("quicksight.DescribeGroup.handle", Hook::Handle(serve)),
    ("quicksight.ListGroups.handle", Hook::Handle(serve)),
    ("quicksight.DeleteGroup.handle", Hook::Handle(serve)),
    ("quicksight.CreateDataSource.handle", Hook::Handle(serve)),
    ("quicksight.UpdateDataSource.handle", Hook::Handle(serve)),
    ("quicksight.DescribeDataSource.handle", Hook::Handle(serve)),
    ("quicksight.ListDataSources.handle", Hook::Handle(serve)),
    ("quicksight.DeleteDataSource.handle", Hook::Handle(serve)),
    ("quicksight.CreateDataSet.handle", Hook::Handle(serve)),
    ("quicksight.UpdateDataSet.handle", Hook::Handle(serve)),
    ("quicksight.DescribeDataSet.handle", Hook::Handle(serve)),
    ("quicksight.ListDataSets.handle", Hook::Handle(serve)),
    ("quicksight.DeleteDataSet.handle", Hook::Handle(serve)),
    ("quicksight.CreateIngestion.handle", Hook::Handle(serve)),
    ("quicksight.DescribeIngestion.handle", Hook::Handle(serve)),
    ("quicksight.ListIngestions.handle", Hook::Handle(serve)),
    ("quicksight.CreateDashboard.handle", Hook::Handle(serve)),
    ("quicksight.UpdateDashboard.handle", Hook::Handle(serve)),
    ("quicksight.DescribeDashboard.handle", Hook::Handle(serve)),
    (
        "quicksight.DescribeDashboardDefinition.handle",
        Hook::Handle(serve),
    ),
    ("quicksight.DeleteDashboard.handle", Hook::Handle(serve)),
    (
        "quicksight.UpdateDashboardPublishedVersion.handle",
        Hook::Handle(serve),
    ),
    (
        "quicksight.ListDashboardVersions.handle",
        Hook::Handle(serve),
    ),
    ("quicksight.ListDashboards.handle", Hook::Handle(serve)),
    ("quicksight.SearchDashboards.handle", Hook::Handle(serve)),
    (
        "quicksight.UpdateDashboardPermissions.handle",
        Hook::Handle(serve),
    ),
    (
        "quicksight.DescribeDashboardPermissions.handle",
        Hook::Handle(serve),
    ),
    ("quicksight.CreateAnalysis.handle", Hook::Handle(serve)),
    ("quicksight.UpdateAnalysis.handle", Hook::Handle(serve)),
    ("quicksight.DescribeAnalysis.handle", Hook::Handle(serve)),
    (
        "quicksight.DescribeAnalysisDefinition.handle",
        Hook::Handle(serve),
    ),
    ("quicksight.ListAnalyses.handle", Hook::Handle(serve)),
    ("quicksight.DeleteAnalysis.handle", Hook::Handle(serve)),
    ("quicksight.RestoreAnalysis.handle", Hook::Handle(serve)),
];

fn failure(kind: &str, code: &str, message: impl Into<String>) -> Error {
    fault(kind, code, message).into()
}
fn invalid(message: impl Into<String>) -> Error {
    failure("validation", "InvalidParameterValueException", message)
}
fn missing(message: impl Into<String>) -> Error {
    failure("notfound", "ResourceNotFoundException", message)
}
fn conflict(message: impl Into<String>) -> Error {
    failure("conflict", "ConflictException", message)
}
fn text<'a>(v: &'a Fields, key: &str) -> Option<&'a str> {
    match v.get(key) {
        Some(Raw::String(s)) => Some(s),
        _ => None,
    }
}
fn integer(v: &Fields, key: &str) -> Option<i64> {
    match v.get(key) {
        Some(Raw::Number(n)) => n.parse().ok(),
        _ => None,
    }
}
fn stamp(ms: i64) -> Result<String> {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000)
        .map_err(|_| internal())?
        .format(&Rfc3339)
        .map_err(|_| internal().into())
}
fn status(updated: bool, deleted: bool) -> &'static str {
    if deleted {
        "DELETED"
    } else if updated {
        "UPDATE_SUCCESSFUL"
    } else {
        "CREATION_SUCCESSFUL"
    }
}
struct Analysis {
    name: String,
    definition: Raw,
    sets: Raw,
    sheets: Raw,
    updated: bool,
    created: i64,
    modified: i64,
    deleted: bool,
    seq: i64,
}

fn load(q: &Lookup, db: &Connection, arn: &str, now: i64) -> Result<Analysis> {
    let mut stmt=db.prepare(
        "SELECT name,definition,data_sets,sheets,updated,created_ms,updated_ms,deleted_until_ms,seq
         FROM aws_qs_analyses WHERE arn=? AND region=?
         AND (deleted_until_ms IS NULL OR deleted_until_ms>?)",
    ).map_err(store::Error::from)?;
    let mut rows = stmt
        .query(params![arn, q.call.region, now])
        .map_err(store::Error::from)?;
    let row = rows.next().map_err(store::Error::from)?.ok_or_else(|| {
        missing(format!(
            "Analysis {} was not found.",
            text(q.input, "AnalysisId").unwrap_or_default()
        ))
    })?;
    let definition = definition::checked(
        q,
        "AnalysisDefinition",
        &row.get::<_, String>(1).map_err(store::Error::from)?,
    )?;
    let array = |i: usize| -> Result<Raw> {
        let s: String = row.get(i).map_err(store::Error::from)?;
        let raw = raw::read(serde_json::from_str(&s).map_err(|_| internal())?, 0)
            .map_err(|_| internal())?;
        if !matches!(raw, Raw::Array(_)) {
            return Err(internal().into());
        }
        Ok(raw)
    };
    Ok(Analysis {
        name: row.get(0).map_err(store::Error::from)?,
        definition,
        sets: array(2)?,
        sheets: array(3)?,
        updated: row.get(4).map_err(store::Error::from)?,
        created: row.get(5).map_err(store::Error::from)?,
        modified: row.get(6).map_err(store::Error::from)?,
        deleted: row
            .get::<_, Option<i64>>(7)
            .map_err(store::Error::from)?
            .is_some(),
        seq: row.get(8).map_err(store::Error::from)?,
    })
}

fn fields(v: Value) -> Result<Fields> {
    raw::json_object(&serde_json::to_vec(&v).map_err(|_| internal())?)
        .map_err(|_| internal().into())
}
fn describe(q: &mut Lookup, id: &str, arn: &str, now: i64) -> Result<Fields> {
    q.auth.authorize(arn)?;
    let a = load(q, q.db, arn, now)?;
    let state = status(a.updated, a.deleted);
    if q.call.name == "DescribeAnalysisDefinition" {
        let mut out = fields(json!({"AnalysisId":id,"Name":a.name,"ResourceStatus":state}))?;
        out.insert("Definition".into(), a.definition);
        return Ok(out);
    }
    let mut doc = fields(json!({
        "AnalysisId":id,"Arn":arn,"Name":a.name,"Status":state,
        "CreatedTime":stamp(a.created)?,"LastUpdatedTime":stamp(a.modified)?
    }))?;
    doc.insert("DataSetArns".into(), a.sets);
    if matches!(&a.sheets,Raw::Array(v) if !v.is_empty()) {
        doc.insert("Sheets".into(), a.sheets);
    }
    Ok(Fields::from([("Analysis".into(), Raw::Object(doc))]))
}

fn list(q: &mut Lookup, now: i64) -> Result<Fields> {
    let region = &q.call.region;
    let limit = integer(q.input, "MaxResults").unwrap_or(100);
    let after = match text(q.input, "NextToken") {
        Some(token) => page::page_after(token, q.call.name, region, "").ok_or_else(|| {
            failure(
                "token",
                "InvalidNextTokenException",
                "The NextToken is not valid for this request.",
            )
        })?,
        None => 0,
    };
    q.auth.authorize("*")?;
    let mut stmt=q.db.prepare(
        "SELECT arn,id,name,updated,created_ms,updated_ms,deleted_until_ms,seq FROM aws_qs_analyses
         WHERE region=? AND seq>? AND (deleted_until_ms IS NULL OR deleted_until_ms>?)
         ORDER BY seq LIMIT ?",
    ).map_err(store::Error::from)?;
    let mut rows = stmt
        .query(params![region, after, now, limit + 1])
        .map_err(store::Error::from)?;
    let mut items = Vec::new();
    let mut out = json!({});
    let mut last = 0;
    while let Some(row) = rows.next().map_err(store::Error::from)? {
        if items.len() == limit as usize {
            out["NextToken"] = json!(page::page_token(q.call.name, region, "", last));
            break;
        }
        let s = |i: usize| row.get::<_, String>(i).map_err(store::Error::from);
        let updated = row.get(3).map_err(store::Error::from)?;
        let deleted = row
            .get::<_, Option<i64>>(6)
            .map_err(store::Error::from)?
            .is_some();
        items.push(json!({
            "Arn":s(0)?,"AnalysisId":s(1)?,"Name":s(2)?,"Status":status(updated,deleted),
            "CreatedTime":stamp(row.get(4).map_err(store::Error::from)?)?,
            "LastUpdatedTime":stamp(row.get(5).map_err(store::Error::from)?)?
        }));
        last = row.get(7).map_err(store::Error::from)?;
    }
    out["AnalysisSummaryList"] = Value::Array(items);
    fields(out)
}

fn save(q: &mut Lookup, id: &str, arn: &str, now: i64) -> Result<Fields> {
    let name = text(q.input, "Name").ok_or_else(internal)?;
    let d = definition::parse(q.input, name)?;
    q.auth.authorize(arn)?;
    for set in &d.sets {
        q.auth.action("quicksight:PassDataSet", set)?;
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    let region = &q.call.region;
    tx.execute(
        "DELETE FROM aws_qs_analyses WHERE region=? AND deleted_until_ms<=?",
        params![region, now],
    )
    .map_err(store::Error::from)?;
    d.check(q, &tx)?;
    let definition = definition::encode(d.raw)?;
    let sets = definition::encode(&Raw::Array(d.sets.into_iter().map(Raw::String).collect()))?;
    let sheets = definition::encode(&Raw::Array(d.sheets))?;
    let mut out = json!({"AnalysisId":id,"Arn":arn});
    if q.call.name == "UpdateAnalysis" {
        let a = load(q, &tx, arn, now)?;
        if a.deleted {
            return Err(conflict(format!(
                "Analysis {id} is scheduled for deletion; restore it first."
            )));
        }
        write::exactly_one(tx.execute(
            "UPDATE aws_qs_analyses SET name=?,definition=?,data_sets=?,sheets=?,updated=1,updated_ms=? WHERE arn=? AND seq=?",
            params![name,definition,sets,sheets,now,arn,a.seq],
        ))?;
        out["UpdateStatus"] = json!("UPDATE_SUCCESSFUL");
    } else {
        let (count, exists): (i64, bool) = tx
            .query_row(
                "SELECT count(*),coalesce(max(id=?),0) FROM aws_qs_analyses WHERE region=?",
                params![id, region],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )
            .map_err(store::Error::from)?;
        if exists {
            return Err(failure(
                "conflict",
                "ResourceExistsException",
                format!("Analysis {id} already exists."),
            ));
        }
        if count >= 100 {
            return Err(failure(
                "limit",
                "LimitExceededException",
                "The simulator keeps at most 100 analyses per Region.",
            ));
        }
        let seq = write::next_seq(&tx)?;
        write::exactly_one(tx.execute(
            "INSERT INTO aws_qs_analyses(arn,region,id,name,definition,data_sets,sheets,created_ms,updated_ms,seq)
             VALUES(?,?,?,?,?,?,?,?,?,?)",
            params![arn,region,id,name,definition,sets,sheets,now,now,seq],
        ))?;
        out["CreationStatus"] = json!("CREATION_SUCCESSFUL");
    }
    mutation::commit(q.call.request, tx)?;
    fields(out)
}

fn change_deletion(q: &mut Lookup, id: &str, arn: &str, now: i64) -> Result<Fields> {
    let restore = q.call.name == "RestoreAnalysis";
    let window = integer(q.input, "RecoveryWindowInDays");
    let force = q.input.get("ForceDeleteWithoutRecovery") == Some(&Raw::Bool(true));
    if restore && q.input.get("RestoreToFolders") == Some(&Raw::Bool(true)) {
        return Err(invalid(
            "RestoreToFolders is not supported: the simulator keeps no folder membership.",
        ));
    }
    if force && window.is_some() {
        return Err(invalid(
            "RecoveryWindowInDays can't be used with ForceDeleteWithoutRecovery in the same call.",
        ));
    }
    q.auth.authorize(arn)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let a = load(q, &tx, arn, now)?;
    let mut out = json!({"AnalysisId":id,"Arn":arn});
    if restore {
        if !a.deleted {
            return Err(invalid(format!(
                "Analysis {id} is not scheduled for deletion."
            )));
        }
        write::exactly_one(tx.execute(
            "UPDATE aws_qs_analyses SET deleted_until_ms=NULL WHERE arn=? AND seq=?",
            params![arn, a.seq],
        ))?;
    } else {
        let deletion = if force {
            q.env.now
        } else {
            q.env.now + time::Duration::days(window.unwrap_or(30))
        };
        if force {
            write::exactly_one(tx.execute(
                "DELETE FROM aws_qs_analyses WHERE arn=? AND seq=?",
                params![arn, a.seq],
            ))?;
        } else {
            if a.deleted {
                return Err(conflict(format!(
                    "Analysis {id} is already scheduled for deletion."
                )));
            }
            let until = deletion.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
            write::exactly_one(tx.execute(
                "UPDATE aws_qs_analyses SET deleted_until_ms=? WHERE arn=? AND seq=?",
                params![until, arn, a.seq],
            ))?;
        }
        out["DeletionTime"] = json!(deletion.format(&Rfc3339).map_err(|_| internal())?);
    }
    mutation::commit(q.call.request, tx)?;
    fields(out)
}

fn serve(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
    let id = text(q.input, "AnalysisId").unwrap_or_default();
    let arn = format!(
        "arn:aws:quicksight:{}:{}:analysis/{id}",
        q.call.region, q.env.account
    );
    let mut out = match q.call.name {
        "CreateGroup" | "DescribeGroup" | "ListGroups" | "DeleteGroup" => metadata::group(q, now)?,
        "CreateDataSource" | "UpdateDataSource" | "DescribeDataSource" | "ListDataSources"
        | "DeleteDataSource" | "CreateDataSet" | "UpdateDataSet" | "CreateIngestion"
        | "DescribeDataSet" | "ListDataSets" | "DeleteDataSet" | "DescribeIngestion"
        | "ListIngestions" => metadata::data(q, now)?,
        "CreateDashboard"
        | "UpdateDashboard"
        | "DescribeDashboard"
        | "DescribeDashboardDefinition"
        | "DeleteDashboard"
        | "UpdateDashboardPublishedVersion"
        | "ListDashboardVersions"
        | "ListDashboards"
        | "SearchDashboards"
        | "UpdateDashboardPermissions"
        | "DescribeDashboardPermissions" => dashboard::serve(q, now)?,
        "ListAnalyses" => list(q, now)?,
        "DescribeAnalysis" | "DescribeAnalysisDefinition" => describe(q, id, &arn, now)?,
        "CreateAnalysis" | "UpdateAnalysis" => save(q, id, &arn, now)?,
        "DeleteAnalysis" | "RestoreAnalysis" => change_deletion(q, id, &arn, now)?,
        _ => return Err(internal().into()),
    };
    out.insert("Status".into(), Raw::Number("200".into()));
    out.insert("RequestId".into(), Raw::String(q.call.request_id.into()));
    let model = q.call.service.model();
    let shape = model.operations[q.call.name]
        .output
        .as_deref()
        .ok_or_else(internal)?;
    match value::project(model, shape, &Raw::Object(out), 0) {
        Some(Raw::Object(fields)) => Ok(fields),
        _ => Err(internal().into()),
    }
}

/// Generic folder records accept an empty root marker, but never persist it.
fn check_folder(input: &mut Fields) -> Checked {
    let reject = |message: &str| fault("validation", "InvalidParameterValueException", message);
    if input.contains_key("ParentFolderArn") {
        if text(input, "ParentFolderArn") != Some("") {
            return Err(reject(
                "ParentFolderArn is not supported by the simulator for nested folders.",
            ));
        }
        input.remove("ParentFolderArn");
    }
    if input.contains_key("Permissions") {
        return Err(reject("Permissions is not supported by the simulator."));
    }
    Ok(())
}
