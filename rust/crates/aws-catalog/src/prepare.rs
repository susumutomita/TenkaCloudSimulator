//! Produce candidate catalog rows only. Input has passed through canonical
//! storage conversion. The caller owns authorization, replay and persistence.
use crate::{
    attach::Hook,
    dispatch::Fields,
    generate::Generator,
    lookup::Lookup,
    members::{self, text},
    raw::{Fault, Raw},
    references::{self, Error, Result},
    store::{self, Row},
    tags,
    value::Failure,
};
use serde_json::Value;
use std::collections::BTreeMap;

mod create;
pub(crate) use create::Candidate;
pub use create::create;
#[cfg(all(test, feature = "all-services"))]
mod tests;

fn unavailable(q: &Lookup<'_, '_, '_, '_>) -> Error {
    unavailable_site(q.call.service, q.call.name)
}
fn unavailable_site(service: &crate::Service, name: &str) -> Error {
    Failure::from(Fault {
        kind: "unimplemented".into(),
        message: format!(
            "The simulator does not implement {} {}.",
            service.definition().title,
            name
        ),
    })
    .into()
}

fn generation(_: anyhow::Error) -> Error {
    store::Error::Invalid("catalog generation failed").into()
}

pub(crate) fn rotate(q: &mut Lookup<'_, '_, '_, '_>, res: &Value, row: &mut Row) -> Result<()> {
    members::rotate_token(res, &mut row.document, q.env.entropy).map_err(generation)
}

/// Set runs after Touch. Unlike a missing Generate default, a missing value
/// from Set writes an explicit JSON null.
pub fn touch_set(
    q: &mut Lookup<'_, '_, '_, '_>,
    row: &mut Row,
    parent: Option<&Row>,
) -> Result<()> {
    assignments(q.call.spec, q.env, row, parent)
}
fn assignments(
    spec: &Value,
    env: &mut crate::generate::Environment<'_>,
    row: &mut Row,
    parent: Option<&Row>,
) -> Result<()> {
    if let Some(keys) = spec["Touch"].as_array() {
        let now = env
            .generated(&Value::String("$now".into()), row, parent)
            .map_err(generation)?
            .ok_or(store::Error::Invalid("missing catalog time"))?;
        for key in keys.iter().filter_map(Value::as_str) {
            row.document.insert(key.into(), now.clone());
        }
    }
    if let Some(assignments) = spec["Set"].as_object() {
        for (key, value) in assignments {
            let value = env
                .generated(value, row, parent)
                .map_err(generation)?
                .unwrap_or(Raw::Null);
            row.document.insert(key.clone(), value);
        }
    }
    Ok(())
}

/// Prepare an already resolved row. In particular, replay detection and
/// operation-specific dependent actions precede this phase.
pub fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    res: &Value,
    mut row: Row,
    parent: Option<&Row>,
) -> Result<Row> {
    let call = q.call;
    let spec = call.spec;
    if row.service == "firehose"
        && call.name == "StartDeliveryStreamEncryption"
        && matches!(row.document.get("DeliveryStreamStatus"),Some(Raw::String(s)) if s=="ACTIVE")
    {
        return Err(Failure {
            fault: Fault::invalid("Verified local Firehose delivery does not encrypt records."),
            code: Some("InvalidArgumentException".into()),
            fields: Fields::new(),
        }
        .into());
    }
    members::check_token(spec, res, q.input, &row.document).map_err(Failure::from)?;
    let fields = spec["Fields"]
        .as_array()
        .map(Vec::as_slice)
        .unwrap_or_default();
    let input = members::flatten(spec, q.input);
    let patch = call.service.attached(spec, "Patch");
    let before = patch.is_some().then(|| row.document.clone());
    for (key, value) in &input {
        if members::passive(call.service, spec, key) {
            continue;
        }
        let target = members::member(res, key);
        if !members::storable(call.service, res, target)
            || !fields.iter().any(|v| v == key.as_str())
        {
            return Err(Failure::from(members::unsupported(spec, key)).into());
        }
        row.document.insert(target.to_owned(), value.clone());
    }
    for key in fields.iter().filter_map(Value::as_str) {
        let clears = spec["Replaces"] == true
            || spec["Clears"]
                .as_array()
                .is_some_and(|keys| keys.iter().any(|k| k == key));
        if !clears || input.contains_key(key) {
            continue;
        }
        let target = members::member(res, key);
        if let Some(generator) = res["Generate"].get(target) {
            let value = q
                .env
                .generated(generator, &row, parent)
                .map_err(generation)?
                .unwrap_or(Raw::Null);
            row.document.insert(target.to_owned(), value);
        } else {
            row.document.remove(target);
        }
    }
    if let (Some(Hook::Patch(patch)), Some(before)) = (patch, &before) {
        patch(before, &mut row.document)?;
    } else if !spec["Patch"].is_null() {
        return Err(unavailable(q));
    }
    touch_set(q, &mut row, parent)?;
    if let Some(Hook::Merged(merged)) = call.service.attached(spec, "Merged") {
        merged(&mut row.document, &input)?;
    } else if spec["Merged"] == "rds.ModifyDBInstance.merged" {
        crate::rds::checks::merged(&mut row.document)?;
    } else if let Some(id) = spec["Merged"].as_str()
        && crate::checks::sites().contains(id)
    {
        if row.service == "elasticache" {
            crate::elasticache::checks::merged(id, &mut row.document, q.input)?;
        } else {
            crate::checks::apply(id, &mut row.document)?;
        }
    } else if crate::kinesisvideo::retention_spec(&row.service, spec) {
        crate::kinesisvideo::retention(&mut row.document, q.input)?;
    } else if crate::deadline::merged(&row.service, spec) {
        crate::deadline::workers(&row.document)?;
    } else if crate::bcm_data_exports::handles_update(call.service, spec) {
        crate::bcm_data_exports::refresh_summary(&mut row.document)
            .ok_or_else(|| unavailable(q))?;
    } else if crate::frauddetector::variable_update(&row.service, spec) {
        crate::frauddetector::check_default(&row.document)?;
    } else if call.name == "UpdateQueue"
        && crate::table::mediaconvert::metadata(call.service, call.name, spec)
    {
        crate::table::mediaconvert::mutable(&row)?;
    } else if !spec["Merged"].is_null() {
        if !crate::mediapackagev2::handles(call.service, call.name, spec) {
            return Err(unavailable(q));
        }
        crate::mediapackagev2::validate(&row.document)?;
    }
    rotate(q, res, &mut row)?;
    references::check_refs_in(
        q.db,
        call.service,
        &call.region,
        res,
        &row.document,
        || match (call.service.definition().model.as_str(), text(res, "Kind")) {
            ("pcs", _) | ("serverlessrepo", "policy") => Err(unavailable(q)),
            _ => Ok(()),
        },
        |target| {
            if let Some(Hook::Reference(check)) = call.service.attached(res, "CheckRef") {
                Ok(check(&row, target)?)
            } else if res["CheckRef"].is_null() {
                Ok(())
            } else {
                Err(unavailable(q))
            }
        },
    )?;
    Ok(row)
}
