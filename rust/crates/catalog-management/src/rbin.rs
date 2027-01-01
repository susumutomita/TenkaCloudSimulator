//! Recycle Bin: the retention rules that decide whether a deleted EBS volume
//! or snapshot is kept for a while. What is in the bin stays in the EBS store,
//! which reads these rules itself.
use rusqlite::Transaction;
use serde::Deserialize;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, fault, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    raw::{Fault, Raw},
    references::Result,
    store::Row,
    value::{Canonical, Failure, stamp},
};
use time::{Duration, OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) const HOOKS: &[Attachment] = &[
    ("rbin.CreateRule.check", Hook::Check(check)),
    ("rbin.ListRules.keep", Hook::Keep(listed)),
    ("rbin.UpdateRule.check", Hook::Check(same_type)),
    ("rbin.UpdateRule.merged", Hook::Merged(change)),
    ("rbin.DeleteRule.checkDelete", Hook::Stored(deletable)),
    ("rbin.LockRule.checkUpdate", Hook::Amend(lock)),
    ("rbin.UnlockRule.record", Hook::Stored(unlock)),
    ("rbin.TagResource.check", Hook::Check(tags)),
    ("rbin.Resources.rule.at", Hook::At(unlocked)),
    ("rbin.Resources.rule.initDocument", Hook::Document(locked)),
];

/// What a request or a stored rule says.
#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Rule {
    resource_type: String,
    retention_period: Retention,
    lock_configuration: Option<Lock>,
    lock_state: String,
    resource_tags: Option<Vec<Tag>>,
    exclude_resource_tags: Option<Vec<Tag>>,
}
#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Retention {
    retention_period_value: i64,
}
#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Lock {
    unlock_delay: Delay,
}
#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Delay {
    unlock_delay_value: i64,
}
#[derive(Default, Deserialize, PartialEq)]
#[serde(default, rename_all = "PascalCase")]
struct Tag {
    resource_tag_key: String,
    resource_tag_value: String,
}

impl Rule {
    fn read(document: &Fields) -> std::result::Result<Self, Failure> {
        let value = attach::plain(document).map_err(|_| internal())?;
        serde_json::from_value(value).map_err(|_| internal())
    }
    fn kept(&self) -> &[Tag] {
        self.resource_tags.as_deref().unwrap_or_default()
    }
    fn excluded(&self) -> &[Tag] {
        self.exclude_resource_tags.as_deref().unwrap_or_default()
    }
    fn delay(&self) -> i64 {
        self.lock_configuration
            .as_ref()
            .map_or(0, |lock| lock.unlock_delay.unlock_delay_value)
    }
}

/// The longest retention of a resource type.
fn longest(kind: &str) -> Option<i64> {
    match kind {
        "EBS_VOLUME" => Some(7),
        "EBS_SNAPSHOT" => Some(365),
        _ => None,
    }
}

fn invalid(message: impl Into<String>) -> Failure {
    Fault::invalid(message).into()
}
fn state(message: impl Into<String>) -> Failure {
    fault("conflict", "ConflictException", message)
}

/// Validate a whole rule: the request that creates it, or what an update or a
/// lock would make of it.
fn whole(document: &Fields) -> Checked {
    let rule = Rule::read(document)?;
    let Some(longest) = longest(&rule.resource_type) else {
        return Err(invalid(
            "ResourceType EC2_IMAGE is not supported: the simulator has no AMI that is backed by EBS snapshots.",
        ));
    };
    if !(1..=longest).contains(&rule.retention_period.retention_period_value) {
        return Err(invalid(format!(
            "RetentionPeriodValue is 1 to {longest} days for {}.",
            rule.resource_type
        )));
    }
    if !rule.kept().is_empty() && !rule.excluded().is_empty() {
        return Err(invalid(
            "A rule has either ResourceTags or ExcludeResourceTags.",
        ));
    }
    if rule.lock_configuration.is_some() && !(rule.kept().is_empty() && rule.excluded().is_empty())
    {
        return Err(invalid(
            "Only a Region-level rule without exclusion tags can be locked.",
        ));
    }
    own_tags(document)
}

fn own_tags(input: &Fields) -> Checked {
    let Some(Raw::Array(tags)) = input.get("Tags") else {
        return Ok(());
    };
    let reserved = |tag: &Raw| matches!(tag, Raw::Object(tag) if text(tag, "Key").get(..4).is_some_and(|start| start.eq_ignore_ascii_case("aws:")));
    if tags.iter().any(reserved) {
        return Err(invalid("Tag keys starting with aws: are reserved."));
    }
    Ok(())
}

fn check(input: &mut Fields) -> Checked {
    whole(input)
}
fn tags(input: &mut Fields) -> Checked {
    own_tags(input)
}

/// Refuse a change of a rule that is locked or waits for its unlock.
fn open(document: &Fields) -> Checked {
    match text(document, "LockState") {
        now @ ("locked" | "pending_unlock") => Err(state(format!(
            "The retention rule is {now}; unlock it and wait for the unlock delay first."
        ))),
        _ => Ok(()),
    }
}

fn deletable(_: &mut Lookup<'_, '_, '_, '_>, _: &Transaction<'_>, row: &mut Row) -> Result<()> {
    Ok(open(&row.document)?)
}

fn same_type(input: &mut Fields) -> Checked {
    if input.contains_key("ResourceType") {
        return Err(invalid("The resource type of a rule cannot change."));
    }
    Ok(())
}

fn change(document: &mut Fields, _: &Fields) -> Checked {
    open(document)?;
    whole(document)
}

fn lockable(before: &Rule, after: &Rule) -> Checked {
    match before.lock_state.as_str() {
        "locked" => Err(state("The retention rule is locked already.")),
        "pending_unlock" if after.delay() != before.delay() => Err(state(
            "The unlock delay cannot change before it has passed.",
        )),
        _ => Ok(()),
    }
}

fn lock(
    _: &mut Lookup<'_, '_, '_, '_>,
    _: &Transaction<'_>,
    previous: &Row,
    next: &mut Row,
) -> Result<()> {
    lockable(
        &Rule::read(&previous.document)?,
        &Rule::read(&next.document)?,
    )?;
    next.document.remove("LockEndTime");
    Ok(whole(&next.document)?)
}

fn unlock(q: &mut Lookup<'_, '_, '_, '_>, _: &Transaction<'_>, row: &mut Row) -> Result<()> {
    let rule = Rule::read(&row.document)?;
    if rule.lock_state != "locked" {
        return Err(state("The retention rule is not locked.").into());
    }
    let now = q.env.now;
    let end = now
        .replace_millisecond(now.millisecond())
        .ok()
        .and_then(|now| now.checked_add(Duration::days(rule.delay())))
        .ok_or_else(internal)?;
    let document = &mut row.document;
    document.insert("LockState".into(), Raw::String("pending_unlock".into()));
    document.insert("LockEndTime".into(), Raw::String(stamp::format(end)));
    Ok(())
}

/// End the unlock delay of a rule on the clock. The rule then has no lock
/// configuration: the next lock brings its own.
fn unlocked(document: &mut Fields, now: OffsetDateTime) {
    let end = OffsetDateTime::parse(text(document, "LockEndTime"), &Rfc3339);
    if end.is_ok_and(|end| now >= end) {
        document.insert("LockState".into(), Raw::String("unlocked".into()));
        document.remove("LockEndTime");
        document.remove("LockConfiguration");
    }
}

fn locked(document: &mut Fields) {
    if document.contains_key("LockConfiguration") {
        document.insert("LockState".into(), Raw::String("locked".into()));
    }
}

fn listed(input: &Input, document: &Fields) -> bool {
    let Ok(Raw::Object(input)) = Canonical::Object(input.clone()).stored() else {
        return false;
    };
    let (Ok(wanted), Ok(rule)) = (Rule::read(&input), Rule::read(document)) else {
        return false;
    };
    wanted.kept().iter().all(|tag| rule.kept().contains(tag))
        && wanted
            .excluded()
            .iter()
            .all(|tag| rule.excluded().contains(tag))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn an_unlock_ends_exactly_at_its_time() {
        let stored = attach::document(&serde_json::json!({
            "LockState": "pending_unlock",
            "LockEndTime": "2027-01-08T00:00:00.5Z",
            "LockConfiguration": {"UnlockDelay": {"UnlockDelayValue": 7, "UnlockDelayUnit": "DAYS"}},
        }))
        .unwrap();
        let end = OffsetDateTime::parse("2027-01-08T00:00:00.5Z", &Rfc3339).unwrap();
        let mut early = stored.clone();
        unlocked(&mut early, end - Duration::NANOSECOND);
        assert_eq!(early, stored);
        let mut over = stored;
        unlocked(&mut over, end);
        assert_eq!(
            over,
            Fields::from([("LockState".into(), Raw::String("unlocked".into()))])
        );
        assert!(open(&over).is_ok() && open(&early).is_err());
    }
}
