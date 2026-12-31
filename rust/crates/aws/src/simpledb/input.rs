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
// Query syntax is byte-oriented. Only fields consumed as text need UTF-8;
// signing metadata is inert and cursor validation follows authorization.
type Params = BTreeMap<String, Result<String>>;
fn field<'a>(p: &'a Params, k: &str) -> Result<Option<&'a String>> {
    p.get(k)
        .map(|v| v.as_ref().map_err(|_| INVALID))
        .transpose()
}
fn boolean(p: &Params, k: &str) -> Result<Option<bool>> {
    field(p, k)?
        .map(|v| v.parse().map_err(|_| INVALID))
        .transpose()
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
    let name = name.as_ref().map_err(|_| INVALID)?;
    let value = field(p, "Expected.Value")?;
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

fn decode(s: &[u8]) -> Vec<u8> {
    let replaced = s
        .iter()
        .map(|&c| if c == b'+' { b' ' } else { c })
        .collect::<Vec<_>>();
    percent_encoding::percent_decode(&replaced).collect()
}
pub(super) fn parse(bytes: &[u8]) -> Result<Form> {
    if !crate::shared::query::valid_form(bytes) {
        return Err(INVALID);
    }
    let mut p = Params::new();
    let mut duplicates = BTreeSet::new();
    let mut unknown_keys = BTreeSet::new();
    for pair in bytes.split(|&b| b == b'&').filter(|s| !s.is_empty()) {
        let mut parts = pair.splitn(2, |&b| b == b'=');
        let key = match String::from_utf8(decode(parts.next().unwrap_or_default())) {
            Ok(k) => k,
            Err(e) => {
                // Duplicate keys are rejected before action selection. Unknown
                // fields, including non-UTF8 keys, are checked after it.
                if !unknown_keys.insert(e.into_bytes()) {
                    return Err(INVALID);
                }
                continue;
            }
        };
        let value =
            String::from_utf8(decode(parts.next().unwrap_or_default())).map_err(|_| INVALID);
        match p.entry(key) {
            std::collections::btree_map::Entry::Occupied(e) => {
                duplicates.insert(e.key().clone());
            }
            std::collections::btree_map::Entry::Vacant(e) => {
                e.insert(value);
            }
        }
    }
    let action = field(&p, "Action").map_or("?", |v| v.map_or("", String::as_str));
    let write = matches!(action, "PutAttributes" | "DeleteAttributes");
    if let Some(k) = duplicates.first() {
        return Err(match (write, k.as_str()) {
            (true, "Expected.Name") => "MultipleExpectedNames",
            (true, "Expected.Value") => "MultipleExpectedValues",
            (true, "Expected.Exists") => "MultipleExistsConditions",
            _ => INVALID,
        });
    }
    if action.is_empty()
        || p.get("Version")
            .is_none_or(|v| v.as_ref().is_ok_and(String::is_empty))
    {
        return Err(MISSING);
    }
    if field(&p, "Version")?.map(String::as_str) != Some("2009-04-15") {
        return Err(INVALID);
    }
    let ordered = indices(&p, action)?;
    if !unknown_keys.is_empty() {
        return Err(INVALID);
    }
    let mut q = Form {
        action: action.to_owned(),
        token: p
            .get("NextToken")
            .map(|v| v.as_deref().unwrap_or("�").to_owned()),
        ..Default::default()
    };
    if action == "Select" {
        q.expression = field(&p, "SelectExpression")
            .map_err(|_| "InvalidQueryExpression")?
            .ok_or(MISSING)?
            .clone();
        let plan = rules::parse_select(&q.expression)?;
        q.domain = plan.domain.clone();
        q.plan = Some(plan);
    } else if action != "ListDomains" {
        q.domain = field(&p, "DomainName")?.ok_or(MISSING)?.clone();
        if !rules::domain_name(&q.domain) {
            return Err(INVALID);
        }
    }
    if write || action == "GetAttributes" {
        q.item = field(&p, "ItemName")?.ok_or(MISSING)?.clone();
        if !valid_text(&q.item, false) {
            return Err(INVALID);
        }
    }
    for (_, n) in ordered {
        if !write {
            let name = field(&p, &format!("AttributeName.{n}"))?.ok_or(INVALID)?;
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
        let name = name.as_ref().map_err(|_| INVALID)?;
        let value = value.map(|v| v.as_ref().map_err(|_| INVALID)).transpose()?;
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
    if let Some(limit) = field(&p, "MaxNumberOfDomains")? {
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

#[cfg(test)]
#[test]
fn query_bytes_are_validated_by_their_consumer() {
    let prefix = "Version=2009-04-15&Action=";
    let form = |q: &str| parse(format!("{prefix}{q}").as_bytes());
    assert!(form("ListDomains&Signature=%FF").is_ok());
    assert_eq!(form("Unknown&%FF=x").err(), Some("InvalidAction"));
    assert_eq!(parse(b"%FF=x").err(), Some(MISSING));
    assert_eq!(parse(b"%FF=x&%ff=y").err(), Some(INVALID));
    assert_eq!(
        form("Select&SelectExpression=%FF").err(),
        Some("InvalidQueryExpression")
    );
    assert_eq!(form("Unknown&x=%FF").err(), Some("InvalidAction"));
    assert!(form("ListDomains&NextToken=%FF").unwrap().token.is_some());
    assert_eq!(
        form("GetAttributes&DomainName=abc&ItemName=%FF").err(),
        Some(INVALID)
    );
}
