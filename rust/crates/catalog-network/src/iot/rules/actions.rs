//! The actions of a rule that the simulator runs, and how each reaches its
//! target with the stores of this process.
use super::sql::{self, Eval, Json, Node, Value};
use crate::iot::{
    message::{self, MAX_PAYLOAD, Message},
    refuse,
};
use base64::{Engine as _, engine::general_purpose::STANDARD};
use rusqlite::Transaction;
use serde_json::json;
use std::{collections::BTreeMap, sync::LazyLock};
use tenka_sim_aws_catalog::{
    attach::{Allows, Checked, Platform, text},
    authorize::internal,
    dispatch::Fields,
    raw::{Fault, Raw},
    value::Failure,
};

// Choices of the simulator.
/// The republish actions that a message may go through in a row.
const HOPS: i64 = 10;
/// The accepted Lambda events whose run has not ended.
const EVENTS: i64 = 1000;

const SERVICE: &str = "iot.amazonaws.com";
const BINARY: &str =
    "This action needs a text message; encode binary data with encode(*, 'base64').";

/// The one value that the simulator serves for a member, or any.
#[derive(Debug, PartialEq)]
enum Only {
    Any,
    Text(&'static str),
    False,
}

#[derive(Debug, PartialEq)]
pub(super) struct Kind {
    /// The member of the action that names the kind.
    pub member: &'static str,
    /// Its name in the message for an error action.
    pub name: &'static str,
    /// What its role needs on the target; empty without a role.
    permission: &'static str,
    /// The members that can hold substitution templates.
    templates: &'static [&'static str],
    others: &'static [(&'static str, Only)],
    /// It cannot carry a message that is no text.
    text: bool,
}

pub(super) const KINDS: &[Kind] = &[
    Kind {
        member: "cloudwatchLogs",
        name: "CloudwatchLogsAction",
        permission: "logs:PutLogEvents",
        templates: &["logGroupName"],
        others: &[("batchMode", Only::False)],
        text: true,
    },
    Kind {
        member: "dynamoDB",
        name: "DynamoDBAction",
        permission: "dynamodb:PutItem",
        templates: &[
            "tableName",
            "hashKeyField",
            "hashKeyType",
            "hashKeyValue",
            "rangeKeyField",
            "rangeKeyType",
            "rangeKeyValue",
            "payloadField",
        ],
        others: &[("operation", Only::Text("INSERT"))],
        text: false,
    },
    Kind {
        member: "dynamoDBv2",
        name: "DynamoDBv2Action",
        permission: "dynamodb:PutItem",
        templates: &["tableName"],
        others: &[],
        text: false,
    },
    Kind {
        member: "lambda",
        name: "LambdaAction",
        permission: "",
        templates: &["functionArn"],
        others: &[],
        text: false,
    },
    Kind {
        member: "republish",
        name: "RepublishAction",
        permission: "iot:Publish",
        templates: &["topic"],
        others: &[("qos", Only::Any)],
        text: false,
    },
    Kind {
        member: "s3",
        name: "S3Action",
        permission: "s3:PutObject",
        templates: &["bucketName", "key"],
        others: &[("cannedAcl", Only::Text("private"))],
        text: false,
    },
    Kind {
        member: "sns",
        name: "SnsAction",
        permission: "sns:Publish",
        templates: &["targetArn"],
        others: &[("messageFormat", Only::Text("RAW"))],
        text: true,
    },
    Kind {
        member: "sqs",
        name: "SqsAction",
        permission: "sqs:SendMessage",
        templates: &["queueUrl"],
        others: &[("useBase64", Only::Any)],
        text: false,
    },
];

/// The kind of an action and its members. dynamoDBv2 holds the name of its
/// table one level deeper.
pub(super) fn of(action: &Raw) -> Option<(&'static Kind, Fields)> {
    let Raw::Object(action) = action else {
        return None;
    };
    let (member, value) = action.iter().next().filter(|_| action.len() == 1)?;
    let kind = KINDS.iter().find(|kind| kind.member == member)?;
    let mut members = match value {
        Raw::Object(members) => members.clone(),
        _ => Fields::new(),
    };
    if let Some(Raw::Object(put)) = members.get("putItem").cloned() {
        members.remove("putItem");
        members.extend(put);
    }
    Some((kind, members))
}

/// The form that AWS gives the names of some targets.
fn form(member: &str) -> Option<&'static regex::Regex> {
    macro_rules! pattern {
        ($text:literal) => {{
            static FORM: LazyLock<regex::Regex> =
                LazyLock::new(|| regex::Regex::new($text).expect("constant pattern"));
            Some(&FORM)
        }};
    }
    match member {
        "bucketName" => pattern!(r"^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$"),
        "tableName" => pattern!(r"^[a-zA-Z0-9_.-]{3,255}$"),
        "logGroupName" => pattern!(r"^[.\-_/#A-Za-z0-9]{1,512}$"),
        _ => None,
    }
}

impl Kind {
    pub fn check(&self, members: &Fields, version: &str) -> Checked {
        for (member, value) in members {
            let name = format!("{}.{member}", self.member);
            if self.templates.contains(&member.as_str()) {
                sql::template(text(members, member), version, None)
                    .map_err(|reason| refuse(format!("{name}: {reason}")))?;
                continue;
            }
            let other = self.others.iter().find(|(other, _)| other == member);
            let only = match other.map(|(_, only)| only) {
                _ if member == "roleArn" => continue,
                None => return Err(refuse(format!("The simulator does not support {name}."))),
                Some(Only::Any) => continue,
                Some(Only::Text(only)) if *value == Raw::String((*only).into()) => continue,
                Some(Only::False) if *value == Raw::Bool(false) => continue,
                Some(Only::Text(only)) => only,
                Some(Only::False) => "false",
            };
            return Err(refuse(format!(
                "The simulator supports only {only} as {name}."
            )));
        }
        Ok(())
    }
}

/// The rule to which an action belongs.
pub(super) struct Scene<'a> {
    pub region: &'a str,
    pub account: &'a str,
    pub rule: &'a str,
    pub version: &'a str,
}

/// An action with its templates replaced.
pub(super) struct Action {
    pub kind: &'static Kind,
    members: Fields,
    text: BTreeMap<&'static str, String>,
    pub target: String,
    /// Why it cannot run, whatever its message.
    pub refused: Option<String>,
}

impl Scene<'_> {
    /// Replace the templates of an action and find its target. Without a
    /// message only the members that hold no template are checked. None for
    /// what `check` refuses.
    pub fn prepare(&self, action: &Raw, mut eval: Option<&mut Eval<'_>>) -> Option<Action> {
        let (kind, members) = of(action)?;
        let mut out = Action {
            kind,
            members,
            text: BTreeMap::new(),
            target: String::new(),
            refused: None,
        };
        let roles = format!("arn:aws:iam::{}:role/", self.account);
        if !kind.permission.is_empty() && !text(&out.members, "roleArn").starts_with(&roles) {
            out.refused = Some("roleArn must be the ARN of a role of this account.".into());
            return Some(out);
        }
        let mut later = false;
        for member in kind.templates {
            let source = text(&out.members, member);
            if eval.is_none() && source.contains("${") {
                later = true;
                continue;
            }
            let replaced = sql::template(source, self.version, eval.as_deref_mut());
            let fits = |text: &String| form(member).is_none_or(|form| form.is_match(text));
            let reason = match replaced {
                Ok(text) if fits(&text) => {
                    out.text.insert(member, text);
                    continue;
                }
                Ok(_) => "it does not have the form of such a name".into(),
                Err(reason) => reason,
            };
            out.refused = Some(format!("{member}: {reason}"));
            return Some(out);
        }
        if !later {
            (out.target, out.refused) = self.target(&out);
        }
        Some(out)
    }

    /// The ARN of the target, and why no action can reach it.
    fn target(&self, action: &Action) -> (String, Option<String>) {
        let (region, account) = (self.region, self.account);
        let named =
            |service: &str, name: &str| format!("arn:aws:{service}:{region}:{account}:{name}");
        let no = |reason: &str| Some(reason.to_owned());
        match action.kind.member {
            "sqs" => {
                let url = action.text("queueUrl");
                match queue(url, region, account) {
                    Some(name) => (named("sqs", name), None),
                    None => (
                        url.into(),
                        no(
                            "queueUrl must be the URL of a Standard queue of this Region and account.",
                        ),
                    ),
                }
            }
            "sns" | "lambda" => {
                let member = action.kind.templates[0];
                let arn = action.text(member);
                let (prefix, most) = match action.kind.member {
                    "sns" => (named("sns", ""), 256),
                    _ => (named("lambda", "function:"), 64),
                };
                let known = arn
                    .strip_prefix(&prefix)
                    .is_some_and(|name| plain(name, most));
                let refused = format!(
                    "{member} must be the ARN of a Standard topic or an unqualified function of this Region and account."
                );
                (arn.into(), (!known).then_some(refused))
            }
            "s3" => match action.text("key") {
                key if key.is_empty() || key.len() > 1024 => {
                    (String::new(), no("key must hold 1 to 1024 bytes."))
                }
                key => {
                    let bucket = action.text("bucketName");
                    (format!("arn:aws:s3:::{bucket}/{key}"), None)
                }
            },
            "cloudwatchLogs" => {
                // The name of the stream is a choice of the simulator: the
                // documentation gives none.
                let group = action.text("logGroupName");
                let name = format!("log-group:{group}:log-stream:{}", self.rule);
                (named("logs", &name), None)
            }
            "republish" => match action.text("topic") {
                topic if topic.starts_with('$') => (
                    String::new(),
                    no(
                        "The simulator serves no reserved topic to republish on, so that the topic cannot begin with $ or $$.",
                    ),
                ),
                topic => match message::name(topic) {
                    Ok(()) => (named("iot", &format!("topic/{topic}")), None),
                    Err(refusal) => (String::new(), Some(refusal.fault.message)),
                },
            },
            _ => {
                let table = action.text("tableName");
                (named("dynamodb", &format!("table/{table}")), None)
            }
        }
    }
}

fn plain(name: &str, most: usize) -> bool {
    (1..=most).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
}

/// The queue that a URL names, unless it belongs to another Region or account.
fn queue<'a>(url: &'a str, region: &str, account: &str) -> Option<&'a str> {
    let rest = url
        .strip_prefix("https://")
        .or_else(|| url.strip_prefix("http://"))?;
    let mut parts = rest.split('/');
    let (host, owner, name) = (parts.next()?, parts.next()?, parts.next()?);
    let here = !host.starts_with("sqs.") || host.starts_with(&format!("sqs.{region}."));
    let whole = parts.next().is_none() && !host.is_empty() && !host.contains(['?', '#']);
    (whole && here && owner == account && plain(name, 80)).then_some(name)
}

/// What an action did besides its target.
#[derive(Default)]
pub(super) struct Done {
    /// For the subscribers, once the transaction is committed.
    pub published: Option<Message>,
    /// Why a rule did not take the message of a republish action.
    pub missed: Option<String>,
}

/// What an action works with while it runs.
pub(super) struct Runner<'a> {
    pub tx: &'a Transaction<'a>,
    pub platform: &'a dyn Platform,
    pub region: &'a str,
    pub rule: &'a str,
    pub rule_arn: &'a str,
    /// The republish actions that led to the message of the rule.
    pub hops: i64,
    pub trigger: &'a dyn Fn(&Message) -> Result<Option<String>, Failure>,
}

fn no<T>(reason: impl Into<String>) -> Result<T, Failure> {
    Err(Fault::invalid(reason).into())
}

impl Action {
    pub fn text(&self, member: &str) -> &str {
        self.text.get(member).map_or("", String::as_str)
    }

    /// Hand a message to the target. A refusal is the reason in its record.
    pub fn run(&self, runner: &Runner<'_>, payload: &[u8]) -> Result<Done, Failure> {
        if let Some(reason) = &self.refused {
            return no(reason);
        }
        if payload.len() > MAX_PAYLOAD {
            return no("The message for the action holds more than 128 KB, the simulator's limit.");
        }
        let allows = self.role(runner)?;
        let readable = std::str::from_utf8(payload).map_err(|_| Fault::invalid(BINARY));
        if self.kind.text {
            readable.clone()?;
        }
        let (tx, region) = (runner.tx, runner.region);
        let to = runner.platform.deliveries();
        match self.kind.member {
            "sqs" => {
                let name = self.target.rsplit(':').next().unwrap_or_default();
                let sent = match self.members.get("useBase64") {
                    Some(Raw::Bool(true)) => to.send(tx, region, name, &STANDARD.encode(payload)),
                    _ => to.send(tx, region, name, readable?),
                };
                sent.map(drop)?;
            }
            "sns" => {
                let reaches = |queue: &str| {
                    if allows("sqs:SendMessage", queue) {
                        return Ok(());
                    }
                    no(format!(
                        "The role is not allowed to perform sqs:SendMessage on the subscribed queue {queue}."
                    ))
                };
                to.publish(tx, &self.target, readable?, &reaches)
                    .map(drop)?;
            }
            "s3" => {
                let (bucket, key) = (self.text("bucketName"), self.text("key"));
                let kind = "application/octet-stream";
                runner
                    .platform
                    .store(tx, region, bucket, key, kind, payload)?;
            }
            "cloudwatchLogs" => {
                let stream = (self.text("logGroupName"), runner.rule);
                to.log(tx, region, stream, readable?, &allows)?;
            }
            "lambda" => self.invoke(runner, payload)?,
            "republish" => return self.republish(runner, payload),
            _ => to.put_item(tx, region, self.text("tableName"), &self.item(payload)?)?,
        }
        Ok(Done::default())
    }

    /// What the role of the action allows, once it allows the action itself.
    fn role(&self, runner: &Runner<'_>) -> Result<Allows, Failure> {
        let action = self.kind.permission;
        if action.is_empty() {
            return Ok(Box::new(|_, _| false));
        }
        let role = text(&self.members, "roleArn");
        let Some(allows) = runner.platform.service_role(runner.tx, role, SERVICE)? else {
            return no(format!(
                "The role {role} must exist in this account and trust {SERVICE} without a condition."
            ));
        };
        if !allows(action, &self.target) {
            return no(format!(
                "The role {role} is not allowed to perform {action} on {}.",
                self.target
            ));
        }
        Ok(allows)
    }

    /// Hand the event to Lambda, whose resource policy must let the rule
    /// invoke the function. The function runs after the transaction.
    fn invoke(&self, runner: &Runner<'_>, payload: &[u8]) -> Checked {
        if Json::default().read(payload).is_none() {
            return no(
                "The Lambda action needs a JSON message; encode other data with encode(*, 'base64').",
            );
        }
        let waiting: i64 = runner
            .tx
            .query_row("SELECT count(*) FROM aws_iot_rule_events", [], |row| {
                row.get(0)
            })
            .map_err(|_| internal())?;
        if waiting >= EVENTS {
            return no(
                "TooManyRequestsException: Too many accepted events wait for the local Lambda runtime.",
            );
        }
        let source = Some((SERVICE, runner.rule_arn));
        let to = runner.platform.deliveries();
        to.accepts(runner.tx, &self.target, source)
    }

    fn republish(&self, runner: &Runner<'_>, payload: &[u8]) -> Result<Done, Failure> {
        let message = Message {
            topic: self.text("topic").into(),
            payload: payload.into(),
            qos: u8::from(self.members.get("qos") == Some(&Raw::Number("1".into()))),
            hops: runner.hops + 1,
            ..Message::default()
        };
        if message.hops > HOPS {
            return no(format!(
                "The message was already republished {HOPS} times in a row, the simulator's limit."
            ));
        }
        let missed = (runner.trigger)(&message)?;
        Ok(Done {
            published: Some(message),
            missed,
        })
    }

    /// The DynamoDB item for a message, as attribute values.
    fn item(&self, payload: &[u8]) -> Result<serde_json::Value, Failure> {
        let mut json = Json::default();
        let value = json.read(payload);
        if self.kind.member == "dynamoDBv2" {
            return match attribute(&json, value, 0) {
                serde_json::Value::Object(mut item) if item.contains_key("M") => {
                    Ok(item["M"].take())
                }
                _ => no("The DynamoDBv2 action needs a message that is a JSON object."),
            };
        }
        let content = match value {
            Some(_) => attribute(&json, value, 0),
            None => json!({"B": STANDARD.encode(payload)}),
        };
        let field = match self.text("payloadField") {
            "" => "payload",
            field => field,
        };
        let mut item = json!({field: content});
        for [field, kind, value] in [
            ["hashKeyField", "hashKeyType", "hashKeyValue"],
            ["rangeKeyField", "rangeKeyType", "rangeKeyValue"],
        ] {
            if !self.text(field).is_empty() {
                let number = self.text(kind) == "NUMBER";
                let kind = if number { "N" } else { "S" };
                item[self.text(field)] = json!({kind: self.text(value)});
            }
        }
        Ok(item)
    }
}

/// A JSON value as a DynamoDB attribute value. What nests deeper than DynamoDB
/// takes is cut, so that its refusal needs no deep recursion.
fn attribute(json: &Json, value: Value, depth: usize) -> serde_json::Value {
    let nested = |value: &sql::Id| attribute(json, Some(*value), depth + 1);
    match value.map(|id| &json[id]) {
        _ if depth > 40 => serde_json::Value::Null,
        Some(Node::Text(text)) => json!({"S": text}),
        Some(Node::Number(text)) => json!({"N": text}),
        Some(Node::Bool(yes)) => json!({"BOOL": yes}),
        Some(Node::Array(items)) => json!({"L": items.iter().map(nested).collect::<Vec<_>>()}),
        Some(Node::Object(members)) => {
            let members = members
                .iter()
                .map(|(name, value)| (name.clone(), nested(value)));
            json!({"M": members.collect::<serde_json::Map<_, _>>()})
        }
        Some(Node::Null) | None => json!({"NULL": true}),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_a_queue_of_this_region_and_account_is_a_target() {
        for (url, expected) in [
            ("http://127.0.0.1:8080/000000000000/q", Some("q")),
            (
                "https://sqs.us-east-1.amazonaws.com/000000000000/q-1",
                Some("q-1"),
            ),
            ("https://sqs.eu-west-1.amazonaws.com/000000000000/q", None),
            ("https://sqs.us-east-1.amazonaws.com/111111111111/q", None),
            ("https://sqs.us-east-1.amazonaws.com/000000000000/q/", None),
            (
                "https://sqs.us-east-1.amazonaws.com/000000000000/q.fifo",
                None,
            ),
            ("ftp://h/000000000000/q", None),
        ] {
            assert_eq!(queue(url, "us-east-1", "000000000000"), expected, "{url}");
        }
    }

    #[test]
    fn a_deep_message_becomes_a_refusable_attribute() {
        let mut json = Json::default();
        let value = json.read(format!("{}{}", "[".repeat(9000), "]".repeat(9000)).as_bytes());
        assert!(value.is_some());
        let mut depth = 0;
        let mut at = &attribute(&json, value, 0);
        while let Some(inner) = at["L"].get(0) {
            (depth, at) = (depth + 1, inner);
        }
        assert_eq!(depth, 41);
    }
}
