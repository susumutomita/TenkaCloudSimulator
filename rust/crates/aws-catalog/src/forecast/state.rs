//! Read persisted Forecast records without invoking an importer or predictor.
use super::{invalid, load, text};
use crate::{
    dispatch::Fields,
    lookup::Lookup,
    raw::{Fault, Raw},
    references::Result,
    store::{self, page, read},
    value::{Canonical, project},
};
use serde_json::Value;
use std::collections::BTreeMap;

pub(crate) enum Read {
    Describe(&'static str, &'static str),
    List(&'static str, &'static str, &'static [&'static str]),
}
pub(crate) fn route(model: &str, name: &str, spec: &Value) -> Option<Read> {
    if model != "forecast" || spec["Name"] != name {
        return None;
    }
    let len = spec.as_object()?.len();
    let native = spec["Kind"] == "native" && len == 3;
    let handler = || spec["Handle"] == format!("forecast.{name}.handle");
    let describe = |kind: &str, key: &str| {
        len == 4 && spec["Kind"] == "read" && spec["Lookup"] == key && spec["Resource"] == kind
    };
    let list = |kind: &str| {
        len == 5
            && spec["Kind"] == "list"
            && spec["Resource"] == kind
            && spec["Described"] == true
            && handler()
    };
    Some(match name {
        "DescribeDatasetImportJob" if native && handler() => {
            Read::Describe("datasetImportJob", "DatasetImportJobArn")
        }
        "DescribePredictor" if describe("predictor", "PredictorArn") => {
            Read::Describe("predictor", "PredictorArn")
        }
        "DescribeForecast" if describe("forecast", "ForecastArn") => {
            Read::Describe("forecast", "ForecastArn")
        }
        "ListDatasetImportJobs" if native && handler() => Read::List(
            "datasetImportJob",
            "DatasetImportJobs",
            &["DatasetArn", "Status"],
        ),
        "ListPredictors" if list("predictor") => {
            Read::List("predictor", "Predictors", &["DatasetGroupArn", "Status"])
        }
        "ListForecasts" if list("forecast") => Read::List(
            "forecast",
            "Forecasts",
            &["DatasetGroupArn", "PredictorArn", "Status"],
        ),
        _ => return None,
    })
}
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

fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &BTreeMap<String, Canonical>,
    kind: &str,
    member: &str,
    keys: &[&str],
) -> Result<Fields> {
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
    Ok(out)
}
impl Read {
    pub(crate) fn run(
        self,
        q: &mut Lookup<'_, '_, '_, '_>,
        input: &BTreeMap<String, Canonical>,
    ) -> Result<Fields> {
        let fields = match self {
            Self::Describe(kind, key) => {
                let arn = text(q.input, key);
                q.auth.authorize(arn)?;
                load(q.db, &q.call.region, kind, arn)?.document
            }
            Self::List(kind, member, keys) => list(q, input, kind, member, keys)?,
        };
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
}
