//! Keep exact (including escaped) duplicate keys visible to trust validation.
//! Authorization aggregates use only already validated policy statements.
use super::{Result, failure, rules};
use serde::{
    Deserialize,
    de::{self, DeserializeSeed, MapAccess, SeqAccess, Visitor},
};
use serde_json::value::RawValue;
use std::fmt;
use tenka_sim_core::policy::Policy;
use tenka_sim_rules::policy::Node;

#[derive(Clone, Copy)]
struct Read(u8);
impl<'de> DeserializeSeed<'de> for Read {
    type Value = Node;
    fn deserialize<D: de::Deserializer<'de>>(self, d: D) -> std::result::Result<Node, D::Error> {
        if self.0 > 32 {
            return Err(de::Error::custom("trust depth"));
        }
        d.deserialize_any(self)
    }
}

impl<'de> Visitor<'de> for Read {
    type Value = Node;
    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("trust document")
    }
    fn visit_unit<E>(self) -> std::result::Result<Node, E> {
        Ok(Node::Null)
    }
    fn visit_str<E>(self, v: &str) -> std::result::Result<Node, E> {
        Ok(Node::Text(v.into()))
    }
    fn visit_map<M: MapAccess<'de>>(self, mut input: M) -> std::result::Result<Node, M::Error> {
        let mut entries = Vec::new();
        while let Some(key) = input.next_key()? {
            entries.push((key, input.next_value_seed(Read(self.0 + 1))?))
        }
        Ok(Node::Object(entries))
    }
    fn visit_seq<S: SeqAccess<'de>>(self, mut input: S) -> std::result::Result<Node, S::Error> {
        let mut entries = Vec::new();
        while let Some(item) = input.next_element_seed(Read(self.0 + 1))? {
            entries.push(item)
        }
        Ok(Node::Array(entries))
    }
}

pub(super) fn trust(raw: &str) -> Result<rules::Trust> {
    if raw.len() > rules::MAX_DOCUMENT {
        return Err(rules::Trust::malformed().into());
    }
    // Apply encoding/json replacement to the validation view only. The
    // transaction and GetRole retain the original escapes, including in Sid.
    let normalized = tenka_sim_core::policy::normalize_json(raw.as_bytes());
    let mut decoder = serde_json::Deserializer::from_slice(&normalized);
    let value = Read(0)
        .deserialize(&mut decoder)
        .map_err(|_| rules::Trust::malformed())?;
    decoder.end().map_err(|_| rules::Trust::malformed())?;
    Ok(rules::Trust::validate(value)?)
}

#[derive(Deserialize)]
struct Normalized<'a> {
    #[serde(rename = "Statement", borrow)]
    statements: Vec<&'a RawValue>,
}

fn statements(raw: &str) -> Result<Vec<String>> {
    let document = Policy::parse(raw.as_bytes())
        .and_then(|p| p.document())
        .map_err(|_| failure())?;
    let normalized: Normalized<'_> = serde_json::from_str(&document).map_err(|_| failure())?;
    Ok(normalized
        .statements
        .into_iter()
        .map(|s| s.get().to_owned())
        .collect())
}

pub(super) fn aggregate<'a>(
    inline: impl Iterator<Item = &'a String>,
    managed: &'a [String],
    boundary: Option<&str>,
) -> Result<Option<String>> {
    let mut all = Vec::new();
    for doc in inline.chain(managed) {
        all.extend(statements(doc)?)
    }
    if all.len() > 100 {
        return Err(rules::Error::limit("Local role aggregates support100 statements.").into());
    }
    if all.is_empty() && boundary.is_none() {
        return Ok(None);
    }
    let mut document = format!(
        r#"{{"Version":"2012-10-17","Statement":[{}]"#,
        all.join(",")
    );
    if let Some(doc) = boundary {
        document.push_str(&format!(r#","Boundary":[{}]"#, statements(doc)?.join(",")))
    }
    document.push('}');
    Ok(Some(document))
}
