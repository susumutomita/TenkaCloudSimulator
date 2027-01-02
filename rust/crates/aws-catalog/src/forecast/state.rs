//! Read persisted Forecast records without invoking an importer or predictor.
use super::{invalid, load};
use crate::{
    attach::{Input, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{Fault, Raw},
    references::Result,
    store::{self, page, read},
    value::{Canonical, project},
};
use std::collections::BTreeMap;

const STATUSES: &[&str] = &[
    "ACTIVE",
    "CREATE_PENDING",
    "CREATE_IN_PROGRESS",
    "CREATE_FAILED",
    "DELETE_PENDING",
    "DELETE_IN_PROGRESS",
    "DELETE_FAILED",
    "CREATE_STOPPING",
    "CREATE_STOPPED",
];

/// The jobs, predictors and forecasts of a Region in the order of their creation.
pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (kind, member, keys): (_, _, &[&str]) = match q.call.name {
        "ListDatasetImportJobs" => (
            "datasetImportJob",
            "DatasetImportJobs",
            &["DatasetArn", "Status"],
        ),
        "ListPredictors" => ("predictor", "Predictors", &["DatasetGroupArn", "Status"]),
        _ => (
            "forecast",
            "Forecasts",
            &["DatasetGroupArn", "PredictorArn", "Status"],
        ),
    };
    let mut filters = Vec::new();
    if let Some(Raw::Array(items)) = q.input.get("Filters") {
        for item in items {
            let Raw::Object(f) = item else {
                return Err(invalid("Expected a filter.").into());
            };
            let key = text(f, "Key");
            let value = text(f, "Value");
            if !keys.contains(&key) {
                return Err(invalid(format!("Filter keys are {}.", keys.join(", "))).into());
            }
            if key == "Status" && !STATUSES.contains(&value) {
                return Err(invalid(format!(
                    "The Status filter value {value:?} is not a status of this resource."
                ))
                .into());
            }
            filters.push((key, value, text(f, "Condition") == "IS"));
        }
    }
    q.auth.authorize("*")?;
    let limit = match input.get("MaxResults") {
        Some(Canonical::Integer(n)) if *n > 0 => *n as usize,
        None => 100,
        _ => return Err(invalid("Expected a positive page size.").into()),
    };
    // Fixed Go fingerprints absent filters as an empty array.
    let scope = store::fingerprint(
        &BTreeMap::from([(
            "Filters".into(),
            input
                .get("Filters")
                .cloned()
                .unwrap_or_else(|| Canonical::Array(Vec::new())),
        )]),
        &[],
    )
    .map_err(store::Error::from)?;
    let call = q.call;
    let after = if let Some(Raw::String(token)) = q.input.get("NextToken") {
        page::page_after(token, call.name, &call.region, &scope).ok_or_else(|| {
            store::Error::Modeled(
                Fault::invalid("The NextToken is not valid."),
                "InvalidNextTokenException",
            )
        })?
    } else {
        0
    };
    let mut out = Fields::new();
    let mut items = Vec::new();
    let mut last = 0;
    for row in read::list_region(q.db, "forecast", &call.region, kind)? {
        if row.seq <= after
            || !filters
                .iter()
                .all(|&(k, v, is)| matches!(row.document.get(k),Some(Raw::String(s)) if s==v) == is)
        {
            continue;
        }
        if items.len() == limit {
            out.insert(
                "NextToken".into(),
                Raw::String(page::page_token(call.name, &call.region, &scope, last)),
            );
            break;
        }
        last = row.seq;
        items.push(Raw::Object(row.document));
    }
    out.insert(member.into(), Raw::Array(items));
    shaped(q, out)
}

pub(super) fn job(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, "DatasetImportJobArn");
    q.auth.authorize(arn)?;
    let row = load(q.db, &q.call.region, "datasetImportJob", arn)?;
    shaped(q, row.document)
}

fn shaped(q: &Lookup<'_, '_, '_, '_>, fields: Fields) -> Result<Fields> {
    let model = q.call.service.model();
    let output = model.operations[q.call.name]
        .output
        .as_deref()
        .ok_or(store::Error::Invalid("Forecast output shape"))?;
    match project(model, output, &Raw::Object(fields), 0) {
        Some(Raw::Object(fields)) => Ok(fields),
        _ => Err(store::Error::Invalid("Forecast state projection").into()),
    }
}
