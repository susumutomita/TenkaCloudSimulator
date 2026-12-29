use super::*;
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_rules::simpledb::{self as rules, Condition, Plan, Removals, Replace, valid_text};
const MISSING: &str = "MissingParameter";

#[derive(Default)]
pub(super) struct Form {
    pub action: String,
    pub domain: String,
    pub item: String,
    pub names: Vec<String>,
    pub values: Attributes,
    pub removals: Removals,
    pub replace: Replace,
    pub plan: Option<Plan>,
    pub expression: String,
    pub token: Option<String>,
    pub consistent: bool,
    pub limit: i64,
    pub condition: Option<Condition>,
}
type Params = BTreeMap<String, String>;
fn boolean(p: &Params, k: &str) -> Result<Option<bool>> {
    p.get(k).map(|v| v.parse().map_err(|_| INVALID)).transpose()
}
fn condition(p: &Params) -> Result<Option<Condition>> {
    let value = p.get("Expected.Value");
    let Some(name) = p.get("Expected.Name") else {
        return if value.is_none() && !p.contains_key("Expected.Exists") {
            Ok(None)
        } else {
            Err(MISSING)
        };
    };
    let absent = boolean(p, "Expected.Exists")? == Some(false);
    if !valid_text(name, false) || value.is_some_and(|s| !valid_text(s, true)) {
        return Err(INVALID);
    }
    if absent && value.is_some() {
        return Err("ExistsAndExpectedValue");
    }
    if !absent && value.is_none() {
        return Err("IncompleteExpectedExpression");
    }
    Ok(Some(Condition {
        name: name.clone(),
        value: value.cloned().unwrap_or_default(),
        absent,
    }))
}
fn indices<'a>(p: &'a Params, action: &str) -> Result<BTreeSet<(usize, &'a str)>> {
    let allowed: &[&str] = match action {
        "CreateDomain" | "DeleteDomain" | "DomainMetadata" => &["DomainName"],
        "Select" => &["SelectExpression", "NextToken", "ConsistentRead"],
        "ListDomains" => &["MaxNumberOfDomains", "NextToken"],
        "PutAttributes" | "DeleteAttributes" => &[
            "Expected.Name",
            "Expected.Value",
            "Expected.Exists",
            "DomainName",
            "ItemName",
        ],
        "GetAttributes" => &["DomainName", "ItemName", "ConsistentRead"],
        _ => return Err("InvalidAction"),
    };
    let mut result = BTreeSet::new();
    for k in p.keys() {
        if matches!(
            k.as_str(),
            "Action"
                | "Version"
                | "AWSAccessKeyId"
                | "Signature"
                | "SignatureMethod"
                | "SignatureVersion"
                | "Timestamp"
        ) || allowed.contains(&k.as_str())
        {
            continue;
        }
        let mut parts = k.split('.');
        let n = match (
            action,
            parts.next(),
            parts.next(),
            parts.next(),
            parts.next(),
        ) {
            ("GetAttributes", Some("AttributeName"), Some(n), None, None)
            | (
                "PutAttributes" | "DeleteAttributes",
                Some("Attribute"),
                Some(n),
                Some("Name" | "Value"),
                None,
            )
            | ("PutAttributes", Some("Attribute"), Some(n), Some("Replace"), None) => n,
            _ => return Err(INVALID),
        };
        if n.is_empty()
            || (n.len() > 1 && n.starts_with('0'))
            || !n.bytes().all(|b| b.is_ascii_digit())
        {
            return Err(INVALID);
        }
        result.insert((n.len(), n));
        if result.len() > 256 {
            return Err(INVALID);
        }
    }
    Ok(result)
}

fn decode(s: &[u8]) -> Result<String> {
    let replaced = s
        .iter()
        .map(|&c| if c == b'+' { b' ' } else { c })
        .collect::<Vec<_>>();
    percent_encoding::percent_decode(&replaced)
        .decode_utf8()
        .map(|v| v.into_owned())
        .map_err(|_| INVALID)
}
pub(super) fn parse(bytes: &[u8]) -> Result<Form> {
    if !crate::query::valid_form(bytes) {
        return Err(INVALID);
    }
    let mut p = Params::new();
    let mut duplicates = BTreeSet::new();
    for pair in bytes.split(|&b| b == b'&').filter(|s| !s.is_empty()) {
        let mut parts = pair.splitn(2, |&b| b == b'=');
        let key = decode(parts.next().unwrap_or_default())?;
        let value = decode(parts.next().unwrap_or_default())?;
        match p.entry(key) {
            std::collections::btree_map::Entry::Occupied(e) => {
                duplicates.insert(e.key().clone());
            }
            std::collections::btree_map::Entry::Vacant(e) => {
                e.insert(value);
            }
        }
    }
    let action = p.get("Action").map_or("", String::as_str);
    let write = matches!(action, "PutAttributes" | "DeleteAttributes");
    if let Some(k) = duplicates.first() {
        return Err(match (write, k.as_str()) {
            (true, "Expected.Name") => "MultipleExpectedNames",
            (true, "Expected.Value") => "MultipleExpectedValues",
            (true, "Expected.Exists") => "MultipleExistsConditions",
            _ => INVALID,
        });
    }
    if action.is_empty() || p.get("Version").is_none_or(String::is_empty) {
        return Err(MISSING);
    }
    if p["Version"] != "2009-04-15" {
        return Err(INVALID);
    }
    let ordered = indices(&p, action)?;
    let mut q = Form {
        action: action.to_owned(),
        token: p.get("NextToken").cloned(),
        ..Default::default()
    };
    if action == "Select" {
        q.expression = p.get("SelectExpression").ok_or(MISSING)?.clone();
        let plan = rules::parse_select(&q.expression)?;
        q.domain = plan.domain.clone();
        q.plan = Some(plan);
    } else if action != "ListDomains" {
        q.domain = p.get("DomainName").ok_or(MISSING)?.clone();
        if !rules::domain_name(&q.domain) {
            return Err(INVALID);
        }
    }
    if write || action == "GetAttributes" {
        q.item = p.get("ItemName").ok_or(MISSING)?.clone();
        if !valid_text(&q.item, false) {
            return Err(INVALID);
        }
    }
    for (_, n) in ordered {
        if !write {
            let name = &p[&format!("AttributeName.{n}")];
            if !valid_text(name, false) {
                return Err(INVALID);
            }
            q.names.push(name.clone());
            continue;
        }
        let name = p.get(&format!("Attribute.{n}.Name")).ok_or(MISSING)?;
        let value = p.get(&format!("Attribute.{n}.Value"));
        if value.is_none() && action == "PutAttributes" {
            return Err(MISSING);
        }
        if !valid_text(name, false) || value.is_some_and(|v| !valid_text(v, true)) {
            return Err(INVALID);
        }
        if action == "DeleteAttributes" {
            q.removals.add(name, value.map(String::as_str));
            continue;
        }
        let replace = boolean(&p, &format!("Attribute.{n}.Replace"))?.unwrap_or_default();
        if q.replace
            .insert(name.clone(), replace)
            .is_some_and(|v| v != replace)
        {
            return Err(INVALID);
        }
        q.values
            .entry(name.clone())
            .or_default()
            .push(value.ok_or(MISSING)?.clone());
    }
    if action == "PutAttributes" && q.values.is_empty() {
        return Err(MISSING);
    }
    q.consistent = boolean(&p, "ConsistentRead")?.unwrap_or_default();
    if let Some(limit) = p.get("MaxNumberOfDomains") {
        q.limit = limit.parse().map_err(|_| INVALID)?;
        if !(1..=100).contains(&q.limit) {
            return Err(INVALID);
        }
    }
    if write {
        q.condition = condition(&p)?
    }
    Ok(q)
}

#[cfg(test)]
mod tests {
    use super::*;
    fn put(fields: &str) -> Result<Form> {
        parse(
            format!("Version=2009-04-15&Action=PutAttributes&DomainName=demo&ItemName=id&{fields}")
                .as_bytes(),
        )
    }
    #[test]
    fn canonical_indices_use_decimal_order_without_integer_conversion() {
        let q=put("Attribute.18446744073709551616.Name=k&Attribute.18446744073709551616.Value=last&Attribute.0.Name=k&Attribute.0.Value=first").unwrap();
        assert_eq!(q.values["k"], ["first", "last"]);
        assert_eq!(
            put("Attribute.01.Name=k&Attribute.01.Value=x").err(),
            Some(INVALID)
        );
    }
    #[test]
    fn duplicate_expectations_and_empty_values_are_distinct() {
        assert_eq!(
            put("Expected.Name=x&Expected.Name=y").err(),
            Some("MultipleExpectedNames")
        );
        let q =
            put("Attribute.1.Name=k&Attribute.1.Value=&Expected.Name=k&Expected.Value=").unwrap();
        let condition = q.condition.unwrap();
        assert!(!condition.absent && condition.value.is_empty());
    }
}
