//! Same-name filters are alternatives. Different kinds of filter must all match.
use super::*;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use hmac::{Hmac, KeyInit, Mac};
use serde::Deserialize;
use sha2::Sha256;
use std::collections::{BTreeMap, BTreeSet};

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
struct Filter {
    name: String,
    value: String,
}
#[derive(Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
struct Query {
    #[serde(default)]
    filters: Vec<Filter>,
    #[serde(default)]
    next_token: String,
    #[serde(default = "default_limit")]
    max_results: i64,
}
fn default_limit() -> i64 {
    100
}
type Groups = BTreeMap<String, BTreeSet<String>>;
fn groups(filters: Vec<Filter>) -> Result<Groups, Error> {
    if filters.len() > 10 {
        return Err(Error::ValidationException);
    }
    let mut grouped = Groups::new();
    for Filter { name, value } in filters {
        if value.is_empty()
            || !matches!(
                name.as_str(),
                "RESOURCE" | "CREATED_BY" | "EVENT_TYPE_ID" | "TARGET_ADDRESS"
            )
        {
            return Err(Error::ValidationException);
        }
        grouped.entry(name).or_default().insert(value);
    }
    Ok(grouped)
}

fn scoped(
    key: &[u8; 32],
    region: &str,
    actor: &str,
    groups: &Groups,
) -> Result<Hmac<Sha256>, Error> {
    let scope = serde_json::to_string(&(region, actor, groups))
        .map_err(|_| Error::Internal)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029");
    let mut mac = Hmac::<Sha256>::new_from_slice(key).map_err(|_| Error::Internal)?;
    mac.update(scope.as_bytes());
    Ok(mac)
}
fn boundary(mut mac: Hmac<Sha256>, token: &str) -> Result<i64, Error> {
    let invalid = Error::InvalidNextTokenException;
    let bytes = URL_SAFE_NO_PAD
        .decode(token)
        .map_err(|_| Error::InvalidNextTokenException)?;
    if bytes.len() != 40 {
        return Err(invalid);
    }
    let (bound, tag) = bytes.split_at(8);
    mac.update(bound);
    mac.verify_slice(tag)
        .map_err(|_| Error::InvalidNextTokenException)?;
    let seq = i64::from_be_bytes(bound.try_into().map_err(|_| Error::Internal)?);
    if seq <= 0 {
        return Err(invalid);
    }
    Ok(seq)
}
pub fn list_rules(
    db: &mut Connection,
    actor: &str,
    region: &str,
    body: &[u8],
    key: &[u8; 32],
    allowed: impl FnOnce(&str, &str) -> bool,
) -> Result<Value, Error> {
    if actor.is_empty() {
        return Err(Error::AccessDeniedException);
    }
    if body.len() > 64 << 10 {
        return Err(Error::ValidationException);
    }
    let query: Query = serde_json::from_slice(body).map_err(|_| Error::ValidationException)?;
    let object: serde_json::Map<String, Value> =
        serde_json::from_slice(body).map_err(|_| Error::ValidationException)?;
    if object.contains_key("NextToken") && query.next_token.is_empty() {
        return Err(Error::ValidationException);
    }
    if !allowed("codestar-notifications:ListNotificationRules", "*") {
        return Err(Error::AccessDeniedException);
    }
    if !(1..=100).contains(&query.max_results) {
        return Err(Error::ValidationException);
    }
    let grouped = groups(query.filters)?;
    let mut mac = scoped(key, region, actor, &grouped)?;
    let before = if query.next_token.is_empty() {
        i64::MAX
    } else {
        boundary(mac.clone(), &query.next_token)?
    };
    let mut sql =
        String::from("SELECT seq,arn FROM aws_notification_rules WHERE region=? AND seq<?");
    let mut args: Vec<&dyn rusqlite::ToSql> = vec![&region, &before];
    for (name, values) in &grouped {
        let mut clauses = Vec::new();
        for value in values {
            let condition = match name.as_str() {
                "RESOURCE" => "source=?",
                "CREATED_BY" => "owner=?",
                "EVENT_TYPE_ID" if matches!(value.as_str(), CREATED | UPDATED) => {
                    "instr(','||events||',', ','||?||',')>0"
                }
                "EVENT_TYPE_ID" => {
                    clauses.push("0");
                    continue;
                }
                "TARGET_ADDRESS" => {
                    "EXISTS(SELECT 1 FROM aws_notification_targets WHERE rule_arn=aws_notification_rules.arn AND topic_arn=?)"
                }
                _ => return Err(Error::ValidationException),
            };
            clauses.push(condition);
            args.push(value);
        }
        sql.push_str(&format!(" AND ({})", clauses.join(" OR ")));
    }
    sql.push_str(" ORDER BY seq DESC LIMIT ?");
    let limit = query.max_results + 1;
    args.push(&limit);
    let tx = db.transaction()?;
    let mut rows = tx
        .prepare(&sql)?
        .query_map(args.as_slice(), |r| {
            Ok((r.get::<_, i64>(0)?, r.get::<_, String>(1)?))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    tx.commit()?;
    let mut result = json!({});
    if rows.len() == limit as usize {
        rows.pop();
        let bound = rows.last().ok_or(Error::Internal)?.0.to_be_bytes();
        mac.update(&bound);
        let mut bytes = bound.to_vec();
        bytes.extend_from_slice(&mac.finalize().into_bytes());
        result["NextToken"] = json!(URL_SAFE_NO_PAD.encode(bytes));
    }
    let prefix = prefix(region);
    result["NotificationRules"] = Value::Array(
        rows.into_iter()
            .map(|(_, arn)| json!({"Arn":arn,"Id":arn.strip_prefix(&prefix).unwrap_or(&arn)}))
            .collect(),
    );
    Ok(result)
}
