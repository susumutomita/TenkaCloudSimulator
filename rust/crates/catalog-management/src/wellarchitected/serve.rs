//! The registered operations of the AWS Well-Architected Tool.
use super::{Context, Fault};
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, Plain, refuse, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{Fault as RawFault, Raw},
    references::Result,
    store::Row,
    value::{Failure, stamp},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) const HOOKS: &[Attachment] = &[
    ("wellarchitected.ImportLens.handle", Hook::Handle(lens)),
    (
        "wellarchitected.CreateLensVersion.handle",
        Hook::Handle(lens),
    ),
    ("wellarchitected.GetLens.handle", Hook::Handle(lens)),
    ("wellarchitected.ListLenses.handle", Hook::Handle(lens)),
    ("wellarchitected.DeleteLens.handle", Hook::Handle(lens)),
    (
        "wellarchitected.AssociateLenses.handle",
        Hook::Handle(serve),
    ),
    (
        "wellarchitected.DisassociateLenses.handle",
        Hook::Handle(serve),
    ),
    ("wellarchitected.GetLensReview.handle", Hook::Handle(serve)),
    (
        "wellarchitected.ListLensReviews.handle",
        Hook::Handle(serve),
    ),
    ("wellarchitected.GetAnswer.handle", Hook::Handle(serve)),
    ("wellarchitected.UpdateAnswer.handle", Hook::Handle(serve)),
    ("wellarchitected.ListAnswers.handle", Hook::Handle(serve)),
    (
        "wellarchitected.CreateMilestone.handle",
        Hook::Handle(serve),
    ),
    ("wellarchitected.GetMilestone.handle", Hook::Handle(serve)),
    ("wellarchitected.ListMilestones.handle", Hook::Handle(serve)),
    (
        "wellarchitected.CreateWorkload.check",
        Hook::Check(integrations),
    ),
    (
        "wellarchitected.UpdateWorkload.check",
        Hook::Check(integrations),
    ),
    (
        "wellarchitected.UpdateGlobalSettings.check",
        Hook::Check(standalone),
    ),
    ("wellarchitected.CreateWorkload", Hook::Stored(created)),
];

/// The lenses of a new workload, in the transaction that stores it.
fn created(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &rusqlite::Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    let context = Context {
        partition: "aws",
        account: q.env.account,
        region: &q.call.region,
        principal: q.call.principal,
        now_rfc3339: &stamp::format(q.env.now),
        now_seconds: q.env.now.unix_timestamp(),
        page_key: &[0; 32],
    };
    super::created(tx, &context, &row.id, &row.arn)
        .map_err(|fault| refusal(&fault).unwrap_or_else(internal).into())
}

fn serve(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    attach::plainly(
        q,
        input,
        |call| {
            super::execute(
                call.tx,
                &context(call)?,
                call.operation,
                call.input,
                call.allow,
            )
        },
        |fault| refusal(&fault),
    )
}

fn lens(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = attach::issue(q, "hex:32")?;
    attach::plainly(
        q,
        input,
        |call| {
            super::lens(
                call.tx,
                &context(call)?,
                call.operation,
                call.input,
                &id,
                call.allow,
            )
        },
        |fault| refusal(&fault),
    )
}

fn context<'a>(call: &'a Plain<'_, '_>) -> std::result::Result<Context<'a>, Fault> {
    Ok(Context {
        partition: "aws",
        account: call.account,
        region: call.region,
        principal: call.principal,
        now_rfc3339: call.now,
        now_seconds: OffsetDateTime::parse(call.now, &Rfc3339)
            .map_err(|_| Fault::Storage)?
            .unix_timestamp(),
        page_key: &call.operator.key,
    })
}

fn refusal(fault: &Fault) -> Option<Failure> {
    Some(match *fault {
        Fault::Invalid => RawFault::invalid(
            "Use the values that this resource of the Well-Architected Tool supports.",
        )
        .into(),
        Fault::Missing => refuse(
            "ResourceNotFoundException",
            "The workload, lens, question or milestone does not exist.",
        ),
        Fault::Conflict => refuse(
            "ConflictException",
            "The name, the token or the state of the resource conflicts with the request.",
        ),
        Fault::Limit => limit("The request passes a local limit of the Well-Architected Tool."),
        Fault::Refused("notfound", message) => refuse("ResourceNotFoundException", message),
        Fault::Refused("conflict", message) => refuse("ConflictException", message),
        Fault::Refused("limit", message) => limit(message),
        Fault::Refused(_, message) => RawFault::invalid(message).into(),
        Fault::Denied | Fault::Storage | Fault::Unsupported => return None,
    })
}

fn limit(message: &str) -> Failure {
    RawFault {
        kind: "limit".into(),
        message: message.into(),
    }
    .into()
}

const JIRA: &str =
    "Jira integration contacts an external system and is not supported by the simulator.";

/// Jira and Trusted Advisor are systems outside the simulator.
fn integrations(input: &mut Fields) -> Checked {
    if input.contains_key("JiraConfiguration") {
        return Err(refuse("ValidationException", JIRA));
    }
    if let Some(Raw::Object(config)) = input.get("DiscoveryConfig")
        && text(config, "TrustedAdvisorIntegrationStatus") == "ENABLED"
    {
        return Err(refuse(
            "ValidationException",
            "Trusted Advisor discovery is not performed by the simulator.",
        ));
    }
    Ok(())
}

fn standalone(input: &mut Fields) -> Checked {
    if input.contains_key("JiraConfiguration") {
        return Err(refuse("ValidationException", JIRA));
    }
    if ["OrganizationSharingStatus", "DiscoveryIntegrationStatus"]
        .iter()
        .any(|member| text(input, member) == "ENABLED")
    {
        return Err(refuse(
            "ValidationException",
            "Organization sharing and discovery integration need AWS Organizations and Trusted Advisor, which the simulator does not provide.",
        ));
    }
    Ok(())
}
