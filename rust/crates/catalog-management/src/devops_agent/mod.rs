//! AWS DevOps Agent: agent spaces with their assets, triggers and backlog
//! tasks. No model and no agent runs here. A task can ask for one local alarm
//! to be investigated, and uploaded files are only kept.
mod assets;
mod files;
mod frontmatter;
mod investigations;
mod tasks;
#[cfg(test)]
mod tests;
mod triggers;
mod types;
mod upload;

use tenka_sim_aws_catalog::{
    agent_records::{self, tagged},
    attach::{self, Attachment, Checked, Hook, Input, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{Fault, Raw, encode},
    references::Result,
    store::Row,
    value::{Failure, stamp},
};
use time::{Date, OffsetDateTime};

const MODEL: &str = "devops-agent";
const SPACE: &str = "agentSpace";
const ASSET: &str = "asset";
const TRIGGER: &str = "trigger";
const TASK: &str = "backlogTask";

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "devops-agent.preflight",
        Hook::Preflight(investigations::preflight),
    ),
    ("devops-agent.CreateAgentSpace.check", Hook::Check(space)),
    ("devops-agent.TagResource.check", Hook::Check(tagged)),
    ("devops-agent.UntagResource.check", Hook::Check(tagged)),
    (
        "devops-agent.ListTagsForResource.check",
        Hook::Check(tagged),
    ),
    (
        "devops-agent.ListAssetTypes.handle",
        Hook::Handle(assets::kinds),
    ),
    (
        "devops-agent.CreateAsset.handle",
        Hook::Handle(assets::create),
    ),
    ("devops-agent.GetAsset.handle", Hook::Handle(assets::get)),
    ("devops-agent.ListAssets.keep", Hook::Keep(updated)),
    (
        "devops-agent.UpdateAsset.handle",
        Hook::Handle(assets::update),
    ),
    (
        "devops-agent.DeleteAsset.checkDelete",
        Hook::Stored(assets::unused),
    ),
    (
        "devops-agent.DeleteAsset.record",
        Hook::Stored(assets::forget),
    ),
    (
        "devops-agent.ListAssetVersions.handle",
        Hook::Handle(assets::list_versions),
    ),
    (
        "devops-agent.GetAssetContent.handle",
        Hook::Handle(assets::get_content),
    ),
    (
        "devops-agent.CreateAssetFile.handle",
        Hook::Handle(assets::create_file),
    ),
    (
        "devops-agent.GetAssetFile.handle",
        Hook::Handle(assets::get_file),
    ),
    (
        "devops-agent.ListAssetFiles.handle",
        Hook::Handle(assets::list_files),
    ),
    (
        "devops-agent.UpdateAssetFile.handle",
        Hook::Handle(assets::update_file),
    ),
    (
        "devops-agent.DeleteAssetFile.handle",
        Hook::Handle(assets::delete_file),
    ),
    (
        "devops-agent.CreateTrigger.check",
        Hook::Check(triggers::check),
    ),
    (
        "devops-agent.UpdateTrigger.check",
        Hook::Check(triggers::paused),
    ),
    (
        "devops-agent.Resources.trigger.checkCreate",
        Hook::Stored(triggers::known),
    ),
    (
        "devops-agent.Resources.trigger.initDocument",
        Hook::Document(triggers::derive),
    ),
    (
        "devops-agent.CreateBacklogTask.check",
        Hook::Check(tasks::check),
    ),
    (
        "devops-agent.CreateBacklogTask.record",
        Hook::Stored(tasks::record),
    ),
    (
        "devops-agent.ListBacklogTasks.check",
        Hook::Check(tasks::listable),
    ),
    (
        "devops-agent.ListBacklogTasks.handle",
        Hook::Handle(tasks::list),
    ),
    (
        "devops-agent.UpdateBacklogTask.check",
        Hook::Check(tasks::cancels),
    ),
    (
        "devops-agent.UpdateBacklogTask.checkUpdate",
        Hook::Update(tasks::cancelable),
    ),
    (
        "devops-agent.ListExecutions.handle",
        Hook::Handle(investigations::executions),
    ),
    (
        "devops-agent.ListJournalRecords.handle",
        Hook::Handle(investigations::journal),
    ),
    (
        "devops-agent.ListGoals.handle",
        Hook::Handle(|q, input, _| nothing(q, input, "goals")),
    ),
    (
        "devops-agent.ListRecommendations.handle",
        Hook::Handle(|q, input, _| nothing(q, input, "recommendations")),
    ),
    (
        "devops-agent.ListAssociations.handle",
        Hook::Handle(|q, input, _| nothing(q, input, "associations")),
    ),
    ("devops-agent.GetAccountUsage.handle", Hook::Handle(usage)),
];

fn invalid(message: impl Into<String>) -> Failure {
    Fault::invalid(message).into()
}

fn conflict(message: String) -> Failure {
    fault("conflict", "ConflictException", message)
}

/// The text that a document is stored as.
fn json(value: &Raw) -> std::result::Result<String, Failure> {
    String::from_utf8(encode(value)?).map_err(|_| attach::internal())
}

/// A bound of the simulator is reached.
fn full(message: String) -> Failure {
    fault("limit", "", message)
}

fn space(input: &mut Fields) -> Checked {
    match input.contains_key("kmsKeyArn") {
        true => Err(invalid(
            "kmsKeyArn is not supported: the simulator does not encrypt with a customer key.",
        )),
        false => Ok(()),
    }
}

/// Answer from one agent space.
fn reads(
    q: &mut Lookup<'_, '_, '_, '_>,
    step: impl FnOnce(&Lookup<'_, '_, '_, '_>, &Row) -> Result<Fields>,
) -> Result<Fields> {
    agent_records::reads(q, SPACE, "agentSpaceId", step)
}

fn updated(input: &Input, document: &Fields) -> bool {
    tasks::between(
        text(document, "updatedAt"),
        input.get("updatedAfter"),
        input.get("updatedBefore"),
    )
}

/// The empty list of what only a service outside of the simulator makes.
fn nothing(q: &mut Lookup<'_, '_, '_, '_>, input: &Input, member: &str) -> Result<Fields> {
    reads(q, |q, _| {
        agent_records::page(q, input, member, Vec::new(), |_| 0, false, Fields::clone)
    })
}

/// The month of a time, as its start and its end.
fn month(now: OffsetDateTime) -> Option<[OffsetDateTime; 2]> {
    let next = match now.month() {
        time::Month::December => now.year() + 1,
        _ => now.year(),
    };
    let first = |year, month| {
        let date = Date::from_calendar_date(year, month, 1).ok()?;
        Some(date.midnight().assume_utc())
    };
    Some([
        first(now.year(), now.month())?,
        first(next, now.month().next())?,
    ])
}

/// Say what is true here: no agent has worked in this month, and -1 says that
/// no limit is enforced.
fn usage(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    q.auth.authorize("*")?;
    let [start, end] = month(attach::clock(q)).ok_or_else(attach::internal)?;
    let mut out = Fields::from([
        (
            "usagePeriodStartTime".into(),
            Raw::String(stamp::format(start)),
        ),
        ("usagePeriodEndTime".into(), Raw::String(stamp::format(end))),
    ]);
    for hours in [
        "Investigation",
        "Evaluation",
        "SystemLearning",
        "OnDemand",
        "Grader",
    ] {
        let none = Fields::from([
            ("limit".into(), Raw::Number("-1".into())),
            ("usage".into(), Raw::Number("0".into())),
        ]);
        out.insert(format!("monthlyAccount{hours}Hours"), Raw::Object(none));
    }
    attach::output(q, out)
}
