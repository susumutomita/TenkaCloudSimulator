//! Forecast dataset definitions and the lists of everything stored. Imports,
//! predictors and forecasts are made by the domain crate.
mod state;
use crate::{
    attach::{Attachment, Hook, Input, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{Fault, Raw},
    references,
    store::{self, Row, read, write},
    value::Failure,
};
use rusqlite::{Connection, Transaction};
use std::collections::BTreeSet;

pub(crate) const HOOKS: &[Attachment] = &[
    ("forecast.CreateDataset.check", Hook::Check(dataset)),
    ("forecast.CreateDatasetGroup.check", Hook::Check(tags)),
    ("forecast.TagResource.check", Hook::Check(tags)),
    ("forecast.UntagResource.check", Hook::Check(untag)),
    ("forecast.DeleteDataset.checkDelete", Hook::Stored(unused)),
    (
        "forecast.Resources.datasetGroup.checkCreate",
        Hook::Stored(new_group),
    ),
    (
        "forecast.Resources.predictor.checkRef",
        Hook::Reference(near),
    ),
    (
        "forecast.Resources.forecast.checkRef",
        Hook::Reference(near),
    ),
    ("forecast.UpdateDatasetGroup.handle", Hook::Handle(update)),
    (
        "forecast.DescribeDatasetImportJob.handle",
        Hook::Handle(state::job),
    ),
    (
        "forecast.ListDatasetImportJobs.handle",
        Hook::Handle(state::list),
    ),
    ("forecast.ListPredictors.handle", Hook::Handle(state::list)),
    ("forecast.ListForecasts.handle", Hook::Handle(state::list)),
];

fn invalid(message: impl Into<String>) -> Failure {
    fault("validation", "InvalidInputException", message)
}
fn tags(input: &mut Fields) -> Result<(), Failure> {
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
fn untag(input: &mut Fields) -> Result<(), Failure> {
    if let Some(Raw::Array(keys))=input.get("TagKeys") && keys.iter().any(|v|matches!(v,Raw::String(s) if s.as_bytes().get(..4).is_some_and(|p|p.eq_ignore_ascii_case(b"aws:")))){
 return Err(invalid("Tag keys that start with aws: are reserved and cannot be removed."));
 }
    Ok(())
}
fn dataset(input: &mut Fields) -> Result<(), Failure> {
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

fn unused(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> references::Result<()> {
    let jobs: bool = tx
        .query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources
             WHERE service='forecast' AND region=? AND kind='datasetImportJob' AND parent=?)",
            [&row.region, &row.id],
            |r| r.get(0),
        )
        .map_err(store::Error::from)?;
    if jobs {
        return Err(fault(
            "dependents",
            "ResourceInUseException",
            "The dataset has dataset import jobs; delete them first.",
        )
        .into());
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
                    message: format!(
                        "The {} {arn} does not exist.",
                        match kind {
                            "datasetGroup" => "dataset group",
                            "datasetImportJob" => "dataset import job",
                            kind => kind,
                        }
                    ),
                },
                "ResourceNotFoundException",
            ))
        }
        Err(e) => Err(e),
    }
}
fn near(row: &Row, target: &Row) -> Result<(), Failure> {
    if row.region == target.region {
        return Ok(());
    }
    Err(fault(
        "notfound",
        "ResourceNotFoundException",
        format!("The resource {} does not exist in this Region.", target.arn),
    ))
}

fn members(fields: &Fields) -> Result<&[Raw], Failure> {
    match fields.get("DatasetArns") {
        None => Ok(&[]),
        Some(Raw::Array(v)) => Ok(v),
        _ => Err(invalid("Expected a list of dataset ARNs.")),
    }
}
fn new_group(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> references::Result<()> {
    check_group(tx, row)
}
fn check_group(db: &Connection, row: &Row) -> references::Result<()> {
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
            return Err(invalid(format!(
                "The dataset {arn} has domain {}, but the dataset group has domain {}.",
                text(&ds.document, "Domain"),
                text(&row.document, "Domain")
            ))
            .into());
        }
        let kind = text(&ds.document, "DatasetType");
        if !seen.insert(kind.to_owned()) {
            return Err(invalid(format!(
                "A dataset group holds at most one dataset of each type; {kind} appears twice."
            ))
            .into());
        }
    }
    Ok(())
}
fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> references::Result<Fields> {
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
fn the_catalog_alone_serves_metadata_and_stored_results() {
    let service = crate::load("forecast").unwrap().with_service_checks();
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
            "DeletePredictor",
            "DescribeForecast",
            "ListForecasts",
            "DeleteForecast",
            "TagResource",
            "UntagResource",
            "ListTagsForResource",
        ]
    );
}
