//! Forecast dataset definitions and persisted state. Never read objects or run predictors.
pub(crate) mod state;
use crate::{
    Service,
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    raw::{Fault, Raw},
    references,
    store::{self, Row, read, write},
    value::Failure,
};
use rusqlite::Connection;
use serde_json::Value;
use std::collections::BTreeSet;

fn invalid(msg: impl Into<String>) -> Failure {
    Failure {
        fields: Fields::new(),
        fault: Fault::invalid(msg),
        code: Some("InvalidInputException".into()),
    }
}
fn text<'a>(fields: &'a Fields, key: &str) -> &'a str {
    match fields.get(key) {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}
pub(crate) fn tags(input: &Fields) -> Result<(), Failure> {
    if let Some(Raw::Array(tags)) = input.get("Tags") {
        for tag in tags {
            if let Raw::Object(t) = tag
                && text(t, "Key")
                    .as_bytes()
                    .get(..4)
                    .is_some_and(|k| k.eq_ignore_ascii_case(b"aws:"))
            {
                return Err(invalid(
                    "Tag keys must not start with aws:, which is reserved.",
                ));
            }
        }
    }
    Ok(())
}
pub(crate) fn untag(input: &Fields) -> Result<(), Failure> {
    if let Some(Raw::Array(keys))=input.get("TagKeys") && keys.iter().any(|v|matches!(v,Raw::String(s) if s.as_bytes().get(..4).is_some_and(|p|p.eq_ignore_ascii_case(b"aws:")))){
 return Err(invalid("Tag keys that start with aws: are reserved and cannot be removed."));
 }
    Ok(())
}
pub(crate) fn tag_spec(model: &str, spec: &Value) -> bool {
    if model != "forecast" || spec["Lookup"] != "ResourceArn" {
        return false;
    }
    let Some(m) = spec.as_object() else {
        return false;
    };
    match spec["Name"].as_str() {
        Some("TagResource") => {
            m.len() == 4 && spec["Kind"] == "tag" && spec["Check"] == "forecast.TagResource.check"
        }
        Some("UntagResource") => {
            m.len() == 4
                && spec["Kind"] == "untag"
                && spec["Check"] == "forecast.UntagResource.check"
        }
        Some("ListTagsForResource") => m.len() == 3 && spec["Kind"] == "list-tags",
        _ => false,
    }
}
// Tag lookup authorizes the ARN and checks its Region. Only the known
// create and reference callbacks are irrelevant to this operation.
pub(crate) fn tag_resource(service: &Service, res: &Value) -> bool {
    if service.definition().model != "forecast" || res.get("ParentService").is_some() {
        return false;
    }
    let (key, value) = match res["Kind"].as_str() {
        Some("datasetGroup") => ("CheckCreate", "forecast.Resources.datasetGroup.checkCreate"),
        Some("predictor") => ("CheckRef", "forecast.Resources.predictor.checkRef"),
        Some("forecast") => ("CheckRef", "forecast.Resources.forecast.checkRef"),
        _ => return false,
    };
    res[key] == value
        && res
            .as_object()
            .is_some_and(|m| m.iter().all(|(k, v)| k == key || !service.is_callback(v)))
}
pub(crate) fn dataset(input: &Fields) -> Result<(), Failure> {
    if text(input, "DatasetType") == "RELATED_TIME_SERIES" && !input.contains_key("DataFrequency") {
        return Err(invalid(
            "DataFrequency is required for RELATED_TIME_SERIES datasets.",
        ));
    }
    if input.contains_key("EncryptionConfig") {
        return Err(invalid(
            "EncryptionConfig is not supported: the simulator stores no encrypted data and uses no KMS key.",
        ));
    }
    if let Some(Raw::String(f)) = input.get("DataFrequency") {
        let unit = f.trim_start_matches(|c: char| c.is_ascii_digit());
        let digits = &f[..f.len() - unit.len()];
        let max = match unit {
            "min" => 59,
            "H" => 23,
            "D" => 6,
            "W" => 4,
            "M" => 11,
            "Y" => 1,
            _ => 0,
        };
        // The effective model validates the spelling. Apply the unit-specific range here.
        if max == 0
            || (digits.is_empty() && unit == "min")
            || (!digits.is_empty() && !digits.parse::<u8>().is_ok_and(|n| (1..=max).contains(&n)))
        {
            return Err(invalid(format!(
                "DataFrequency {f} is outside the valid range of its unit: min 1-59, H 1-23, D 1-6, W 1-4, M 1-11, Y 1."
            )));
        }
    }
    tags(input)
}

pub(crate) fn update_spec(model: &str, name: &str, spec: &Value) -> bool {
    model == "forecast"
        && name == "UpdateDatasetGroup"
        && spec["Name"] == name
        && spec["Kind"] == "native"
        && spec["Handle"] == "forecast.UpdateDatasetGroup.handle"
        && spec.as_object().is_some_and(|a| a.len() == 3)
}
pub(crate) fn delete_spec(model: &str, spec: &Value) -> bool {
    model == "forecast"
        && spec["Name"] == "DeleteDataset"
        && spec["Kind"] == "delete"
        && spec["Resource"] == "dataset"
        && spec["Lookup"] == "DatasetArn"
        && spec["CheckDelete"] == "forecast.DeleteDataset.checkDelete"
        && spec.as_object().is_some_and(|a| a.len() == 5)
}
// Group deletion traverses reverse references from predictors and forecasts.
// These hooks validate writes to those resources, never reads of their references.
// The removal transaction still checks references before deleting the group.
pub(crate) fn group_resource(service: &Service, spec: &Value, res: &Value) -> bool {
    if service.definition().model != "forecast"
        || spec["Resource"] != "datasetGroup"
        || res.get("ParentService").is_some()
    {
        return false;
    }
    let callback = if res["Kind"] == "datasetGroup"
        && matches!(
            spec["Name"].as_str(),
            Some(
                "CreateDatasetGroup"
                    | "DescribeDatasetGroup"
                    | "ListDatasetGroups"
                    | "DeleteDatasetGroup"
            )
        ) {
        ("CheckCreate", "forecast.Resources.datasetGroup.checkCreate")
    } else if spec["Name"] == "DeleteDatasetGroup"
        && res["Kind"] == "predictor"
        && res["Refs"]["InputDataConfig.DatasetGroupArn"] == "datasetGroup"
    {
        ("CheckRef", "forecast.Resources.predictor.checkRef")
    } else if spec["Name"] == "DeleteDatasetGroup"
        && res["Kind"] == "forecast"
        && res["Refs"]["PredictorArn"] == "predictor"
    {
        ("CheckRef", "forecast.Resources.forecast.checkRef")
    } else {
        return false;
    };
    res[callback.0] == callback.1
        && res.as_object().is_some_and(|m| {
            m.iter()
                .all(|(k, v)| k == callback.0 || !service.is_callback(v))
        })
}
pub(crate) fn unused(db: &Connection, row: &Row) -> store::Result<()> {
    let jobs: bool = db.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources
         WHERE service='forecast' AND region=? AND kind='datasetImportJob' AND parent=?)",
        [&row.region, &row.id],
        |r| r.get(0),
    )?;
    if jobs {
        return Err(store::Error::Modeled(
            Fault {
                kind: "dependents".into(),
                message: "The dataset has dataset import jobs; delete them first.".into(),
            },
            "ResourceInUseException",
        ));
    }
    Ok(())
}
fn load(db: &Connection, region: &str, kind: &str, arn: &str) -> store::Result<Row> {
    match read::find_arn(db, "forecast", arn) {
        Ok(r) if r.region == region && r.kind == kind => Ok(r),
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(store::Error::Modeled(
                Fault {
                    kind: "notfound".into(),
                    message: format!("The {kind} {arn} does not exist."),
                },
                "ResourceNotFoundException",
            ))
        }
        Err(e) => Err(e),
    }
}
fn members(fields: &Fields) -> Result<&[Raw], Failure> {
    match fields.get("DatasetArns") {
        None => Ok(&[]),
        Some(Raw::Array(v)) => Ok(v),
        _ => Err(invalid("Expected a list of dataset ARNs.")),
    }
}
pub(crate) fn check_group(db: &Connection, row: &Row) -> references::Result<()> {
    let arns = members(&row.document)?;
    if arns.len() > 3 {
        return Err(
            invalid("A dataset group holds at most 3 datasets, one of each dataset type.").into(),
        );
    }
    let mut seen = BTreeSet::new();
    for item in arns {
        let Raw::String(arn) = item else {
            return Err(invalid("Expected a dataset ARN.").into());
        };
        let ds = load(db, &row.region, "dataset", arn)?;
        if text(&ds.document, "Domain") != text(&row.document, "Domain") {
            return Err(invalid("The dataset and dataset group must have the same domain.").into());
        }
        if !seen.insert(text(&ds.document, "DatasetType").to_owned()) {
            return Err(invalid("A dataset group holds at most one dataset of each type.").into());
        }
    }
    Ok(())
}
pub(crate) fn update(q: &mut Lookup<'_, '_, '_, '_>) -> references::Result<Fields> {
    let arn = text(q.input, "DatasetGroupArn");
    q.auth.authorize(arn)?;
    let arns = members(q.input)?;
    for item in arns {
        let Raw::String(a) = item else {
            return Err(invalid("Expected a dataset ARN.").into());
        };
        q.auth.authorize(a)?;
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut row = load(&tx, &q.call.region, "datasetGroup", arn)?;
    row.document
        .insert("DatasetArns".into(), Raw::Array(arns.to_vec()));
    check_group(&tx, &row)?;
    let now = q
        .env
        .now
        .format(&time::format_description::well_known::Rfc3339)
        .map_err(|_| store::Error::Invalid("Forecast timestamp"))?;
    row.document
        .insert("LastModificationTime".into(), Raw::String(now));
    write::update_row(&tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

#[cfg(all(test, any(feature = "all-services", feature = "service-forecast")))]
#[test]
fn metadata_operations_include_cleanup_and_existing_state_only() {
    let service = crate::load("forecast").unwrap();
    let (enabled, _) = crate::describe::advertised(&service);
    assert_eq!(
        enabled,
        [
            "CreateDataset",
            "DescribeDataset",
            "ListDatasets",
            "DeleteDataset",
            "CreateDatasetGroup",
            "DescribeDatasetGroup",
            "ListDatasetGroups",
            "UpdateDatasetGroup",
            "DeleteDatasetGroup",
            "DescribeDatasetImportJob",
            "ListDatasetImportJobs",
            "DescribePredictor",
            "ListPredictors",
            "DescribeForecast",
            "ListForecasts",
            "TagResource",
            "UntagResource",
            "ListTagsForResource",
        ]
    );
}
