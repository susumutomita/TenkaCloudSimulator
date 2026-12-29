use super::{Error, Policy, Result, fmt};
use serde::de::{self, DeserializeSeed, MapAccess, SeqAccess, Visitor};
use std::collections::BTreeMap;
use std::collections::BTreeSet;
use tenka_sim_rules::policy::{Node, lower, validate};

type Fields = BTreeMap<String, Node>;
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
    fn visit_i64<E>(self, _: i64) -> std::result::Result<Node, E> {
        Ok(Node::Number)
    }
    fn visit_u64<E>(self, _: u64) -> std::result::Result<Node, E> {
        Ok(Node::Number)
    }
    fn visit_f64<E>(self, _: f64) -> std::result::Result<Node, E> {
        Ok(Node::Number)
    }
    fn visit_bool<E>(self, _: bool) -> std::result::Result<Node, E> {
        Ok(Node::Bool)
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
            if !seen.insert(lower(&name)) {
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
// encoding/json.Token reports a byte and scanner state, without source coordinates.
fn syntax(raw: &[u8], e: serde_json::Error) -> String {
    let message = e.to_string();
    let kind = message.split(" at line ").next().unwrap_or_default();
    if e.is_eof() {
        return if kind.contains("string") {
            "unexpected EOF"
        } else {
            "EOF"
        }
        .into();
    }
    let line = raw
        .split(|b| *b == b'\n')
        .nth(e.line().saturating_sub(1))
        .unwrap_or_default();
    let index = e.column().saturating_sub(1);
    let Some(&b) = line.get(index) else {
        return kind.into();
    };
    let bad = format!("invalid character {:?}", char::from(b));
    match kind {
        "expected ident" => {
            for word in ["null", "true", "false"] {
                for i in 1..word.len() {
                    if index >= i && line[index - i..index] == word.as_bytes()[..i] {
                        return format!(
                            "{bad} in literal {word} (expecting {:?})",
                            char::from(word.as_bytes()[i])
                        );
                    }
                }
            }
            bad
        }
        "key must be a string" => bad,
        "expected value" | "trailing comma" => format!("{bad} looking for beginning of value"),
        "expected `:`" => format!("{bad} after object key"),
        _ => kind.into(),
    }
}
pub(super) fn document(bytes: &[u8], role: bool) -> Result<Policy> {
    let mut decoder = serde_json::Deserializer::from_slice(bytes);
    let root = Read(0).deserialize(&mut decoder).map_err(|e| {
        invalid(&format!(
            "unsupported or invalid policy: {}",
            syntax(bytes, e)
        ))
    })?;
    decoder
        .end()
        .map_err(|_| invalid("unsupported or invalid policy: trailing policy data"))?;
    validate(root, role).map(Policy).map_err(Error::Invalid)
}
