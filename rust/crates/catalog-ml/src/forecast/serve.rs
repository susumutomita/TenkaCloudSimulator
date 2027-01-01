//! The registered operations of Amazon Forecast that read or compute data.
//! The catalog itself serves the datasets, their groups, and every list.
use super::{Fault, generate, input, jobs, query, training};
use rusqlite::Transaction;
use serde_json::Value;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, Plain, fault},
    authorize::{Checks, internal},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    store::Row,
    value::Failure,
};

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "forecast.CreateDatasetImportJob.handle",
        Hook::Handle(serve),
    ),
    (
        "forecast.DeleteDatasetImportJob.handle",
        Hook::Handle(serve),
    ),
    ("forecast.CreatePredictor.check", Hook::Check(predictor)),
    (
        "forecast.CreatePredictor.authorizeResource",
        Hook::Target(group),
    ),
    ("forecast.CreatePredictor.record", Hook::Stored(train)),
    ("forecast.CreateForecast.check", Hook::Check(forecast)),
    (
        "forecast.CreateForecast.authorizeResource",
        Hook::Target(source),
    ),
    ("forecast.CreateForecast.record", Hook::Stored(compute)),
];
pub(crate) const QUERY: &[Attachment] = &[("forecastquery.QueryForecast", Hook::Handle(serve))];

fn refused(error: Fault) -> Option<Failure> {
    let Fault::Refused(code, message) = error else {
        return None;
    };
    let kind = match code {
        "ResourceNotFoundException" => "notfound",
        "ResourceAlreadyExistsException" => "conflict",
        "LimitExceededException" => "limit",
        _ => "validation",
    };
    Some(fault(kind, code, message))
}
fn failed(error: Fault) -> Failure {
    refused(error).unwrap_or_else(internal)
}

fn serve(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    attach::plainly(q, input, run, refused)
}

fn run(call: &Plain<'_, '_>) -> super::Result<Value> {
    match call.operation {
        "QueryForecast" => query(call.tx, call.region, call.input, call.allow),
        "DeleteDatasetImportJob" => {
            let arn = call.input["DatasetImportJobArn"].as_str();
            jobs::delete(call.tx, call.region, arn.unwrap_or_default(), call.allow)
        }
        "CreateDatasetImportJob" => {
            let scope = jobs::Scope {
                region: call.region,
                account: call.account,
                now: call.now,
            };
            jobs::create(call.tx, &scope, call.input, call.allow, |role, path| {
                object(call, role, path)
            })
        }
        _ => Err(Fault::Storage),
    }
}

/// Read the object of an import with the policy of its role.
fn object(call: &Plain<'_, '_>, role: &str, path: &str) -> super::Result<jobs::Source> {
    let (bucket, key) = input::object(path).ok_or(Fault::Storage)?;
    let Some(may) = call
        .platform
        .service_role(call.tx, role, "forecast.amazonaws.com")
        .map_err(|_| Fault::Storage)?
    else {
        return Ok(jobs::Source::Untrusted);
    };
    if !may("s3:GetObject", &format!("arn:aws:s3:::{bucket}/{key}")) {
        return Ok(jobs::Source::Denied);
    }
    let data = call
        .platform
        .object(call.tx, call.region, bucket, key, 1 << 20)
        .map_err(|_| Fault::Storage)?;
    Ok(data.map_or(jobs::Source::Missing, jobs::Source::Bytes))
}

fn predictor(fields: &mut Fields) -> Checked {
    checked(fields, input::predictor)
}
fn forecast(fields: &mut Fields) -> Checked {
    checked(fields, input::forecast)
}
fn checked(fields: &Fields, check: fn(&Value) -> super::Result<()>) -> Checked {
    let input = attach::plain(fields).map_err(|_| internal())?;
    check(&input).map_err(failed)
}

/// A creation is authorized on the resource that it is made from.
fn group(checks: &Checks<'_>, _: &str) -> String {
    match checks.input().get("InputDataConfig") {
        Some(Raw::Object(config)) => attach::text(config, "DatasetGroupArn").into(),
        _ => String::new(),
    }
}
fn source(checks: &Checks<'_>, _: &str) -> String {
    attach::text(checks.input(), "PredictorArn").into()
}

type Record = fn(&Transaction<'_>, &str, &str, &mut Value) -> super::Result<()>;

fn train(q: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, row: &mut Row) -> Result<()> {
    record(q, tx, row, training::train)
}
fn compute(q: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, row: &mut Row) -> Result<()> {
    record(q, tx, row, generate)
}
fn record(
    _: &Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
    run: Record,
) -> Result<()> {
    let mut document = attach::plain(&row.document)?;
    run(tx, &row.region, &row.arn, &mut document).map_err(failed)?;
    row.document = attach::document(&document)?;
    Ok(())
}
