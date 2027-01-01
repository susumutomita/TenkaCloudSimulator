//! Amazon Personalize with the one recipe whose definition is a plain count:
//! the most popular items are those with interactions of the most users. An
//! import, a training and a deployment are complete when their call returns.
mod campaigns;
mod imports;
mod interactions;
mod runtime;
mod versions;

use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, fault, refuse},
    lookup::Lookup,
    references::Result,
    store::{Row, read},
    value::Failure,
};

/// The service that owns the rows, also for the runtime.
const MODEL: &str = "personalize";

pub const HOOKS: &[Attachment] = &[
    (
        "personalize.CreateDatasetImportJob.check",
        Hook::Check(imports::check),
    ),
    (
        "personalize.CreateDatasetImportJob.handle",
        Hook::Handle(imports::create),
    ),
    (
        "personalize.CreateSolutionVersion.handle",
        Hook::Handle(versions::create),
    ),
    (
        "personalize.CreateCampaign.check",
        Hook::Check(campaigns::check),
    ),
    (
        "personalize.CreateCampaign.handle",
        Hook::Handle(campaigns::create),
    ),
    (
        "personalize.UpdateCampaign.check",
        Hook::Check(campaigns::check),
    ),
    (
        "personalize.UpdateCampaign.handle",
        Hook::Handle(campaigns::update),
    ),
];

pub const RUNTIME: &[Attachment] = &[
    (
        "personalize-runtime.GetRecommendations.check",
        Hook::Check(runtime::check),
    ),
    (
        "personalize-runtime.GetRecommendations.handle",
        Hook::Handle(runtime::recommend),
    ),
];

fn invalid(message: impl Into<String>) -> Failure {
    refuse("InvalidInputException", message)
}

fn limit(message: String) -> Failure {
    fault("limit", "LimitExceededException", message)
}

/// How many rows of a kind belong to one owner, for a limit of that owner.
fn count(
    tx: &rusqlite::Connection,
    region: &str,
    kind: &str,
    belongs: impl Fn(&Row) -> bool,
) -> Result<usize> {
    let rows = read::list(tx, MODEL, region, kind, "")?;
    Ok(rows.iter().filter(|row| belongs(row)).count())
}

/// A new resource of this service, without its document.
fn row(region: &str, kind: &str, name: &str, arn: &str) -> Row {
    Row {
        service: MODEL.into(),
        region: region.into(),
        kind: kind.into(),
        id: name.into(),
        name: name.into(),
        arn: arn.into(),
        ..Row::default()
    }
}

/// The ARN of the solution that a version ARN of this Region belongs to.
fn solution_of(q: &Lookup<'_, '_, '_, '_>, version: &str) -> Result<Option<String>> {
    let prefix = attach::arn(q, "solution", "")?;
    let Some((name, _)) = version
        .strip_prefix(&prefix)
        .and_then(|rest| rest.split_once('/'))
    else {
        return Ok(None);
    };
    let named = name.len() <= 63
        && name.starts_with(|c: char| c.is_ascii_alphanumeric())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"-_".contains(&b));
    Ok(named.then(|| format!("{prefix}{name}")))
}

fn no_control(member: &str, value: &str) -> std::result::Result<(), Failure> {
    if value.chars().any(char::is_control) {
        return Err(invalid(format!(
            "{member} must not contain control characters."
        )));
    }
    Ok(())
}
