//! Whether a resource policy lets an AWS service in.
use super::policy::{Members, members, texts};
use crate::provision::json::{self, Json, folded};

/// The account of this simulator.
pub const LOCAL_ACCOUNT: &str = "000000000000";

/// A request that an AWS service makes for a resource of this account.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct ServiceRequest<'a> {
    pub service: &'a str,
    pub action: &'a str,
    /// Empty for the trust policy of a role.
    pub resource: &'a str,
    /// The ARN of the resource that the service works for, or empty.
    pub source: &'a str,
}

/// How much of a request a part of a policy covers.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Cover {
    Yes,
    No,
    /// It has a form that is not evaluated here.
    Unknown,
}

impl ServiceRequest<'_> {
    /// Whether a resource policy allows the request. A statement of a form that is
    /// not evaluated here allows nothing, and denies the request if its effect is
    /// Deny.
    pub fn grants(&self, document: &str) -> bool {
        let Some(policy) = json::parse(document.as_bytes()) else {
            return false;
        };
        let statements: Option<Vec<_>> = match policy.json.field("Statement") {
            Some(Json::Array(items)) => items.iter().map(|item| members(Some(item))).collect(),
            Some(Json::Null) | None => None,
            one => members(one).map(|one| vec![one]),
        };
        let mut allowed = false;
        for statement in statements.unwrap_or_default() {
            let cover = self.covered(&statement);
            let allow =
                matches!(statement.get("Effect"), Some(Json::String(effect)) if effect == "Allow");
            if !allow && cover != Cover::No {
                return false;
            }
            allowed |= cover == Cover::Yes;
        }
        allowed
    }

    fn covered(&self, statement: &Members<'_>) -> Cover {
        let mut known = statement.keys().all(|field| match *field {
            "Sid" | "Effect" | "Principal" | "Action" | "Condition" => true,
            "Resource" => !self.resource.is_empty(),
            _ => false,
        });
        let mut list = |json: Option<&&Json>| match json.map(|json| texts(json)) {
            Some(None) => {
                known = false;
                Vec::new()
            }
            found => found
                .flatten()
                .unwrap_or_default()
                .into_iter()
                .map(str::to_owned)
                .collect(),
        };
        // AWS does not document that "*" lets a service in. It can still deny.
        let named = statement.get("Principal").copied();
        let everyone = matches!(named, Some(Json::String(name)) if name == "*");
        let principals = members(named);
        let services: Vec<String> = list(principals.as_ref().and_then(|all| all.get("Service")));
        let actions = list(statement.get("Action"));
        let resources = list(statement.get("Resource"));
        known &= everyone || principals.is_some();
        let asked = self.action.to_lowercase();
        let applies = (everyone || services.iter().any(|name| name == self.service))
            && actions
                .iter()
                .any(|pattern| glob(&pattern.to_lowercase(), &asked))
            && (self.resource.is_empty()
                || resources.iter().any(|pattern| glob(pattern, self.resource)));
        let met = if applies {
            self.meets(statement.get("Condition").copied())
        } else {
            Cover::No
        };
        match met {
            _ if !known => Cover::Unknown,
            Cover::Yes if everyone => Cover::Unknown,
            met => met,
        }
    }

    /// Evaluates the keys that AWS documents against a confused deputy. What is
    /// unknown comes before what is not met, whatever their order is.
    fn meets(&self, conditions: Option<&Json>) -> Cover {
        if conditions.is_none() {
            return Cover::Yes;
        }
        let Some(operators) = members(conditions) else {
            return Cover::Unknown;
        };
        let mut met = Cover::Yes;
        for (operator, terms) in operators {
            let compare = match operator.strip_suffix("IfExists").unwrap_or(operator) {
                "StringEquals" => |pattern: &str, value: &str| pattern == value,
                "StringLike" => glob,
                "ArnEquals" | "ArnLike" => arn_like,
                "Bool" => folded,
                _ => return Cover::Unknown,
            };
            let Some(terms) = members(Some(terms)) else {
                return Cover::Unknown;
            };
            for (key, patterns) in terms {
                let value = match key.to_lowercase().as_str() {
                    "aws:sourceaccount" => LOCAL_ACCOUNT,
                    "aws:sourcearn" => self.source,
                    "aws:securetransport" => "true",
                    _ => return Cover::Unknown,
                };
                let patterns = texts(patterns).filter(|_| !value.is_empty());
                match patterns {
                    Some(patterns) if !patterns.iter().any(|pattern| pattern.contains("${")) => {
                        if !patterns.iter().any(|pattern| compare(pattern, value)) {
                            met = Cover::No;
                        }
                    }
                    // The request has the key, but its value is unknown here.
                    _ => return Cover::Unknown,
                }
            }
        }
        met
    }
}

/// Compares a value with a pattern of "*" and "?".
pub fn glob(pattern: &str, value: &str) -> bool {
    matches(pattern.as_bytes(), value.as_bytes(), b'*', b'?')
}

/// The same for a pattern of bytes or of characters. `any` stands for any number of
/// them and `one` for one.
pub fn matches<T: PartialEq>(pattern: &[T], value: &[T], any: T, one: T) -> bool {
    let (mut p, mut v) = (0, 0);
    let mut star = None;
    while let Some(part) = value.get(v) {
        match (pattern.get(p), star) {
            (Some(wanted), _) if *wanted == any => {
                star = Some((p, v));
                p += 1;
            }
            (Some(wanted), _) if *wanted == one || wanted == part => {
                p += 1;
                v += 1;
            }
            (_, Some((at, mark))) => {
                star = Some((at, mark + 1));
                (p, v) = (at + 1, mark + 1);
            }
            (_, None) => return false,
        }
    }
    pattern[p..].iter().all(|wanted| *wanted == any)
}

/// Compares the six parts of two ARNs, because a wildcard does not reach beyond a
/// colon between them.
pub fn arn_like(pattern: &str, value: &str) -> bool {
    let patterns: Vec<_> = pattern.splitn(6, ':').collect();
    let values: Vec<_> = value.splitn(6, ':').collect();
    patterns.len() == 6
        && values.len() == 6
        && patterns
            .iter()
            .zip(values)
            .all(|(pattern, value)| glob(pattern, value))
}

#[test]
fn a_service_needs_a_grant() {
    let project = "arn:aws:codebuild:us-east-1:000000000000:project/tide";
    let build = ServiceRequest {
        service: "codebuild.amazonaws.com",
        action: "sts:AssumeRole",
        source: project,
        ..ServiceRequest::default()
    };
    let topic = ServiceRequest {
        service: "events.amazonaws.com",
        action: "sns:Publish",
        resource: "arn:aws:sns:us-east-1:000000000000:tides",
        source: "arn:aws:events:us-east-1:000000000000:rule/tide",
    };
    let statement = |effect: &str, principal: &str, more: String| {
        format!(r#"{{"Effect":"{effect}","Principal":{principal},{more}}}"#)
    };
    let assume = |conditions: &str| {
        let conditions = match conditions {
            "" => String::new(),
            some => format!(r#","Condition":{{{some}}}"#),
        };
        format!(r#""Action":"sts:AssumeRole"{conditions}"#)
    };
    let publish = |more: &str| {
        format!(
            r#""Action":["SNS:Pub*"],"Resource":"arn:aws:sns:us-east-1:000000000000:tides"{more}"#
        )
    };
    let builds = r#"{"Service":"codebuild.amazonaws.com"}"#;
    let events = r#"{"Service":["events.amazonaws.com","sns.amazonaws.com"]}"#;
    let root = r#"{"AWS":"arn:aws:iam::000000000000:root"}"#;
    let allowed = |conditions: &str| vec![statement("Allow", builds, assume(conditions))];
    let denied = |conditions: &str| {
        vec![
            statement("Allow", builds, assume("")),
            statement("Deny", builds, assume(conditions)),
        ]
    };
    let this = format!(r#""ArnEquals":{{"aws:SourceArn":["a","{project}"]}}"#);
    let open = || statement("Allow", events, publish(""));
    let insecure = r#","Condition":{"Bool":{"aws:SecureTransport":"false"}}"#;
    for (request, statements, want) in [
        (build, allowed(""), true),
        (build, vec![statement("Allow", events, assume(""))], false),
        (
            build,
            allowed(&format!(
                r#""StringEquals":{{"aws:SourceAccount":"000000000000"}},{this}"#
            )),
            true,
        ),
        (
            build,
            allowed(
                r#""ArnLike":{"AWS:SourceArn":"arn:aws:codebuild:*:000000000000:project/t?d*"}"#,
            ),
            true,
        ),
        (
            build,
            allowed(r#""ArnLike":{"aws:SourceArn":"arn:aws:codebuild:*:project/tide"}"#),
            false,
        ),
        (
            build,
            allowed(r#""StringEquals":{"aws:SourceAccount":"111111111111"}"#),
            false,
        ),
        (
            build,
            allowed(r#""StringEquals":{"aws:SourceOrgID":"o-1"}"#),
            false,
        ),
        (build, denied(&this), false),
        (
            build,
            denied(
                r#""ArnEquals":{"aws:SourceArn":"arn:aws:codebuild:us-east-1:000000000000:project/wind"}"#,
            ),
            true,
        ),
        (build, denied(r#""Null":{"aws:SourceArn":"true"}"#), false),
        (
            build,
            vec![
                statement("Allow", builds, assume("")),
                statement("Allow", root, assume("")),
            ],
            true,
        ),
        (topic, vec![open()], true),
        (
            topic,
            vec![open(), statement("Deny", r#""*""#, publish(insecure))],
            true,
        ),
        (
            topic,
            vec![open(), statement("Deny", r#""*""#, publish(""))],
            false,
        ),
        (
            topic,
            vec![statement("Allow", r#""*""#, publish(""))],
            false,
        ),
        (
            topic,
            vec![statement(
                "Allow",
                events,
                r#""Action":"sns:Publish","Resource":"arn:aws:sns:us-east-1:000000000000:winds""#
                    .into(),
            )],
            false,
        ),
        (
            topic,
            vec![statement(
                "Allow",
                events,
                r#""NotAction":"sns:Subscribe","Resource":"*""#.into(),
            )],
            false,
        ),
    ] {
        let document = format!(
            r#"{{"Version":"2012-10-17","Statement":[{}]}}"#,
            statements.join(",")
        );
        assert_eq!(request.grants(&document), want, "{document}");
    }
    assert!(build.grants(&format!(r#"{{"Statement":{}}}"#, allowed("")[0])));
    for nothing in [
        "",
        "{}",
        "[]",
        r#"{"Statement":null}"#,
        r#"{"Statement":[null]}"#,
    ] {
        assert!(!build.grants(nothing));
    }
}
