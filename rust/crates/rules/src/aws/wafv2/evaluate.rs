use super::{validate::word, *};
use alloc::{borrow::Cow, string::ToString};
use core::net::IpAddr;

#[derive(Clone, Copy, Default)]
pub struct Traffic<'a> {
    pub path: &'a str,
    pub body: &'a [u8],
    pub client: Option<IpAddr>,
    pub balancer: bool,
}

#[derive(Debug, PartialEq, Eq)]
pub struct Decision {
    pub action: &'static str,
    pub counted_rules: Vec<String>,
    pub terminating_rule_id: String,
    pub web_acl_arn: String,
}

fn hex(b: u8) -> Option<u8> {
    (b as char).to_digit(16).map(|d| d as u8)
}

// One pass per URL_DECODE. A malformed escape consumes only its percent sign.
fn decode(mut bytes: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(bytes.len());
    while let Some((&first, rest)) = bytes.split_first() {
        bytes = rest;
        if first == b'%'
            && let [a, b, tail @ ..] = rest
            && let (Some(hi), Some(lo)) = (hex(*a), hex(*b))
        {
            out.push((hi << 4) | lo);
            bytes = tail;
            continue;
        }
        out.push(if first == b'+' { b' ' } else { first });
    }
    out
}

impl<'a> Traffic<'a> {
    // Err is an immediate oversize verdict, before all transformations.
    fn inspect(&self, field: &Field, ts: &[Transformation]) -> Result<Cow<'a, [u8]>, bool> {
        let limit = if self.balancer { 8192 } else { 16384 };
        let data = if field.uri_path.is_some() {
            self.path.as_bytes()
        } else if self.body.len() > limit {
            match field.body.as_ref().map(|b| b.oversize_handling.as_str()) {
                Some("MATCH") => return Err(true),
                Some("NO_MATCH") => return Err(false),
                _ => &self.body[..limit],
            }
        } else {
            self.body
        };
        // NONE is the identity. All supported non-identity transforms are
        // identical, so applying one pass per URL_DECODE is priority invariant.
        let mut out = Cow::Borrowed(data);
        for t in ts {
            if t.r#type == "URL_DECODE" {
                out = Cow::Owned(decode(&out));
            }
        }
        Ok(out)
    }

    fn matches<E>(
        &self,
        statement: &Statement,
        sqli: &mut impl FnMut(&[u8]) -> Result<bool, E>,
    ) -> Result<bool, E> {
        if let Some(and) = &statement.and_statement {
            for child in &and.statements {
                if !self.matches(child, sqli)? {
                    return Ok(false);
                }
            }
            return Ok(true);
        }
        if let Some(byte) = &statement.byte_match_statement {
            return match self.inspect(&byte.field_to_match, &byte.text_transformations) {
                Ok(data) => Ok(byte.matches(&data)),
                Err(verdict) => Ok(verdict),
            };
        }
        let Some(sql) = &statement.sqli_match_statement else {
            return Ok(false);
        };
        match self.inspect(&sql.field_to_match, &sql.text_transformations) {
            Ok(data) => sqli(&data),
            Err(verdict) => Ok(verdict),
        }
    }
}

impl ByteMatch {
    fn matches(&self, data: &[u8]) -> bool {
        let Ok(search) = self.search() else {
            return false;
        };
        match self.positional_constraint.as_str() {
            "EXACTLY" => data == search,
            "STARTS_WITH" => data.starts_with(&search),
            "ENDS_WITH" => data.ends_with(&search),
            "CONTAINS" => data.windows(search.len()).any(|w| w == search),
            "CONTAINS_WORD" => data.windows(search.len()).enumerate().any(|(i, w)| {
                w == search
                    && (i == 0 || !word(data[i - 1]))
                    && !data.get(i + search.len()).is_some_and(|b| word(*b))
            }),
            _ => false,
        }
    }
}

impl WebAcl {
    /// Evaluate a validated ACL. For each reached rate rule in scope, count
    /// the current request once and return the sum for the previous slots.
    pub fn evaluate<E>(
        &self,
        request: Traffic<'_>,
        mut sqli: impl FnMut(&[u8]) -> Result<bool, E>,
        mut count: impl FnMut(&str, &str, &RateBased) -> Result<i64, E>,
    ) -> Result<Decision, E> {
        let mut result = Decision {
            action: self.default_action.kind(true).unwrap_or("BLOCK"),
            counted_rules: Vec::new(),
            terminating_rule_id: "Default_Action".into(),
            web_acl_arn: self.arn.clone(),
        };
        let mut ordered: Vec<_> = self.rules.iter().collect();
        ordered.sort_by_key(|r| r.priority);
        for rule in ordered {
            if let Some(rate) = &rule.statement.rate_based_statement {
                if let Some(s) = &rate.scope_down_statement
                    && !request.matches(s, &mut sqli)?
                {
                    continue;
                }
                let key = if rate.aggregate_key_type == "IP" {
                    let Some(ip) = request.client else {
                        continue;
                    };
                    ip.to_canonical().to_string()
                } else {
                    String::new()
                };
                if count(&rule.name, &key, rate)? <= rate.limit {
                    continue;
                }
            } else if !request.matches(&rule.statement, &mut sqli)? {
                continue;
            }
            let action = rule.action.kind(false).unwrap_or("BLOCK");
            if action == "COUNT" {
                result.counted_rules.push(rule.name.clone());
                continue;
            }
            result.action = action;
            result.terminating_rule_id = rule.name.clone();
            break;
        }
        Ok(result)
    }
}
