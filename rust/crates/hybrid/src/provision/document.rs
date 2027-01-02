//! Turns the text of a template into a tree or into values.
use super::{
    error::{Error, Result, refuse},
    json::{self, Json},
    value::{Pattern, pattern},
    yaml::{self, Kind, Node, Style},
};
use std::sync::LazyLock;
use tenka_sim_rules::cfn::{Object, Value};

/// Reads a text that is JSON. A JSON object with a comment or another document after
/// it is YAML. Bytes that are not UTF-8 and half of a character have no exact form.
fn read_json(source: &[u8]) -> Result<Option<Json>> {
    match json::parse(source) {
        Some(text) if !text.whole || std::str::from_utf8(source).is_err() => {
            Err(Error::Unsupported(
                "a text with bytes that are not UTF-8, or with half of a surrogate pair".into(),
            ))
        }
        found => Ok(found.map(|text| text.json)),
    }
}

/// Reads the whole text as the tree of one document. The YAML reader lacks some
/// escapes of JSON, such as `\/` and the pair `\ud83d\ude80`.
pub fn document(source: &[u8]) -> Result<Node> {
    match read_json(source)? {
        Some(json) => {
            let mut root = Node::new(Kind::Document, "", String::new());
            root.content.push(json_node(json));
            Ok(root)
        }
        None => yaml::document(source).map_err(Error::Unsupported),
    }
}

/// The nodes have the tags that the YAML reader gives to the same text.
fn json_node(json: Json) -> Node {
    let plain = |value: String| Node::new(Kind::Scalar, "", value);
    let mut node = match json {
        Json::Null => plain("null".into()),
        Json::Bool(value) => plain(value.to_string()),
        Json::Number(text) => plain(text),
        Json::String(text) => Node {
            style: Style::DoubleQuoted,
            ..plain(text)
        },
        Json::Array(items) => Node {
            style: Style::Flow,
            content: items.into_iter().map(json_node).collect(),
            ..Node::new(Kind::Sequence, "", String::new())
        },
        Json::Object(members) => Node {
            style: Style::Flow,
            content: members
                .into_iter()
                .flat_map(|(name, value)| [json_node(Json::String(name)), json_node(value)])
                .collect(),
            ..Node::new(Kind::Mapping, "", String::new())
        },
    };
    node.tag = node.short_tag();
    node
}

/// Reads the whole text with one reader.
pub(super) fn decode(source: &[u8]) -> Result<Object> {
    let value = match read_json(source)? {
        Some(Json::Null) => return Ok(Object::new()),
        Some(json @ Json::Object(_)) if json.repeats_a_key() => return Err(Error::Duplicate),
        Some(json) => Value::from(json),
        None => match document(source)?.content.pop() {
            Some(root) => from_yaml(root)?,
            None => Value::Null,
        },
    };
    match value {
        Value::Object(document) => Ok(document),
        _ => refuse("template is not an object"),
    }
}

/// Produces the JSON form of a template. Dates without quotes stay text, as
/// CloudFormation treats a policy Version.
fn from_yaml(node: Node) -> Result<Value> {
    if node.kind == Kind::Alias || !node.anchor.is_empty() {
        let text = format!("an anchor or alias on line {}", node.line);
        return Err(Error::Unsupported(text));
    }
    let function = function(&node).map(str::to_owned);
    let value = yaml_value(node)?;
    let Some(name) = function.filter(|name| !name.is_empty()) else {
        return Ok(value);
    };
    let (name, value) = match (name.as_str(), value) {
        ("Ref" | "Condition", value) => (name, value),
        ("GetAtt", Value::String(text)) => {
            let (resource, attribute) = text.split_once('.').unwrap_or((&text, ""));
            let parts = [resource, attribute].map(|part| Value::String(part.into()));
            ("Fn::GetAtt".into(), Value::Array(parts.into()))
        }
        (_, value) => (format!("Fn::{name}"), value),
    };
    Ok(Value::Object(Object::from([(name, value)])))
}

/// The name behind a short tag such as `!Sub`. A lone `!` has an empty one.
fn function(node: &Node) -> Option<&str> {
    let name = node.tag.strip_prefix('!')?;
    (!name.starts_with('!')).then_some(name)
}

/// Accepts the standard tags that JSON has a form for. A short tag is a function, and
/// its argument is a collection or text.
fn yaml_value(node: Node) -> Result<Value> {
    let is_function = function(&node).is_some();
    let unsupported = |node: &Node| {
        Err(Error::Unsupported(format!(
            "the tag {} with this value on line {}",
            node.tag, node.line
        )))
    };
    match node.kind {
        Kind::Mapping => {
            if !is_function && node.tag != "!!map" {
                return unsupported(&node);
            }
            let mut result = Object::new();
            let mut content = node.content.into_iter();
            while let (Some(name), Some(value)) = (content.next(), content.next()) {
                if name.kind != Kind::Scalar
                    || !name.anchor.is_empty()
                    || name.tag == "!!merge"
                    || !name.tag.starts_with("!!")
                    || name.tagged && name.tag != "!!str"
                {
                    return Err(Error::Unsupported(format!(
                        "a key on line {} is not plain text",
                        name.line
                    )));
                }
                if result.contains_key(&name.value) {
                    return Err(Error::Duplicate);
                }
                result.insert(name.value, from_yaml(value)?);
            }
            return Ok(Value::Object(result));
        }
        Kind::Sequence => {
            if !is_function && node.tag != "!!seq" {
                return unsupported(&node);
            }
            let items: Result<_> = node.content.into_iter().map(from_yaml).collect();
            return items.map(Value::Array);
        }
        _ => {}
    }
    let text = node.value.as_str();
    Ok(match node.tag.as_str() {
        "!!str" => Value::String(node.value),
        _ if is_function => Value::String(node.value),
        "!!timestamp" if !node.tagged => Value::String(node.value),
        "!!bool" if matches!(text, "true" | "True" | "TRUE") => Value::Bool(true),
        "!!bool" if matches!(text, "false" | "False" | "FALSE") => Value::Bool(false),
        "!!null" if matches!(text, "" | "~" | "null" | "Null" | "NULL") => Value::Null,
        "!!int" | "!!float" => return yaml_number(node),
        _ => return unsupported(&node),
    })
}

/// A number that CloudFormation turns back into the same text.
pub(super) fn is_exact_number(text: &str) -> bool {
    static EXACT: Pattern =
        LazyLock::new(|| pattern(r"^-?(0|[1-9][0-9]{0,8})(\.0|\.[0-9]{0,2}[1-9])?$"));
    EXACT.is_match(text)
}

/// A number in the one spelling that JSON has.
pub(super) fn is_json_number(text: &str) -> bool {
    static NUMBER: Pattern =
        LazyLock::new(|| pattern(r"^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$"));
    NUMBER.is_match(text)
}

/// Keeps what the author wrote. CloudFormation passes plain YAML such as 010 or 1.50
/// on as text, but shortens a number in JSON.
fn yaml_number(node: Node) -> Result<Value> {
    let text = &node.value;
    if is_exact_number(text) && text != "-0" && (node.tag == "!!float" || !text.contains('.')) {
        Ok(Value::Number(node.value))
    } else if !node.tagged {
        Ok(Value::String(node.value))
    } else {
        Err(Error::Unsupported(format!(
            "the number {text} on line {}",
            node.line
        )))
    }
}
