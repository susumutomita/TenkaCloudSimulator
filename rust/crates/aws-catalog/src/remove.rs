//! Generic delete, entered after the caller selects supported services
//! and checks operation hooks. Keep the generation guard on the parent
//! even when child rows or a default view are removed in the same write.
use crate::{
    dispatch::Fields,
    lookup::Lookup,
    members::{check_token, reject_unconsumed, text},
    project::Projection,
    raw::{Fault, Raw},
    references::{self, Error, Result},
    store::{self, Row, read, write},
    value::Failure,
};
use serde_json::Value;
#[cfg(all(test, feature = "all-services"))]
mod tests;

pub fn children<'a>(service: &'a crate::Service, res: &Value) -> Vec<&'a str> {
    let kind = text(res, "Kind");
    service
        .definition()
        .resources
        .iter()
        .filter(|child| child["Parent"] == kind || child["AlsoParent"] == kind)
        .map(|child| text(child, "Kind"))
        .collect()
}

fn authorize_children(q: &mut Lookup<'_, '_, '_, '_>, row: &Row, kinds: &[&str]) -> Result<()> {
    let spec = q.call.service.definition();
    for &kind in kinds {
        let Some(action) = spec
            .resources
            .iter()
            .find(|child| child["Kind"] == kind)
            .map(|child| text(child, "DeleteAction"))
            .filter(|a| !a.is_empty())
        else {
            continue;
        };
        let action = format!("{}:{action}", spec.iam_prefix);
        for child in read::list(q.db, &row.service, &row.region, kind, &row.id)? {
            q.auth.action(&action, &child.arn)?;
        }
    }
    Ok(())
}

fn remove_dependents(
    tx: &rusqlite::Transaction<'_>,
    row: &Row,
    res: &Value,
    kinds: &[&str],
) -> Result<()> {
    if !kinds.is_empty() {
        let n = write::count_children(tx, &row.service, &row.region, &row.id, kinds)?;
        // Never cascade from a saved definition into a workflow run.
        if n > 0 && row.service == "nova-act" && row.kind == "workflowDefinition" {
            return Err(crate::attach::fault(
                "unimplemented",
                "",
                "Only definitions without workflow runs can be deleted.",
            )
            .into());
        }
        if n > 0 && res["Cascade"] != true {
            return Err(Failure::from(Fault {
                kind: "dependents".into(),
                message: format!(
                    "The {} {} still has dependent resources.",
                    text(res, "Kind"),
                    row.name
                ),
            })
            .into());
        }
        write::delete_children(tx, &row.service, &row.region, &row.id, kinds)?;
    }
    if row.service == "resource-explorer-2" && row.kind == "view" {
        tx.execute(
            "DELETE FROM aws_resource_explorer_defaults WHERE view_arn=?",
            [&row.arn],
        )
        .map_err(store::Error::from)?;
    }
    Ok(())
}

pub fn run(
    q: &mut Lookup<'_, '_, '_, '_>,
    res: &Value,
    projection: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let call = q.call;
    let spec = call.spec;
    reject_unconsumed(call.service, spec, q.input, &Default::default()).map_err(Failure::from)?;
    let (mut row, parent) = match q.lookup(res) {
        Err(Error::Modeled(e))
            if e.fault.kind == "notfound" && spec["IdempotentDelete"] == true =>
        {
            let mut result = Fields::new();
            if call.service.definition().model == "entityresolution" {
                result.insert("message".into(), Raw::String("Deleted.".into()));
            }
            return Ok(result);
        }
        result => result?,
    };
    if row.seq == 0 {
        return Err(Failure::from(Fault {
            kind: "notfound".into(),
            message: format!("The {} has no stored configuration.", text(res, "Kind")),
        })
        .into());
    }
    check_token(spec, res, q.input, &row.document).map_err(Failure::from)?;
    if row.service == "appconfig" && row.kind == "configurationProfile" {
        crate::inventory::environments::local_profile(&row)?;
    }
    let kinds = children(call.service, res);
    authorize_children(q, &row, &kinds)?;
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    if (call.service.attached(spec, "CheckDelete").is_some()
        || call.service.attached(spec, "CheckInUse").is_some())
        && let Some(mut current) = crate::table::unchanged(&tx, res, q, &row)?
    {
        crate::table::stored(q, &tx, spec, "CheckDelete", &mut current)?;
        crate::table::stored(q, &tx, spec, "CheckInUse", &mut current)?;
    }
    if row.service == "resiliencehub" && row.kind == "app" {
        crate::inventory::versions::check_delete(&tx, &row.arn)?;
    }
    if call.service.definition().model == "events" && crate::table::events::delete_rule(spec) {
        crate::table::events::check_delete(&tx, &row.arn)?;
    }
    if row.service == "rds" && spec["CheckInUse"].is_string() {
        crate::rds::write::in_use(q, &tx, &row)?;
    }
    references::referenced(&tx, call.service, res, &row)?;
    if crate::mediapackage_vod::group_delete(&row.service, spec) {
        crate::mediapackage_vod::unused(&tx, &row)?;
    }
    if crate::table::athena::delete_hook(&call.service.definition().model, spec) {
        crate::table::athena::check_history(&tx, q, &row)?;
    }
    if crate::table::odb::handles(call.service, spec) && !spec["CheckInUse"].is_null() {
        crate::table::odb::in_use(&tx, &row)?;
    }
    if let Some((kind, member)) = crate::frauddetector::dependency(&row.service, spec) {
        crate::frauddetector::unused(&tx, &row, kind, member)?;
    }
    if call.name == "DeleteQueue"
        && crate::table::mediaconvert::metadata(call.service, call.name, spec)
    {
        crate::table::mediaconvert::unused(&tx, &row)?;
    }
    if let Some(member) = crate::table::ivs::dependency(&row.service, spec) {
        crate::table::ivs::unused(&tx, &row, member)?;
    }
    if row.service == "memorydb" && spec["CheckInUse"].is_string() {
        crate::memorydb::checks::group_in_use(&tx, &row)?;
    }
    if spec["CheckInUse"] == "elasticache.DeleteSnapshot.checkInUse" {
        crate::elasticache::lifecycle::snapshot_deletable(
            &crate::elasticache::current(&tx, &row)?,
            q.env.now,
        )?;
    }
    if row.service == "appconfig"
        && matches!(
            row.kind.as_str(),
            "environment" | "deploymentStrategy" | "configurationProfile"
        )
    {
        crate::inventory::environments::require_idle(&tx, q, &row)?;
    }
    if row.service == "mediatailor" && row.kind == "playbackConfiguration" {
        crate::table::mediatailor::standalone(&tx, &row)?;
    }
    // Associated settings require a separate release workflow. The generation
    // check on delete_row also protects this snapshot from concurrent edits.
    if row.service == "workspaces-web"
        && row.kind == "portal"
        && row.document.keys().any(|key| key.ends_with("SettingsArn"))
    {
        return Err(crate::attach::fault(
            "unimplemented",
            "",
            "Only portals without associated settings can be deleted.",
        )
        .into());
    }
    if row.service == "elasticbeanstalk"
        && matches!(row.kind.as_str(), "application" | "applicationVersion")
    {
        crate::inventory::applications::check_delete(&tx, &row)?;
    }
    remove_dependents(&tx, &row, res, &kinds)?;
    if call.name == "DeleteLink" && crate::table::rtb::handles(call.service, spec) {
        crate::table::rtb::unlink(&tx, &row)?;
    }
    if call.name == "DeleteSchemaVersion" && crate::table::schemas::handles(call.service, spec) {
        crate::table::schemas::forget(&tx, q, &row)?;
    }
    if row.service == "rds" {
        crate::rds::write::delete(q, &tx, &mut row)?;
    }
    crate::table::stored(q, &tx, spec, "Record", &mut row)?;
    write::delete_row(&tx, &row)?;

    // Generation and projection can fail in Rust. Build the reply from the
    // authorized snapshot before committing so any failure rolls back.
    if let Some(set) = spec["Set"].as_object() {
        for (key, value) in set {
            let generated = q
                .env
                .generated(value, &row, parent.as_ref())
                .map_err(|_| store::Error::Invalid("catalog generation failed"))?;
            row.document
                .insert(key.clone(), generated.unwrap_or(Raw::Null));
        }
    }
    let output = projection.output(&row)?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(output)
}
