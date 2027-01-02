//! The registered operations of AWS App Runner. Creating, updating, resuming
//! and deploying a service wait for the worker that runs its container, so a
//! service can only be read, paused and deleted here.
use super::{Error, associated, check_delete, check_scaling, check_tags, rules, service::Services};
use rusqlite::Transaction;
use serde_json::Value;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, Plain, Viewed},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    store::Row,
    value::Failure,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "apprunner.CreateAutoScalingConfiguration.check",
        Hook::Check(|input| checked(input, check_scaling)),
    ),
    (
        "apprunner.CreateObservabilityConfiguration.check",
        Hook::Check(tags),
    ),
    ("apprunner.CreateConnection.check", Hook::Check(tags)),
    ("apprunner.CreateVpcConnector.check", Hook::Check(tags)),
    ("apprunner.TagResource.check", Hook::Check(tags)),
    (
        "apprunner.DeleteAutoScalingConfiguration.checkInUse",
        Hook::Stored(unused),
    ),
    (
        "apprunner.DeleteObservabilityConfiguration.checkInUse",
        Hook::Stored(unused),
    ),
    (
        "apprunner.DeleteVpcConnector.checkInUse",
        Hook::Stored(unused),
    ),
    (
        "apprunner.Resources.autoScalingConfiguration",
        Hook::View(association),
    ),
    ("apprunner.Resources.service.gone", Hook::Gone(gone)),
    ("apprunner.ListServices.handle", Hook::Handle(serve)),
    ("apprunner.DescribeService.handle", Hook::Handle(serve)),
    ("apprunner.ListOperations.handle", Hook::Handle(serve)),
    ("apprunner.PauseService.handle", Hook::Handle(serve)),
    ("apprunner.DeleteService.handle", Hook::Handle(serve)),
];

fn milliseconds(now: OffsetDateTime) -> i64 {
    (now.unix_timestamp_nanos() / 1_000_000) as i64
}

fn refused(error: Error) -> Failure {
    refusal(error).unwrap_or_else(attach::internal)
}

fn checked(input: &Fields, check: fn(&Value) -> std::result::Result<(), Error>) -> Checked {
    let input = attach::plain(input).map_err(|_| attach::internal())?;
    check(&input).map_err(refused)
}

fn tags(input: &mut Fields) -> Checked {
    checked(input, check_tags)
}

fn unused(q: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, row: &mut Row) -> Result<()> {
    check_delete(tx, &row.region, &row.arn, milliseconds(q.env.now)).map_err(refused)?;
    Ok(())
}

/// Only a read or a list tells whether a service uses the configuration.
fn association(viewed: &Viewed<'_>, document: &mut Fields) -> Checked {
    if matches!(viewed.answer, "read" | "list") {
        let (row, now) = (viewed.row, milliseconds(viewed.now));
        let used = associated(viewed.db, &row.region, &row.arn, now).map_err(refused)?;
        document.insert("HasAssociatedService".into(), Raw::Bool(used));
    }
    Ok(())
}

fn gone(q: &mut Lookup<'_, '_, '_, '_>, row: &Row) -> Result<bool> {
    let cutoff = milliseconds(q.env.now).saturating_sub(rules::WINDOW_MS);
    Ok(q.db
        .query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_apprunner_operations
              WHERE service_arn=? AND type='DELETE_SERVICE' AND started_ms<=?)",
            (&row.arn, cutoff),
            |r| r.get(0),
        )
        .map_err(tenka_sim_aws_catalog::store::Error::from)?)
}

fn serve(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = attach::issue(q, "uuid")?;
    attach::plainly(q, input, |call| run(call, &id), refusal)
}

fn run(call: &Plain<'_, '_>, id: &str) -> std::result::Result<Value, Error> {
    let now = OffsetDateTime::parse(call.now, &Rfc3339).map_err(|_| Error::Storage)?;
    let services = Services {
        db: call.tx,
        region: call.region,
        account: call.account,
        now_ms: milliseconds(now),
    };
    let arn = || call.input["ServiceArn"].as_str().ok_or(Error::Storage);
    match call.operation {
        "ListServices" => services.list(call.input, call.allow),
        "DescribeService" => services.describe(arn()?, call.allow),
        "ListOperations" => services.operations(call.input, call.allow),
        operation => services.transition(operation, arn()?, id, call.allow),
    }
}

fn refusal(error: Error) -> Option<Failure> {
    Some(match error {
        Error::InvalidRequest(message) => attach::fault("validation", "", message),
        Error::InvalidSize(message) | Error::InvalidConfiguration(message) => {
            attach::fault("validation", "", message)
        }
        Error::InvalidState(message) => attach::refuse("InvalidStateException", message),
        Error::ServiceQuota => attach::fault(
            "limit",
            "",
            "The quota of App Runner services in this Region is used up.",
        ),
        Error::TooManyTags => {
            attach::fault("validation", "", "A service can have at most 50 tags.")
        }
        Error::MissingService => attach::missing("The App Runner service does not exist."),
        Error::Denied | Error::Storage => return None,
    })
}
