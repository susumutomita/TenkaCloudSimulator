use super::{BTreeMap, Conditions, Error, Policy, Result, Statement, fmt};
use serde::de::{self, DeserializeSeed, MapAccess, SeqAccess, Visitor};
use std::collections::BTreeSet;

type Fields = BTreeMap<String, Node>;
enum Node {
    Text(String),
    Object(Fields),
    Array(Vec<Node>),
    Null,
}

// Never deserialize through serde_json::Value: a second field would have
// already replaced the first one by the time we validated the policy.
#[derive(Clone, Copy)]
struct Read(u8);
impl<'de> DeserializeSeed<'de> for Read {
    type Value = Node;
    fn deserialize<D: de::Deserializer<'de>>(self, d: D) -> std::result::Result<Node, D::Error> {
        if self.0 > 32 {
            return Err(de::Error::custom("policy nesting exceeds limit"));
        }
        d.deserialize_any(self)
    }
}
impl<'de> Visitor<'de> for Read {
    type Value = Node;
    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("policy string, object or list")
    }
    fn visit_str<E>(self, v: &str) -> std::result::Result<Node, E> {
        Ok(Node::Text(v.to_owned()))
    }
    fn visit_unit<E>(self) -> std::result::Result<Node, E> {
        Ok(Node::Null)
    }
    fn visit_seq<S: SeqAccess<'de>>(self, mut seq: S) -> std::result::Result<Node, S::Error> {
        let mut items = Vec::new();
        while let Some(item) = seq.next_element_seed(Read(self.0 + 1))? {
            items.push(item)
        }
        Ok(Node::Array(items))
    }
    fn visit_map<M: MapAccess<'de>>(self, mut map: M) -> std::result::Result<Node, M::Error> {
        let mut fields = Fields::new();
        let mut seen = BTreeSet::new();
        while let Some(name) = map.next_key::<String>()? {
            if !seen.insert(name.to_lowercase()) {
                return Err(de::Error::custom("duplicate policy field"));
            }
            fields.insert(name, map.next_value_seed(Read(self.0 + 1))?);
        }
        Ok(Node::Object(fields))
    }
}
fn invalid(msg: &str) -> Error {
    Error::Invalid(msg.into())
}
fn fields(node: Node, allowed: &[&str]) -> Result<Fields> {
    let Node::Object(fields) = node else {
        return Err(invalid("expected policy object"));
    };
    fields
        .into_iter()
        .map(|(key, value)| {
            let name = key.to_ascii_lowercase();
            if !allowed.contains(&name.as_str()) {
                return Err(invalid(&format!(
                    "unsupported or invalid policy: json: unknown field {key:?}"
                )));
            }
            Ok((name, value))
        })
        .collect()
}
fn string(node: Node) -> Result<String> {
    match node {
        Node::Text(s) => Ok(s),
        Node::Null => Ok(String::new()),
        _ => Err(invalid("expected string")),
    }
}
fn strings(node: Node) -> Result<Vec<String>> {
    match node {
        Node::Array(items) => items.into_iter().map(string).collect(),
        value => Ok(vec![string(value)?]),
    }
}
fn resource_variables_supported(mut pattern: &str) -> bool {
    while let Some((_, suffix)) = pattern.split_once("${") {
        let Some((name, rest)) = suffix.split_once('}') else {
            return false;
        };
        if !name.eq_ignore_ascii_case("aws:userid") {
            return false;
        }
        pattern = rest;
    }
    true
}

fn variable_supported(pattern: &str) -> bool {
    !pattern
        .to_lowercase()
        .replace("${aws:userid}", "")
        .contains("${")
}
fn supported(key: &str) -> bool {
    let key = key.to_lowercase();
    matches!(
        key.as_str(),
        "aws:userid" | "iam:passedtoservice" | "iam:permissionsboundary" | "iam:policyarn"
    ) || key.len() <= 256
        && [
            "aws:resourcetag/",
            "aws:requesttag/",
            "ec2:resourcetag/",
            "ssm:resourcetag/",
        ]
        .iter()
        .any(|prefix| key.starts_with(prefix) && key.len() > prefix.len())
}

fn conditions(node: Node) -> Result<Conditions> {
    let Node::Object(ops) = node else {
        return Err(invalid("Condition must be an object"));
    };
    if ops.is_empty() {
        return Err(invalid("empty Condition is unsupported"));
    }
    if ops.len() > 4 {
        return Err(invalid("unsupported condition count"));
    }
    let mut out = Conditions::new();
    for (op, node) in ops {
        if !matches!(
            op.as_str(),
            "StringEquals" | "StringLike" | "ArnLike" | "ArnEquals"
        ) {
            return Err(invalid(&format!("unsupported condition operator {op}")));
        }
        let Node::Object(terms) = node else {
            return Err(invalid("condition operator requires an object"));
        };
        if !(1..=16).contains(&terms.len()) {
            return Err(invalid("invalid condition key count"));
        }
        let mut entries = BTreeMap::new();
        for (key, node) in terms {
            if !supported(&key) {
                return Err(invalid("unsupported or repeated condition key"));
            }
            if matches!(node, Node::Null) {
                return Err(invalid("null condition value"));
            }
            let values = strings(node)?;
            if !(1..=16).contains(&values.len()) {
                return Err(invalid("invalid condition values"));
            }
            for value in &values {
                if value.len() > 1024 || value.contains('\0') {
                    return Err(invalid("invalid condition value"));
                }
                if !variable_supported(value) {
                    return Err(invalid("unsupported policy variable"));
                }
                if op.starts_with("Arn") {
                    let parts: Vec<_> = value.splitn(6, ':').collect();
                    if parts.len() != 6 || parts[..5].iter().any(|s| s.contains('$')) {
                        return Err(invalid(&format!(
                            "{op} needs an ARN of six parts, each of which can have wildcards"
                        )));
                    }
                }
            }
            entries.insert(key, values);
        }
        out.insert(op, entries);
    }
    Ok(out)
}
fn statement(node: Node) -> Result<Statement> {
    let mut fields = fields(node, &["sid", "effect", "action", "resource", "condition"])?;
    let sid = string(fields.remove("sid").unwrap_or(Node::Null))?;
    let effect = string(fields.remove("effect").unwrap_or(Node::Null))?;
    if !matches!(effect.as_str(), "Allow" | "Deny") {
        return Err(invalid("Effect must be Allow or Deny"));
    }
    let resource = fields
        .remove("resource")
        .map(strings)
        .transpose()?
        .unwrap_or_default();
    let action = fields
        .remove("action")
        .map(strings)
        .transpose()?
        .unwrap_or_default();
    if resource.iter().any(|v| !resource_variables_supported(v)) {
        return Err(invalid("unsupported resource policy variable"));
    }
    if action.iter().any(|v| v.contains("${")) {
        return Err(invalid("policy variables are unsupported in Action"));
    }
    let condition = fields
        .remove("condition")
        .map(conditions)
        .transpose()?
        .unwrap_or_default();
    for list in [&action, &resource] {
        if !(1..=100).contains(&list.len()) {
            return Err(invalid("Action and Resource require 1–100 values"));
        }
        if list.iter().any(|v| !(1..=1024).contains(&v.len())) {
            return Err(invalid("policy patterns must be 1–1024 bytes"));
        }
    }
    Ok(Statement {
        sid,
        effect,
        resource,
        action,
        condition,
    })
}
fn statements(node: Option<Node>) -> Result<Option<Vec<Statement>>> {
    let nodes = match node {
        None | Some(Node::Null) => return Ok(None),
        Some(Node::Array(nodes)) => nodes,
        Some(one) => vec![one],
    };
    if nodes.len() > 100 {
        return Err(invalid(LIMIT));
    }
    nodes
        .into_iter()
        .map(statement)
        .collect::<Result<_>>()
        .map(Some)
}
const LIMIT: &str = "use Version 2012-10-17 and 1–100 identity-policy statements";
pub(super) fn document(bytes: &[u8], role: bool) -> Result<Policy> {
    let mut decoder = serde_json::Deserializer::from_slice(bytes);
    let root = Read(0)
        .deserialize(&mut decoder)
        .map_err(|e| invalid(&format!("unsupported or invalid policy: {e}")))?;
    decoder
        .end()
        .map_err(|_| invalid("unsupported or invalid policy: trailing policy data"))?;
    let mut fields = fields(
        root,
        if role {
            &["version", "statement", "boundary"]
        } else {
            &["version", "statement"]
        },
    )?;
    let version = string(fields.remove("version").unwrap_or(Node::Null))?;
    let boundary = statements(fields.remove("boundary"))?;
    let statement = statements(fields.remove("statement"))?;
    if version != "2012-10-17"
        || boundary.as_ref().is_some_and(Vec::is_empty)
        || (boundary.is_none() && statement.as_ref().is_none_or(Vec::is_empty))
    {
        return Err(invalid(LIMIT));
    }
    Ok(Policy {
        version,
        statement,
        boundary,
    })
}
