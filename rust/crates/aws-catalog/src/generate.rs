//! Declarative catalog substitutions. Insertions are literal, including
//! names that themselves contain a replacement token.
use crate::{raw::Raw, store::Row, value::Canonical};
use anyhow::Result;
use serde_json::Value;
use std::collections::BTreeMap;
use time::OffsetDateTime;
mod id;
pub use id::{Entropy, Generator};
#[cfg(test)]
mod tests;

pub struct Environment<'a> {
    pub region: &'a str,
    pub account: &'a str,
    pub principal: &'a str,
    pub now: OffsetDateTime,
    pub entropy: &'a mut dyn Entropy,
}

impl Environment<'_> {
    fn arn_region(&self) -> &str {
        if self.region == "aws-global" {
            ""
        } else {
            self.region
        }
    }

    pub fn arn(
        &self,
        pattern: &str,
        row: &Row,
        parent: Option<&Row>,
        input: &BTreeMap<String, Raw>,
    ) -> String {
        self.expand(pattern, row, Some((parent, input)))
    }

    fn expand(
        &self,
        mut text: &str,
        row: &Row,
        arn: Option<(Option<&Row>, &BTreeMap<String, Raw>)>,
    ) -> String {
        let mut result = String::new();
        while let Some((before, tail)) = text.split_once('{') {
            result.push_str(before);
            let Some((key, after)) = tail.split_once('}') else {
                result.push('{');
                result.push_str(tail);
                return result;
            };
            let parent = arn.and_then(|(p, _)| p);
            let replacement = match key {
                "partition" => "aws",
                "region" => self.arn_region(),
                "account" => self.account,
                "id" => &row.id,
                "name" => &row.name,
                "parent" if arn.is_some() => parent.map_or("*", |p| &p.id),
                "parentName" if arn.is_some() => parent.map_or("*", |p| &p.name),
                "grandparent" if arn.is_some() => parent
                    .filter(|p| !p.parent.is_empty())
                    .map_or("*", |p| &p.parent),
                _ => {
                    if let Some((_, input)) = arn
                        && let Some((mode, k)) = key.split_once(':')
                        && matches!(mode, "member" | "lower")
                        && !k.is_empty()
                        && k.bytes().all(|b| b.is_ascii_alphanumeric())
                    {
                        let value = match input.get(k) {
                            Some(Raw::String(v)) if !v.is_empty() => v.as_str(),
                            _ => "*",
                        };
                        if mode == "lower" {
                            result.extend(
                                value.chars().map(|c| c.to_lowercase().next().unwrap_or(c)),
                            );
                            text = after;
                            continue;
                        }
                        value
                    } else {
                        result.push('{');
                        text = tail;
                        continue;
                    }
                }
            };
            result.push_str(replacement);
            text = after;
        }
        result.push_str(text);
        result
    }

    pub fn generated(
        &mut self,
        value: &Value,
        row: &Row,
        parent: Option<&Row>,
    ) -> Result<Option<Raw>> {
        Ok(Some(match value {
            Value::Null => return Ok(None),
            Value::Bool(v) => Raw::Bool(*v),
            Value::Number(n) => Raw::Number(n.to_string()),
            Value::Array(a) => {
                let mut out = Vec::new();
                for v in a {
                    if let Some(item) = self.generated(v, row, parent)? {
                        out.push(item);
                    }
                }
                Raw::Array(out)
            }
            Value::Object(o) => {
                let mut out = BTreeMap::new();
                for (k, v) in o {
                    if let Some(item) = self.generated(v, row, parent)? {
                        out.insert(k.clone(), item);
                    }
                }
                Raw::Object(out)
            }
            Value::String(s) => Raw::String(match s.as_str() {
                "$arn" => row.arn.clone(),
                "$id" => row.id.clone(),
                "$name" => row.name.clone(),
                "$uuid" => Generator::parse("uuid")?.issue("", self.entropy)?,
                "$thinClientActivationCode" => id::activation(self.entropy)?,
                "$account" => self.account.to_owned(),
                "$principal" => self.principal.to_owned(),
                "$region" => self.arn_region().to_owned(),
                "$now" => {
                    return Ok(Some(
                        Canonical::Timestamp(self.now.replace_millisecond(self.now.millisecond())?)
                            .stored()?,
                    ));
                }
                "$parentArn" | "$parentId" | "$parentName" => {
                    let Some(p) = parent else { return Ok(None) };
                    match s.as_str() {
                        "$parentArn" => p.arn.clone(),
                        "$parentId" => p.id.clone(),
                        _ => p.name.clone(),
                    }
                }
                _ if s.starts_with("$fmt:") => self.expand(&s[5..], row, None),
                _ if s.starts_with('$') => return Ok(None),
                _ => s.clone(),
            }),
        }))
    }
}
