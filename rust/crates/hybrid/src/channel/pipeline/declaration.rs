//! The declaration of a pipeline, its name and its tags, as plain values.
use crate::{
    channel::{
        asks::StackAction,
        read::{list, pairs, text},
        request::CustomRequest,
    },
    provision::{Fault, new_fault},
};
use serde_json::{Map, Value, json};
use sha2::{Digest, Sha256};
use std::collections::BTreeMap;
use time::OffsetDateTime;

pub const CREATES: &str = "CreatePipeline";

type Tags = BTreeMap<String, String>;

pub fn valid_name(name: &str) -> bool {
    let known = |b: u8| b.is_ascii_alphanumeric() || b".@_-".contains(&b);
    (1..=100).contains(&name.len()) && name.bytes().all(known)
}

fn invalid() -> Fault {
    let kind = "invalid properties of a pipeline";
    new_fault(CREATES, "ResourceProperties", kind)
}

/// The properties of AWS::CodePipeline::Pipeline that are no part of the declaration,
/// and the declaration of the CodePipeline API.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Properties {
    pub name: String,
    pub restart: bool,
    pub tags: Tags,
    pub declaration: Map<String, Value>,
}

/// What is no part of the declaration, or has another form there.
const APART: [&str; 8] = [
    "Name",
    "RestartExecutionOnUpdate",
    "Tags",
    "ArtifactStores",
    "DisableInboundStageTransitions",
    "ServiceToken",
    "ServiceTimeout",
    "TenkaSeal",
];

impl Properties {
    /// The members of the declaration have the names of the properties with a small
    /// first letter.
    pub fn parse(properties: &str) -> Result<Self, Fault> {
        let all = serde_json::from_str::<Map<String, Value>>(properties);
        let mut all = all.map_err(|_| invalid())?;
        let none = Value::Null;
        let at = |name: &str| all.get(name).unwrap_or(&none);
        let name = text(at("Name")).ok_or_else(invalid)?;
        let restart = match at("RestartExecutionOnUpdate") {
            Value::Null | Value::Bool(false) | Value::Number(_) => false,
            Value::Bool(true) => true,
            Value::String(text) => match text.as_str() {
                "true" => true,
                text if text == "false" || text.parse::<i64>().is_ok() => false,
                _ => return Err(invalid()),
            },
            _ => return Err(invalid()),
        };
        let tags = pairs(at("Tags"), "Key", "Value").ok_or_else(invalid)?;
        let stores = match at("ArtifactStores") {
            Value::Null => None,
            stores => Some(list(stores, |one| {
                Some((text(&one["Region"])?, one["ArtifactStore"].clone()))
            })),
        };
        for name in APART {
            all.remove(name);
        }
        let Value::Object(mut declaration) = member("", Value::Object(all))? else {
            return Err(invalid());
        };
        if let Some(stores) = stores {
            let stores = stores.ok_or_else(invalid)?.into_iter();
            let stores = stores.map(|(region, store)| Ok((region, member("", store)?)));
            let stores = stores.collect::<Result<Map<_, _>, Fault>>()?;
            declaration.insert("artifactStores".into(), Value::Object(stores));
        }
        Ok(Self {
            name,
            restart,
            tags: tags.into_iter().collect(),
            declaration,
        })
    }

    pub fn input(&self) -> Value {
        let mut declaration = self.declaration.clone();
        declaration.insert("name".into(), self.name.as_str().into());
        json!({"pipeline": declaration})
    }
}

/// Converts one value. A custom resource gets every number as text.
fn member(name: &str, value: Value) -> Result<Value, Fault> {
    match value {
        Value::Object(members) if name == "Configuration" => {
            let texts = members.into_iter().map(|(key, one)| {
                let one = match one {
                    Value::String(text) => text,
                    Value::Bool(one) => one.to_string(),
                    Value::Number(one) => printed(one.as_f64().ok_or_else(invalid)?),
                    _ => return Err(invalid()),
                };
                Ok((key, one.into()))
            });
            texts.collect::<Result<_, _>>().map(Value::Object)
        }
        Value::Object(members) => {
            let members = members.into_iter().map(|(key, one)| {
                let mut letters = key.chars();
                let first = letters.next().ok_or_else(invalid)?.to_ascii_lowercase();
                let small = format!("{first}{}", letters.as_str());
                Ok((small, member(&key, one)?))
            });
            members.collect::<Result<_, _>>().map(Value::Object)
        }
        Value::Array(items) => {
            let items = items.into_iter().map(|one| member(name, one));
            items.collect::<Result<_, _>>().map(Value::Array)
        }
        Value::String(text) if name == "RunOrder" || name == "TimeoutInMinutes" => {
            let number = text.parse::<i64>().map_err(|_| invalid())?;
            Ok(number.into())
        }
        value => Ok(value),
    }
}

/// A number as Go prints it: large and small ones with an exponent of two digits.
fn printed(number: f64) -> String {
    let short = format!("{number:e}");
    let Some((digits, exponent)) = short.split_once('e') else {
        return short;
    };
    match exponent.parse::<i32>() {
        Ok(exponent) if !(-4..6).contains(&exponent) && number != 0.0 => {
            let sign = if exponent < 0 { '-' } else { '+' };
            format!("{digits}e{sign}{:02}", exponent.unsigned_abs())
        }
        _ => number.to_string(),
    }
}

fn stack_name(request: &CustomRequest) -> &str {
    let name = request.stack.split_once(":stack/");
    let name = name.map_or("", |(_, name)| name);
    name.split('/').next().unwrap_or_default()
}

/// The same for every delivery of a request.
pub fn fingerprint(request: &CustomRequest) -> [u8; 32] {
    let CustomRequest {
        stack, logical, id, ..
    } = request;
    Sha256::digest(format!("{stack}\n{logical}\n{id}")).into()
}

/// The name of a pipeline whose template states none.
pub fn new_name(request: &CustomRequest) -> String {
    const LETTERS: &[u8; 32] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
    let bits = fingerprint(request)
        .iter()
        .take(8)
        .fold(0_u64, |bits, byte| bits << 8 | u64::from(*byte));
    let letter = |at: usize| char::from(LETTERS[(bits >> (59 - 5 * at)) as usize & 31]);
    let end = (0..12).map(letter).collect::<String>();
    let mut start = format!("{}-{}", stack_name(request), request.logical);
    let room = 100 - 1 - end.len();
    let cut = (0..=room.min(start.len())).rev();
    let cut = cut.into_iter().find(|at| start.is_char_boundary(*at));
    start.truncate(cut.unwrap_or_default());
    format!("{start}-{end}")
}

/// The tags that CloudFormation sets itself.
pub fn stack_tags(request: &CustomRequest) -> Tags {
    [
        ("aws:cloudformation:stack-id", request.stack.as_str()),
        ("aws:cloudformation:stack-name", stack_name(request)),
        ("aws:cloudformation:logical-id", &request.logical),
    ]
    .map(|(key, value)| (key.to_owned(), value.to_owned()))
    .into()
}

pub fn tag_list(tags: &Tags) -> Value {
    let tags = tags.iter();
    tags.map(|(key, value)| json!({"key": key, "value": value}))
        .collect()
}

/// A pipeline that exists.
#[derive(Clone, Debug)]
pub struct Present {
    pub arn: String,
    pub name: String,
    pub version: String,
    pub created: OffsetDateTime,
    /// Without the name.
    pub declaration: Map<String, Value>,
    pub tags: Tags,
}

impl Present {
    /// Whether CloudFormation created the pipeline for a resource. It sets these tags,
    /// and no other caller can.
    pub fn made_for(&self, request: &CustomRequest) -> bool {
        let own = stack_tags(request);
        own.iter()
            .all(|(key, value)| self.tags.get(key) == Some(value))
    }

    /// Whether the pipeline has this declaration already.
    fn is(&self, declaration: &Map<String, Value>) -> bool {
        let plain = |declaration: &Map<String, Value>| {
            let mut declaration = declaration.clone();
            declaration.remove("version");
            let mode = declaration.entry("executionMode").or_insert(Value::Null);
            if mode.is_null() {
                *mode = "SUPERSEDED".into();
            }
            declaration
        };
        plain(&self.declaration) == plain(declaration)
    }
}

/// What AWS asks a caller for that creates or changes a pipeline with this declaration.
pub fn actions(
    name: &'static str,
    arn: &str,
    declaration: &Map<String, Value>,
) -> Vec<StackAction> {
    let pass = |role: &str, service: &str| {
        StackAction::new("iam:PassRole", role).stating("iam:passedtoservice", service)
    };
    let text = |value: &Value| value.as_str().unwrap_or_default().to_owned();
    let role = declaration.get("roleArn").map(text).unwrap_or_default();
    let mut needed = vec![
        StackAction::new(name, arn),
        pass(&role, "codepipeline.amazonaws.com"),
    ];
    let items = |value: &Value| value.as_array().cloned().unwrap_or_default();
    let stages = declaration.get("stages").map(items).unwrap_or_default();
    for action in stages.iter().flat_map(|stage| items(&stage["actions"])) {
        let configuration = &action["configuration"];
        let connection = text(&configuration["ConnectionArn"]);
        let role = text(&configuration["RoleArn"]);
        match action["actionTypeId"]["provider"].as_str() {
            Some("CodeStarSourceConnection") if !connection.is_empty() => {
                let key = "codestar-connections:passedtoservice";
                let pass = StackAction::new("codestar-connections:PassConnection", connection);
                needed.push(pass.stating(key, "codepipeline.amazonaws.com"));
            }
            Some("CloudFormation") if !role.is_empty() => {
                needed.push(pass(&role, "cloudformation.amazonaws.com"));
            }
            _ => {}
        }
    }
    needed
}

/// The changes that are left for a pipeline that exists.
#[derive(Debug, Default, PartialEq)]
pub struct Left {
    pub declaration: bool,
    pub restart: bool,
    pub added: Tags,
    pub removed: Vec<String>,
}

impl Left {
    /// So the rollback of a refused change needs no permission. An earlier delivery of
    /// this request can have changed the declaration and ended before the start. A
    /// pipeline that this request made has started by itself.
    pub fn of(
        present: &Present,
        wanted: &Properties,
        request: &CustomRequest,
        status: &str,
    ) -> Self {
        let declaration = !present.is(&wanted.declaration);
        let declared = || {
            Properties::parse(&request.old).is_ok_and(|old| old.declaration != wanted.declaration)
        };
        let own = present
            .tags
            .iter()
            .filter(|(key, _)| !key.starts_with("aws:"));
        let removed = own.filter(|(key, _)| !wanted.tags.contains_key(*key));
        let mut added = wanted.tags.clone();
        added.retain(|key, value| key.starts_with("aws:") || present.tags.get(key) != Some(value));
        Self {
            declaration,
            restart: wanted.restart
                && status == "UPDATE_IN_PROGRESS"
                && present.name == request.physical
                && (declaration || declared()),
            added,
            removed: removed.map(|(key, _)| key.clone()).collect(),
        }
    }
}

#[test]
fn a_pipeline_gets_a_name_and_only_the_changes_that_are_left() {
    let request = |old: &str| CustomRequest {
        change: None,
        answer_to: String::new(),
        stack: "arn:aws:cloudformation:us-east-1:123456789012:stack/harbor/id".into(),
        id: "request".into(),
        kind: String::new(),
        logical: "Ships".into(),
        physical: "ships".into(),
        properties: String::new(),
        old: old.into(),
        sent: OffsetDateTime::UNIX_EPOCH,
    };
    let text = r#"{"Name": "ships", "RestartExecutionOnUpdate": "true", "Tags": [{"Key": "team", "Value": "blue"}],
        "RoleArn": "role", "TenkaSeal": "x", "Stages": [{"Name": "Build", "Actions": [{"RunOrder": "1",
        "ActionTypeId": {"Provider": "CloudFormation"}, "Configuration": {"RoleArn": "second", "Count": 1234567, "On": true}}]}]}"#;
    let wanted = Properties::parse(text).unwrap();
    let action = &wanted.declaration["stages"][0]["actions"][0];
    assert_eq!(action["runOrder"], 1);
    assert_eq!(
        action["configuration"],
        json!({"RoleArn": "second", "Count": "1.234567e+06", "On": "true"})
    );
    let needed = actions("codepipeline:UpdatePipeline", "arn", &wanted.declaration);
    let needed = needed.iter().map(|one| one.resource.as_str());
    assert_eq!(Vec::from_iter(needed), ["arn", "role", "second"]);
    let request = request(text);
    let name = new_name(&request);
    assert!(
        valid_name(&name) && name.starts_with("harbor-Ships-"),
        "{name}"
    );
    assert_eq!(name.len(), "harbor-Ships-".len() + 12);
    let mut declaration = wanted.declaration.clone();
    declaration.insert("version".into(), 3.into());
    declaration.insert("executionMode".into(), "SUPERSEDED".into());
    let mut present = Present {
        arn: "arn".into(),
        name: "ships".into(),
        version: "3".into(),
        created: OffsetDateTime::UNIX_EPOCH,
        declaration,
        tags: stack_tags(&request),
    };
    present.tags.insert("old".into(), "1".into());
    let left = Left::of(&present, &wanted, &request, "UPDATE_IN_PROGRESS");
    assert!(!left.declaration && !left.restart && left.removed == ["old"]);
    assert_eq!(left.added, wanted.tags);
    assert!(present.made_for(&request));
}
