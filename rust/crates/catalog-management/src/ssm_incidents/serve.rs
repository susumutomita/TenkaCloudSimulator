//! The registered operations of Incident Manager: the replication set and
//! the records that exist. Nothing starts an incident yet.
use super::{Catalog, Error, Request};
use rusqlite::Transaction;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, fault, refuse, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    store::write,
    value::Failure,
};
use tenka_sim_rules::aws::REGIONS;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) const HOOKS: &[Attachment] = &[
    ("ssm-incidents.TagResource.check", Hook::Check(taggable)),
    ("ssm-incidents.UntagResource.check", Hook::Check(taggable)),
    (
        "ssm-incidents.ListTagsForResource.check",
        Hook::Check(taggable),
    ),
    (
        "ssm-incidents.CreateReplicationSet.handle",
        Hook::Handle(serve),
    ),
    (
        "ssm-incidents.GetReplicationSet.handle",
        Hook::Handle(serve),
    ),
    (
        "ssm-incidents.ListReplicationSets.handle",
        Hook::Handle(serve),
    ),
    (
        "ssm-incidents.UpdateReplicationSet.handle",
        Hook::Handle(serve),
    ),
    (
        "ssm-incidents.UpdateDeletionProtection.handle",
        Hook::Handle(serve),
    ),
    (
        "ssm-incidents.GetIncidentRecord.handle",
        Hook::Handle(serve),
    ),
    (
        "ssm-incidents.UpdateIncidentRecord.handle",
        Hook::Handle(serve),
    ),
    (
        "ssm-incidents.DeleteIncidentRecord.handle",
        Hook::Handle(serve),
    ),
    ("ssm-incidents.GetTimelineEvent.handle", Hook::Handle(serve)),
];

struct Shared(i64);
impl Catalog for Shared {
    fn event_time_ms(&self) -> i64 {
        self.0
    }
    fn next_sequence(&self, tx: &Transaction<'_>) -> super::Result<i64> {
        write::next_seq(tx).map_err(|_| Error::InternalServerException)
    }
    fn within_budget(&self, tx: &Transaction<'_>) -> super::Result<()> {
        write::within_budget(tx).map_err(|error| match error {
            tenka_sim_aws_catalog::store::Error::Database(_) => Error::InternalServerException,
            _ => Error::ServiceQuotaExceededException,
        })
    }
}

fn serve(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = attach::issue(q, "uuid")?;
    attach::plainly(
        q,
        input,
        |call| {
            let now = OffsetDateTime::parse(call.now, &Rfc3339)
                .map_err(|_| Error::InternalServerException)?;
            let now_ms = (now.unix_timestamp_nanos() / 1_000_000) as i64;
            Request {
                account: call.account,
                principal: call.principal,
                regions: REGIONS,
                now_ms,
                catalog: &Shared(now_ms),
                allowed: call.allow,
            }
            .run(call.tx, call.operation, call.input, || Ok(id))
        },
        refusal,
    )
}

/// The ARNs of timeline events, related items and kept attempts are internal.
fn taggable(input: &mut Fields) -> Checked {
    let arn = text(input, "resourceArn");
    let internal = [
        "/timeline-event/",
        "/related-item/",
        "/notification/",
        ":alarm-action/",
    ];
    if internal.iter().any(|part| arn.contains(part)) {
        return Err(refuse(
            "ValidationException",
            "Only response plans, replication sets and incident records carry tags.",
        ));
    }
    Ok(())
}

fn refusal(error: Error) -> Option<Failure> {
    Some(match error {
        Error::AccessDeniedException | Error::InternalServerException => return None,
        Error::ValidationException => refuse(
            "ValidationException",
            "One or more parameters have a value that Incident Manager does not accept together.",
        ),
        Error::ResourceNotFoundException => fault(
            "notfound",
            "",
            "The replication set, incident or timeline event does not exist.",
        ),
        Error::ConflictException => fault(
            "conflict",
            "",
            "The state of the resource or the client token does not allow this request.",
        ),
        Error::ServiceQuotaExceededException => fault(
            "limit",
            "",
            "An account has at most one replication set, and the simulator limits what it stores.",
        ),
        Error::UnknownOperationException => fault(
            "unsupported",
            "",
            "The simulator does not implement this operation.",
        ),
    })
}
