//! Generic catalog pagination. Bind and check request limits before list
//! authorization. Apply selection only after authorization and filtering.
use super::{Row, fingerprint};
use crate::{
    model::{Model, Operation},
    raw::{Fault, Raw},
    value::Canonical,
};
use sha2::{Digest, Sha256};
use std::{borrow::Borrow, collections::BTreeMap};
mod list;
pub use list::{List, Missing};
#[cfg(test)]
mod tests;

type Input = BTreeMap<String, Canonical>;
type Object = BTreeMap<String, Raw>;

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Keys {
    pub input_token: String,
    pub output_token: String,
    pub limit_key: String,
}

#[derive(Debug, PartialEq)]
pub struct Page<T = Row> {
    pub rows: Vec<T>,
    pub next: String,
    pub total: usize,
}

impl Keys {
    pub fn bind(model: &Model, op: &Operation) -> Self {
        if let Some(p) = &op.paginator {
            let key = |k: &str| {
                p.get(k)
                    .and_then(|v| v.as_str())
                    .unwrap_or_default()
                    .to_owned()
            };
            return Self {
                input_token: key("input_token"),
                output_token: key("output_token"),
                limit_key: key("limit_key"),
            };
        }
        let mut keys = Self::default();
        let Some(input) = op.input.as_ref().and_then(|k| model.shapes.get(k)) else {
            return keys;
        };
        if let Some(out) = op.output.as_ref().and_then(|k| model.shapes.get(k)) {
            for name in ["NextToken", "nextToken", "Marker", "marker"] {
                if !input.members.contains_key(name) {
                    continue;
                }
                let upper = format!("{}{}", name[..1].to_ascii_uppercase(), &name[1..]);
                // A Marker can also be an echo. Prefer NextMarker to it.
                for candidate in [format!("Next{upper}"), format!("next{upper}"), name.into()] {
                    if out.members.contains_key(&candidate) {
                        keys.input_token = name.into();
                        keys.output_token = candidate;
                        break;
                    }
                }
            }
        }
        for name in [
            "MaxResults",
            "maxResults",
            "Limit",
            "limit",
            "MaxItems",
            "maxItems",
            "MaxRecords",
            "PageSize",
            "pageSize",
        ] {
            if input.members.contains_key(name) {
                keys.limit_key = name.into();
            }
        }
        keys
    }

    pub fn limit(
        &self,
        model: &Model,
        op: &Operation,
        input: &Input,
        default_page: i64,
    ) -> Result<usize, Fault> {
        let mut limit = 100;
        let key = &self.limit_key;
        if key.is_empty() {
            return Ok(limit);
        }
        if let Some(max) = op
            .input
            .as_ref()
            .and_then(|k| model.shapes.get(k))
            .and_then(|shape| shape.members.get(key))
            .and_then(|m| model.shapes.get(&m.shape))
            .and_then(|shape| shape.max)
        {
            limit = limit.min(max as usize);
        }
        if let Some(Canonical::Integer(n)) = input.get(key) {
            if *n < 1 {
                return Err(Fault::invalid(format!("{key} must be at least 1.")));
            }
            if *n <= 1000 {
                limit = limit.min(*n as usize);
            }
        } else if default_page > 0 && default_page < limit as i64 {
            limit = default_page as usize;
        }
        Ok(limit)
    }

    pub fn select<T: Borrow<Row>>(
        &self,
        op: &str,
        region: &str,
        input: &Input,
        mut filtered: Vec<T>,
        limit: usize,
        descending: bool,
    ) -> Result<Page<T>, Fault> {
        let scope = fingerprint(input, &[&self.input_token, &self.limit_key, ""])?;
        let start = match input.get(&self.input_token) {
            Some(Canonical::String(text)) if !text.is_empty() => {
                page_after(text, op, region, &scope).ok_or_else(|| Fault {
                    kind: "token".into(),
                    message: "Invalid pagination token for this request.".into(),
                })?
            }
            _ => 0,
        };
        let position = |item: &T| {
            let r = item.borrow();
            if descending {
                i64::MAX.wrapping_sub(r.seq)
            } else {
                r.seq
            }
        };
        let total = filtered.len();
        let paginated = !self.output_token.is_empty();
        if start > 0 || descending || paginated && total > limit {
            filtered.sort_by_key(position);
        }
        filtered.retain(|r| position(r) > start);
        let mut next = String::new();
        if paginated && filtered.len() > limit {
            filtered.truncate(limit);
            let last = filtered
                .last()
                .ok_or_else(|| Fault::invalid("Page size must be at least 1."))?;
            next = page_token(op, region, &scope, position(last));
        }
        Ok(Page {
            rows: filtered,
            total,
            next,
        })
    }
}

pub fn descending(order: &str, input: &Input) -> Result<bool, Fault> {
    if order.is_empty() {
        return Ok(false);
    }
    if let Some(Canonical::String(by)) = input.get("SortBy")
        && by != "CreationTime"
    {
        return Err(Fault::invalid(format!(
            "SortBy {by} is not supported by the simulator: the list is sorted by CreationTime."
        )));
    }
    let mut desc = order == "Descending";
    for key in ["SortOrder", "Order", "sortOrder"] {
        if let Some(Canonical::String(value)) = input.get(key) {
            desc = value.eq_ignore_ascii_case("Descending");
        }
    }
    Ok(desc)
}

pub fn digest(op: &str, region: &str, scope: &str) -> String {
    use std::fmt::Write;
    let bytes = Sha256::digest(format!("{op}\0{region}\0{scope}").as_bytes());
    let mut text = String::with_capacity(16);
    for b in &bytes[..8] {
        write!(text, "{b:02x}").unwrap();
    }
    text
}

pub fn page_token(op: &str, region: &str, scope: &str, after: i64) -> String {
    let prefix = digest(op, region, scope);
    if after < 0 {
        return format!("{prefix}-{:015x}", after.unsigned_abs());
    }
    format!("{prefix}{after:016x}")
}
pub fn page_after(text: &str, op: &str, region: &str, scope: &str) -> Option<i64> {
    if text.len() != 32 {
        return None;
    }
    let suffix = text.strip_prefix(&digest(op, region, scope))?;
    if !suffix
        .bytes()
        .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
    {
        return None;
    }
    i64::from_str_radix(suffix, 16).ok()
}
