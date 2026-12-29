use super::*;
use crate::aws::REGIONS;
use alloc::{collections::BTreeSet, format};
use base64::{Engine, engine::general_purpose::STANDARD};

pub type Failure = (&'static str, &'static str);
type Check<T> = Result<T, Failure>;
fn invalid(message: &'static str) -> Failure {
    ("WAFInvalidParameterException", message)
}
fn exceeded(message: &'static str) -> Failure {
    ("WAFLimitsExceededException", message)
}

pub fn arn(region: &str, name: &str, id: &str) -> String {
    format!("arn:aws:wafv2:{region}:000000000000:regional/webacl/{name}/{id}")
}
pub fn name(text: &str) -> bool {
    (1..=128).contains(&text.len())
        && text
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
}
pub fn uuid(text: &str) -> bool {
    text.len() == 36
        && text.bytes().enumerate().all(|(i, b)| match i {
            8 | 13 | 18 | 23 => b == b'-',
            _ => b.is_ascii_digit() || (b'a'..=b'f').contains(&b),
        })
}

impl Action {
    pub fn kind(&self, default: bool) -> Check<&'static str> {
        match (
            self.allow.is_some(),
            self.block.is_some(),
            self.count.is_some(),
        ) {
            (true, false, false) => Ok("ALLOW"),
            (false, true, false) => Ok("BLOCK"),
            (false, false, true) if !default => Ok("COUNT"),
            _ => Err(invalid(
                "Specify exactly one supported action (Allow/Block; rules also support Count).",
            )),
        }
    }
}
impl Visibility {
    fn check(&self) -> Check<()> {
        if !name(&self.metric_name) || matches!(self.metric_name.as_str(), "All" | "Default_Action")
        {
            return Err(invalid("Invalid metric name."));
        }
        Ok(())
    }
}

fn inspection(field: &Field, ts: &[Transformation]) -> Check<i64> {
    if field.body.is_some() == field.uri_path.is_some() {
        return Err(invalid("Specify exactly one of Body or UriPath."));
    }
    if field.body.as_ref().is_some_and(|b| {
        !matches!(
            b.oversize_handling.as_str(),
            "CONTINUE" | "MATCH" | "NO_MATCH"
        )
    }) {
        return Err(invalid(
            "Body requires CONTINUE, MATCH or NO_MATCH oversize handling.",
        ));
    }
    if !(1..=10).contains(&ts.len()) {
        return Err(invalid("Specify 1–10 text transformations."));
    }
    let mut seen = BTreeSet::new();
    let mut extra = 0;
    for t in ts {
        if t.priority < 0
            || !seen.insert(t.priority)
            || !matches!(t.r#type.as_str(), "NONE" | "URL_DECODE")
        {
            return Err(invalid("Unsupported or duplicate text transformation."));
        }
        if t.r#type != "NONE" {
            extra += 10;
        }
    }
    Ok(extra)
}
pub(super) fn word(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b == b'_'
}

impl ByteMatch {
    pub(super) fn search(&self) -> Check<Vec<u8>> {
        STANDARD
            .decode(self.search_string.replace(['\r', '\n'], ""))
            .ok()
            .filter(|s| (1..=200).contains(&s.len()))
            .ok_or_else(|| invalid("SearchString must be base64 encoding of 1–200 bytes."))
    }
    fn cost(&self) -> Check<i64> {
        let search = self.search()?;
        let cost = match self.positional_constraint.as_str() {
            "EXACTLY" | "STARTS_WITH" | "ENDS_WITH" => 2,
            "CONTAINS_WORD" if !search.into_iter().all(word) => {
                return Err(invalid(
                    "CONTAINS_WORD search must use ASCII word characters.",
                ));
            }
            "CONTAINS" | "CONTAINS_WORD" => 10,
            _ => return Err(invalid("Unsupported positional constraint.")),
        };
        Ok(cost + inspection(&self.field_to_match, &self.text_transformations)?)
    }
}

impl RateBased {
    fn cost(&mut self) -> Check<i64> {
        if !(10..=2_000_000_000).contains(&self.limit) {
            return Err(invalid("Limit must be 10–2000000000."));
        }
        if !matches!(
            *self.evaluation_window_sec.get_or_insert(DEFAULT_WINDOW),
            60 | 120 | DEFAULT_WINDOW | MAX_WINDOW
        ) {
            return Err(invalid("EvaluationWindowSec must be 60, 120, 300 or 600."));
        }
        match self.aggregate_key_type.as_str() {
            "CONSTANT" if self.scope_down_statement.is_none() => {
                return Err(invalid(
                    "AggregateKeyType CONSTANT requires a ScopeDownStatement.",
                ));
            }
            "CONSTANT" | "IP" => (),
            _ => {
                return Err(invalid(
                    "Only the AggregateKeyType IP and CONSTANT are supported.",
                ));
            }
        }
        Ok(2 + self
            .scope_down_statement
            .as_mut()
            .map_or(Ok(0), |s| s.cost(1))?)
    }
}

impl Statement {
    pub fn cost(&mut self, depth: usize) -> Check<i64> {
        if depth > 4 {
            return Err(invalid("Statement nesting exceeds simulator limit."));
        }
        match (
            &mut self.and_statement,
            &self.byte_match_statement,
            &mut self.rate_based_statement,
            &self.sqli_match_statement,
        ) {
            (None, None, Some(_), None) if depth != 0 => Err(invalid(
                "A RateBasedStatement cannot be inside another statement.",
            )),
            (None, None, Some(rate), None) => rate.cost(),
            (Some(and), None, None, None) => {
                if !(2..=10).contains(&and.statements.len()) {
                    return Err(invalid("AND requires 2–10 statements."));
                }
                and.statements.iter_mut().map(|s| s.cost(depth + 1)).sum()
            }
            (None, Some(b), None, None) => b.cost(),
            (None, None, None, Some(s)) => {
                if !matches!(s.sensitivity_level.as_str(), "" | "LOW") {
                    return Err(invalid(
                        "Only LOW SQLi sensitivity is supported; AWS detection equivalence is not claimed.",
                    ));
                }
                Ok(20 + inspection(&s.field_to_match, &s.text_transformations)?)
            }
            _ => Err(invalid("Specify exactly one supported statement.")),
        }
    }
}

impl WebAcl {
    /// Validate in native error order and persist default windows and total WCU.
    pub fn validate(&mut self, region: &str) -> Check<()> {
        if !REGIONS.contains(&region) || !name(&self.name) || self.description.len() > 256 {
            return Err(invalid("Invalid region, name or description."));
        }
        self.default_action.kind(true)?;
        self.visibility_config.check()?;
        if self.tags.len() > 50 {
            return Err(invalid("At most 50 tags are supported."));
        }
        let mut keys = BTreeSet::new();
        for tag in &self.tags {
            if !(1..=128).contains(&tag.key.len())
                || tag.value.len() > 256
                || tag.key.to_lowercase().starts_with("aws:")
                || !keys.insert(&tag.key)
            {
                return Err(invalid("Invalid or duplicate tag."));
            }
        }
        if self.rules.len() > 100 {
            return Err(exceeded("At most 100 rules are supported."));
        }
        let mut priorities = BTreeSet::new();
        let mut names = BTreeSet::new();
        self.capacity = 0;
        for rule in &mut self.rules {
            if !name(&rule.name)
                || !names.insert(&rule.name)
                || rule.priority < 0
                || !priorities.insert(rule.priority)
            {
                return Err(invalid(
                    "Rule names and nonnegative priorities must be unique.",
                ));
            }
            let kind = rule.action.kind(false)?;
            if rule.statement.rate_based_statement.is_some() && kind == "ALLOW" {
                return Err(invalid("A rate-based rule cannot have the action Allow."));
            }
            rule.visibility_config.check()?;
            self.capacity += rule.statement.cost(0)?;
        }
        if self.capacity > 1500 {
            return Err(exceeded("Rule capacity exceeds simulator limit."));
        }
        Ok(())
    }
}
