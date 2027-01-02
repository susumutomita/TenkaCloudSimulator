//! Creates, changes and deletes a notification rule of a stack for a pipeline of this
//! simulator. The emulator does not serve AWS CodeStar Notifications, so the rules are
//! in the database of this simulator. The ARN is the physical ID. Another pipeline
//! needs another rule.
use super::{
    Channel, Rules,
    asks::{StackAction, about},
    request::{Attributes, CustomRequest},
};
use crate::{
    clock::Ctx,
    provision::{Word, new_fault},
    roles::grants::{LOCAL_ACCOUNT, ServiceRequest},
};
use anyhow::{Result, anyhow, bail, ensure};
use rusqlite::Connection;
use serde_json::Value;
use std::sync::OnceLock;
use tenka_sim_catalog_integration::codepipeline::notices::{self, Notice, SERVICE};

const CREATES: &str = "CreateNotificationRule";
const UPDATES: &str = "UpdateNotificationRule";

/// Lends the database of this simulator, whose table `notices::prepare` made, for a
/// short work.
pub type Database = Box<dyn Fn(&mut dyn FnMut(&Connection)) -> Result<(), String> + Send + Sync>;

/// The channel starts before the database is open, so `connect` comes later.
#[derive(Default)]
pub struct NotificationRules(OnceLock<Database>);

/// What a change does to the table.
#[derive(Debug, PartialEq)]
struct Change {
    creates: bool,
    /// It is the rule that the stack has already.
    same: bool,
    tags: bool,
}

/// The present rule can also be the one before a change that is undone, or the work of
/// an earlier delivery of the request.
fn change(mine: &[Notice], wanted: &mut Notice, fresh: impl FnOnce() -> String) -> Change {
    let present = mine
        .iter()
        .rev()
        .find(|one| one.pipeline == wanted.pipeline);
    wanted.arn = present.map_or_else(fresh, |one| one.arn.clone());
    let before = present.and_then(|one| one.rule.tags.as_ref());
    let tags = wanted.rule.tags.as_ref().filter(|tags| !tags.is_empty());
    Change {
        creates: present.is_none(),
        same: present.is_some_and(|one| one.name == wanted.name && one.rule == wanted.rule),
        tags: tags.is_some() && tags != before,
    }
}

/// The rules that a deletion ends. If the creation failed or an update is undone, the
/// emulator sends a name of its own. A stack that goes keeps no rule. Otherwise the last
/// one of two rules is the one that the update made.
fn ended<'a>(mine: &'a [Notice], physical: &str, status: &str) -> Vec<&'a str> {
    let unknown = !physical.starts_with("arn:");
    let goes = matches!(status, "DELETE_IN_PROGRESS" | "ROLLBACK_IN_PROGRESS");
    let undone = status.contains("ROLLBACK");
    let arns = mine.iter().enumerate().filter(|(i, one)| {
        let last = *i > 0 && i + 1 == mine.len();
        one.arn == physical || unknown && (undone && last || goes)
    });
    arns.map(|(_, one)| one.arn.as_str()).collect()
}

fn new_arn(region: &str) -> Result<String> {
    let mut id = [0; 20];
    openssl::rand::rand_bytes(&mut id)?;
    let id: String = id.iter().map(|byte| format!("{byte:02x}")).collect();
    Ok(format!(
        "arn:aws:codestar-notifications:{region}:{LOCAL_ACCOUNT}:notificationrule/{id}"
    ))
}

fn invalid(field: impl Into<Word>, kind: impl Into<Word>) -> anyhow::Error {
    new_fault(CREATES, field, kind).into()
}

impl NotificationRules {
    /// Call it only if somebody sends the events of pipelines to these rules.
    pub fn connect(&self, database: Database) {
        let _ = self.0.set(database);
    }

    fn with<T, E: std::fmt::Debug>(&self, work: impl Fn(&Connection) -> Result<T, E>) -> Result<T> {
        let none = || invalid("ResourceType", "Tenka does not serve CodePipeline");
        let database = self.0.get().ok_or_else(none)?;
        let mut done = None;
        let lent = database(&mut |db| done = Some(work(db)));
        lent.map_err(|error| anyhow!("the notification rules cannot be read: {error}"))?;
        let done = done.ok_or_else(|| anyhow!("nobody lent the notification rules"))?;
        done.map_err(|error| anyhow!("the notification rules cannot be used: {error:?}"))
    }
}

impl Rules for NotificationRules {
    fn provision(
        &self,
        channel: &Channel,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        physical: &mut String,
    ) -> Result<Attributes> {
        self.with(|_| Ok::<_, ()>(()))?;
        let (status, _) = channel
            .asks(ctx, region, request)
            .map_err(|error| about(CREATES, "StackId", error))?;
        let mine = self.with(|db| notices::of_resource(db, &request.stack, &request.logical))?;
        if request.deletes() {
            for arn in ended(&mine, &request.physical, &status) {
                let action = StackAction::new("codestar-notifications:DeleteNotificationRule", arn);
                channel.allow(ctx, region, request, "PhysicalResourceId", action)?;
                self.with(|db| notices::delete(db, arn))?;
            }
            return Ok(Attributes::new());
        }
        let properties: Value = serde_json::from_str(&request.properties).unwrap_or_default();
        let wanted = Notice::parse(&properties);
        let mut wanted = wanted.map_err(|(field, kind)| invalid(field, kind))?;
        let ours = format!("arn:aws:codepipeline:{region}:{LOCAL_ACCOUNT}:");
        let Some(name) = wanted.pipeline.strip_prefix(&ours) else {
            let kind = "the simulator has notification rules for pipelines of the same Region only";
            bail!(invalid("Resource", kind));
        };
        let pipeline = channel.present_pipeline(ctx, region, name)?;
        // The rollback of a change can come when the pipeline is gone.
        ensure!(
            pipeline.is_some() || status.contains("ROLLBACK"),
            invalid("Resource", "the pipeline does not exist")
        );
        wanted.stack.clone_from(&request.stack);
        wanted.resource.clone_from(&request.logical);
        let fresh = new_arn(region)?;
        let change = change(&mine, &mut wanted, || fresh);
        let answer = Attributes::from_iter([("Arn".into(), wanted.arn.clone().into())]);
        if change.same {
            physical.clone_from(&wanted.arn);
            return Ok(answer);
        }
        let (operation, name) = match change.creates {
            true => (CREATES, "codestar-notifications:CreateNotificationRule"),
            false => (UPDATES, "codestar-notifications:UpdateNotificationRule"),
        };
        let taken = self.with(|db| notices::named(db, region, &wanted.name))?;
        let kind = "a notification rule with this name already exists";
        ensure!(
            taken.iter().all(|one| one.arn == wanted.arn),
            new_fault(operation, "Name", kind)
        );
        let key = "codestar-notifications:notificationsforresource";
        let mut actions = vec![StackAction::new(name, &wanted.arn).stating(key, &wanted.pipeline)];
        if change.tags {
            let tags = StackAction::new("codestar-notifications:TagResource", &wanted.arn);
            actions.push(tags);
        }
        channel.allow_all(ctx, region, request, "Name", &actions)?;
        for topic in wanted.rule.topics.iter().flatten() {
            let refuse = |kind: &'static str| new_fault(operation, "Targets", kind);
            let here = format!("arn:aws:sns:{region}:{LOCAL_ACCOUNT}:");
            let kind = "the topic is not in this account and Region";
            ensure!(topic.starts_with(&here), refuse(kind));
            let service = ServiceRequest {
                service: SERVICE,
                source: &wanted.arn,
                ..ServiceRequest::default()
            };
            let kind = "the policy of the topic does not allow codestar-notifications.amazonaws.com to publish";
            let allowed = channel.emulator.topic_allows(ctx, region, topic, service);
            allowed.map_err(|_| refuse(kind))?;
        }
        self.with(|db| wanted.save(db))?;
        physical.clone_from(&wanted.arn);
        Ok(answer)
    }
}

#[test]
fn a_rule_ends_with_its_resource_only() {
    let rule = |arn: &str, pipeline: &str| Notice {
        arn: arn.into(),
        pipeline: pipeline.into(),
        ..Notice::default()
    };
    let mine = [rule("arn:1", "one"), rule("arn:2", "two")];
    for (physical, status, want) in [
        (
            "arn:1",
            "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS",
            vec!["arn:1"],
        ),
        ("arn:3", "DELETE_IN_PROGRESS", vec![]),
        ("name", "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", vec![]),
        ("name", "UPDATE_ROLLBACK_IN_PROGRESS", vec!["arn:2"]),
        ("name", "ROLLBACK_IN_PROGRESS", vec!["arn:1", "arn:2"]),
        ("name", "DELETE_IN_PROGRESS", vec!["arn:1", "arn:2"]),
    ] {
        assert_eq!(ended(&mine, physical, status), want, "{physical} {status}");
    }
    assert!(ended(&mine[..1], "name", "UPDATE_ROLLBACK_IN_PROGRESS").is_empty());

    let mut wanted = rule("", "two");
    let known = change(&mine, &mut wanted, || "arn:new".into());
    assert!(known.same && !known.creates && wanted.arn == "arn:2");
    let mut wanted = rule("", "three");
    wanted.rule.tags = Some([("team".into(), "blue".into())].into());
    let made = change(&mine, &mut wanted, || "arn:new".into());
    assert!(made.creates && made.tags && !made.same && wanted.arn == "arn:new");
}
