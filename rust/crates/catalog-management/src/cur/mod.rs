//! AWS Cost and Usage Reports: the report definitions and the delivery of one
//! usage snapshot to the local S3 with each definition that is put or changed.
mod delivery;
mod report;

use report::Plan;
use rusqlite::Transaction;
use tenka_sim_aws_catalog::{
    admit,
    attach::{self, Attachment, Checked, Hook, Input, refuse, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation, prepare,
    project::Projection,
    raw::{Fault, Raw},
    rds::clock,
    references::Result,
    store::{self, Row, write},
    value::Failure,
};

/// The functions serve each operation whole: the plan of the delivery comes
/// before the check that the declaration names.
pub(crate) const HOOKS: &[Attachment] = &[
    ("cur.PutReportDefinition", Hook::Handle(put)),
    ("cur.DescribeReportDefinitions", Hook::Handle(list)),
    ("cur.ModifyReportDefinition", Hook::Handle(modify)),
    ("cur.DeleteReportDefinition", Hook::Handle(delete)),
];

const KIND: &str = "reportDefinition";
const HOME: &str = "us-east-1";

pub(crate) fn invalid(message: impl Into<String>) -> Failure {
    Fault::invalid(message).into()
}

fn put(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, out: &mut Projection<'_, '_>) -> Result<Fields> {
    let (report, plan) = prepare(q)?;
    combination(report)?;
    let res = attach::resource(q, KIND)?;
    let (mut row, _) = prepare::create(q, res, 0)?;
    q.auth.target(&row.arn, None, None)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    plan.complete(&mut row.document, report);
    admit::insert(&tx, res, &mut row, None)?;
    finish(q, tx, &row, &plan, out)
}

fn modify(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (report, plan) = prepare(q)?;
    if text(report, "ReportName") != text(q.input, "ReportName") {
        return Err(refuse(
            "ValidationException",
            "A report definition cannot be renamed; ReportDefinition.ReportName must equal ReportName.",
        )
        .into());
    }
    combination(report)?;
    let res = attach::resource(q, KIND)?;
    let (row, _) = q.lookup(res)?;
    let mut row = prepare::update(q, res, row, None)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    plan.complete(&mut row.document, report);
    write::update_row(&tx, &row)?;
    finish(q, tx, &row, &plan, out)
}

/// The definition and its files become visible together or not at all.
fn finish(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: Transaction<'_>,
    row: &Row,
    plan: &Plan<'_>,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    delivery::deliver(q, &tx, row.seq, plan)?;
    let fields = out.output(row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(fields)
}

fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    if q.call.region != HOME {
        q.auth.authorize("*")?;
        retained(q, None)?;
    }
    attach::generic(q, input, out)
}

fn delete(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    if q.call.region != HOME {
        let arn = attach::arn(q, KIND, &q.identifier(attach::resource(q, KIND)?))?;
        q.auth.authorize(&arn)?;
        retained(q, Some(&arn))?;
    }
    attach::generic(q, input, out)
}

/// A state file of an earlier version may hold definitions of other Regions.
/// They stay readable and can be retired, but nothing is delivered there.
fn retained(q: &Lookup<'_, '_, '_, '_>, arn: Option<&str>) -> Result<()> {
    let found: bool = q
        .db
        .query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service='cur' AND region=?1 AND (?2 IS NULL OR arn=?2))",
            (&q.call.region, arn),
            |row| row.get(0),
        )
        .map_err(store::Error::from)?;
    if !found {
        return Err(invalid("The local CUR control plane is in us-east-1.").into());
    }
    Ok(())
}

/// Read the plan of the delivery. IAM answers before the request is judged.
fn prepare<'a>(q: &mut Lookup<'a, '_, '_, '_>) -> Result<(&'a Fields, Plan<'a>)> {
    if q.call.region != HOME {
        return Err(invalid("The local CUR delivery control plane is in us-east-1.").into());
    }
    let input = q.input;
    let Some(Raw::Object(report)) = input.get("ReportDefinition") else {
        return Err(tenka_sim_aws_catalog::authorize::internal().into());
    };
    let arn = attach::arn(q, KIND, text(report, "ReportName"))?;
    q.auth.authorize(&arn)?;
    if matches!(input.get("Tags"), Some(Raw::Array(tags)) if !tags.is_empty()) {
        q.auth.action("cur:TagResource", &arn)?;
    }
    let plan = Plan::read(report, clock(q.env.now))?;
    q.auth.action("s3:ListAllMyBuckets", "*")?;
    q.auth.action(
        "s3:GetBucketLocation",
        &format!("arn:aws:s3:::{}", plan.bucket),
    )?;
    Ok((report, plan))
}

/// The documented combinations of format, compression and artifacts.
fn combination(report: &Fields) -> Checked {
    let wrong = |message: String| Err(refuse("ValidationException", message));
    for member in ["ReportStatus", "BillingViewArn"] {
        if report.contains_key(member) {
            return wrong(format!("{member} is not supported by the simulator."));
        }
    }
    let format = text(report, "Format");
    if (format == "Parquet") != (text(report, "Compression") == "Parquet") {
        return wrong(
            "Parquet reports use Parquet compression; textORcsv reports use ZIP or GZIP compression."
                .into(),
        );
    }
    Ok(())
}

#[cfg(test)]
mod tests;
