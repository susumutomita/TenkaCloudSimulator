//! The notification rules for pipelines. Only stacks of an AWS Emulator make
//! them, because it does not serve AWS CodeStar Notifications. This module
//! checks a rule, keeps it and writes its messages. Who asks for a rule and
//! who publishes the messages is the business of the caller.
use super::{Result, broken, events::Event, job::time, stored};
use rusqlite::{Connection, Params, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_rules::aws::codepipeline::notice::{event_type, known};

/// The service whose name the policy of a topic has to allow.
pub const SERVICE: &str = "codestar-notifications.amazonaws.com";

/// What a stack states about its rule, as the row keeps it.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", default)]
pub struct Rule {
    pub detail_type: String,
    pub enabled: bool,
    pub events: Vec<String>,
    /// None without a topic.
    pub topics: Option<Vec<String>>,
    pub tags: Option<BTreeMap<String, String>>,
}

#[derive(Clone, Debug, Default, PartialEq)]
pub struct Notice {
    pub arn: String,
    pub name: String,
    /// The ARN of the pipeline.
    pub pipeline: String,
    /// The stack and the logical ID that CloudFormation made the rule for.
    pub stack: String,
    pub resource: String,
    pub rule: Rule,
}

/// The property that is wrong, and why. Neither holds a value of the request.
pub type Wrong = (&'static str, &'static str);

fn valid_name(name: &str) -> bool {
    (1..=64).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
}

impl Notice {
    /// The rule that the properties of a stack resource want. Its ARN, stack
    /// and logical ID are still to be added.
    pub fn parse(properties: &Value) -> std::result::Result<Self, Wrong> {
        #[derive(Default, Deserialize)]
        #[serde(rename_all = "PascalCase", default)]
        struct Target {
            target_type: Option<String>,
            target_address: Option<String>,
        }
        #[derive(Default, Deserialize)]
        #[serde(rename_all = "PascalCase", default)]
        struct Stated {
            name: Option<String>,
            resource: Option<String>,
            detail_type: Option<String>,
            status: Option<String>,
            event_type_ids: Option<Vec<String>>,
            targets: Option<Vec<Target>>,
            tags: Option<BTreeMap<String, String>>,
        }
        let stated = Stated::deserialize(properties).map_err(|_| {
            (
                "ResourceProperties",
                "invalid properties of a notification rule",
            )
        })?;
        let name = stated.name.unwrap_or_default();
        if !valid_name(&name) {
            return Err(("Name", "invalid name of a notification rule"));
        }
        let detail_type = stated.detail_type.unwrap_or_default();
        if !matches!(detail_type.as_str(), "BASIC" | "FULL") {
            return Err(("DetailType", "the detail type is BASIC or FULL"));
        }
        let status = stated.status.unwrap_or_default();
        if !matches!(status.as_str(), "" | "ENABLED" | "DISABLED") {
            return Err(("Status", "the status is ENABLED or DISABLED"));
        }
        let events = stated.event_type_ids.unwrap_or_default();
        if events.is_empty() || !events.iter().all(|id| known(id)) {
            return Err((
                "EventTypeIds",
                "the simulator knows the event types of pipelines only",
            ));
        }
        let targets = stated.targets.unwrap_or_default();
        if targets.len() > 10 {
            return Err(("Targets", "a notification rule has at most 10 targets"));
        }
        let mut topics = Vec::new();
        for target in targets {
            if target.target_type.as_deref() != Some("SNS") {
                return Err((
                    "Targets",
                    "the simulator sends notifications to SNS topics only",
                ));
            }
            let topic = target.target_address.unwrap_or_default();
            if !topics.contains(&topic) {
                topics.push(topic);
            }
        }
        Ok(Self {
            name,
            pipeline: stated.resource.unwrap_or_default(),
            rule: Rule {
                detail_type,
                enabled: status != "DISABLED",
                events,
                topics: (!topics.is_empty()).then_some(topics),
                tags: stated.tags,
            },
            ..Self::default()
        })
    }

    /// Whether the rule tells of this change.
    pub fn wants(&self, event: &Event) -> bool {
        let kind = event.detail_type.split(' ').nth(1).unwrap_or_default();
        let id = event_type(kind, &event.state, event.category == "Approval");
        self.rule.enabled && self.rule.events.contains(&id)
    }

    /// The text that each topic of the rule gets.
    pub fn message(&self, event: &Event, account: &str) -> Result<String> {
        let mut body = json!({
            "account": account,
            "detailType": event.detail_type,
            "region": event.region,
            "source": "aws.codepipeline",
            "time": time(event.at - event.at.rem_euclid(1000)),
            "notificationRuleArn": self.arn,
            "detail": event.detail,
            "resources": [self.pipeline],
        });
        if self.rule.detail_type == "FULL" {
            body["additionalAttributes"] = json!({});
        }
        stored(&body)
    }

    pub fn save(&self, db: &Connection) -> Result<()> {
        let region = self.arn.split(':').nth(3).unwrap_or_default();
        // The members stay in the order of the Go program.
        let rule = serde_json::to_string(&self.rule)
            .map_err(|_| broken("a notification rule is not JSON"))?;
        db.execute(
            "INSERT INTO aws_pipeline_notices(arn,region,name,pipeline,stack,resource,rule) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(arn) DO UPDATE SET name=excluded.name,rule=excluded.rule",
            params![self.arn, region, self.name, self.pipeline, self.stack, self.resource, rule],
        )?;
        Ok(())
    }
}

/// Only a process that lets stacks make rules has the table.
pub fn prepare(db: &Connection) -> Result<()> {
    Ok(db.execute_batch(
        "CREATE TABLE IF NOT EXISTS aws_pipeline_notices(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, arn TEXT NOT NULL UNIQUE, region TEXT NOT NULL, name TEXT NOT NULL,
 pipeline TEXT NOT NULL, stack TEXT NOT NULL, resource TEXT NOT NULL, rule TEXT NOT NULL,
 UNIQUE(region,name), UNIQUE(stack,resource,pipeline))",
    )?)
}

fn select(db: &Connection, condition: &str, values: impl Params) -> Result<Vec<Notice>> {
    let mut statement = db.prepare(&format!(
        "SELECT arn,name,pipeline,stack,resource,rule FROM aws_pipeline_notices WHERE {condition} ORDER BY seq"
    ))?;
    let mut rows = statement.query(values)?;
    let mut found = Vec::new();
    while let Some(row) = rows.next()? {
        found.push(Notice {
            arn: row.get(0)?,
            name: row.get(1)?,
            pipeline: row.get(2)?,
            stack: row.get(3)?,
            resource: row.get(4)?,
            rule: serde_json::from_str(&row.get::<_, String>(5)?)
                .map_err(|_| broken("invalid stored notification rule"))?,
        });
    }
    Ok(found)
}

pub fn of_pipeline(db: &Connection, pipeline: &str) -> Result<Vec<Notice>> {
    select(db, "pipeline=?", [pipeline])
}

pub fn of_resource(db: &Connection, stack: &str, resource: &str) -> Result<Vec<Notice>> {
    select(db, "stack=? AND resource=?", [stack, resource])
}

/// The rules that have a name in a Region.
pub fn named(db: &Connection, region: &str, name: &str) -> Result<Vec<Notice>> {
    select(db, "region=? AND name=?", [region, name])
}

pub fn delete(db: &Connection, arn: &str) -> Result<()> {
    db.execute("DELETE FROM aws_pipeline_notices WHERE arn=?", [arn])?;
    Ok(())
}
