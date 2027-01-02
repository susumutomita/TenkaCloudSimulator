//! AWS Budgets page scopes and tags. Sequence-based catalog pagination
//! differs from the owner's immutable threshold/subscriber result pages.
use super::{Context, Fault, Policy, Result, budget_size, encode, require};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::collections::BTreeMap;
fn digest(s: &str) -> String {
    use std::fmt::Write;
    let mut out = String::new();
    for byte in Sha256::digest(s.as_bytes()) {
        write!(&mut out, "{byte:02x}").expect("string write")
    }
    out
}
pub(super) fn fingerprint(v: &Value) -> Result<String> {
    Ok(digest(&encode(v)?))
}
fn page(input: &Value, op: &str, scope: &str) -> Result<(String, i64, usize)> {
    let prefix = digest(&format!("{op}\0aws-global\0{scope}"))[..16].to_owned();
    let after = match input.get("NextToken") {
        None => 0,
        Some(v) if v == "" => 0,
        Some(v) => {
            let suffix = v
                .as_str()
                .and_then(|s| s.strip_prefix(&prefix))
                .filter(|s| s.len() == 16)
                .ok_or(Fault::InvalidToken)?;
            let n = i64::from_str_radix(suffix, 16).map_err(|_| Fault::InvalidToken)?;
            if n < 0 || suffix != format!("{n:016x}") {
                return Err(Fault::InvalidToken);
            }
            n
        }
    };
    let max = if op == "DescribeBudgets" { 1000 } else { 100 };
    let count = input.get("MaxResults").map_or(Ok(100), |v| {
        v.as_u64()
            .filter(|n| (1..=max).contains(n))
            .ok_or(Fault::Invalid)
    })?;
    Ok((prefix, after, count.min(100) as usize))
}
pub(super) fn budgets(tx: &Transaction<'_>, input: &Value) -> Result<Value> {
    let mut scope = input.clone();
    let fields = scope.as_object_mut().ok_or(Fault::Invalid)?;
    fields.remove("NextToken");
    fields.remove("MaxResults");
    let (prefix, after, count) = page(input, "DescribeBudgets", &fingerprint(&scope)?)?;
    let mut q=tx.prepare("SELECT seq,document FROM aws_catalog_resources WHERE service='budgets' AND region='aws-global' AND kind='budget' AND parent='' AND seq>? ORDER BY seq LIMIT ?")?;
    let mut rows = q.query(params![after, count as i64 + 1])?;
    let mut out = json!({});
    let mut items = Vec::new();
    let mut last = 0i64;
    while let Some(row) = rows.next()? {
        if items.len() == count {
            out["NextToken"] = json!(format!("{prefix}{last:016x}"));
            break;
        }
        last = row.get(0)?;
        items.push(serde_json::from_str::<Value>(&row.get::<_, String>(1)?)?);
    }
    out["Budgets"] = Value::Array(items);
    Ok(out)
}
pub(super) fn entries(
    input: &Value,
    op: &str,
    arn: &str,
    seq: i64,
    group: &str,
    key: &str,
    items: &[Value],
) -> Result<Value> {
    let scope = format!(
        "{arn}/{seq}/{group}/{}",
        fingerprint(&json!({"entries":items}))?
    );
    let (prefix, start, count) = page(input, op, &scope)?;
    let start = usize::try_from(start).map_err(|_| Fault::InvalidToken)?;
    if start > items.len() {
        return Err(Fault::InvalidToken);
    }
    let stop = items.len().min(start + count);
    let mut out = json!({(key):items[start..stop]});
    if stop < items.len() {
        out["NextToken"] = json!(format!("{prefix}{stop:016x}"))
    }
    Ok(out)
}
pub(super) fn tag(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    op: &str,
    input: &Value,
    allow: &Policy<'_>,
) -> Result<Value> {
    let arn = input["ResourceARN"].as_str().ok_or(Fault::Invalid)?;
    require(allow, &format!("budgets:{op}"), arn)?;
    if !arn.starts_with(&format!("arn:aws:budgets::{}:budget/", ctx.account)) {
        return Err(Fault::Missing);
    }
    let (seq,generation,raw):(i64,i64,String)=tx.query_row("SELECT seq,generation,tags FROM aws_catalog_resources WHERE service='budgets' AND region='aws-global' AND kind='budget' AND parent='' AND arn=?",[arn],|r|Ok((r.get(0)?,r.get(1)?,r.get(2)?))).optional()?.ok_or(Fault::Missing)?;
    let mut tags: BTreeMap<String, String> = serde_json::from_str(&raw)?;
    match op {
        "ListTagsForResource" => {
            return Ok(
                json!({"ResourceTags":tags.into_iter().map(|(k,v)|json!({"Key":k,"Value":v})).collect::<Vec<_>>()}),
            );
        }
        "TagResource" => {
            for tag in input["ResourceTags"].as_array().ok_or(Fault::Invalid)? {
                tags.insert(
                    tag["Key"].as_str().ok_or(Fault::Invalid)?.to_owned(),
                    tag["Value"].as_str().ok_or(Fault::Invalid)?.to_owned(),
                );
            }
        }
        _ => {
            for key in input["ResourceTagKeys"].as_array().ok_or(Fault::Invalid)? {
                tags.remove(key.as_str().ok_or(Fault::Invalid)?);
            }
        }
    }
    if tags.len() > 50 {
        return Err(Fault::Limit);
    }
    if tx.execute("UPDATE aws_catalog_resources SET tags=?,generation=generation+1 WHERE arn=? AND seq=? AND generation=?",params![encode(&tags)?,arn,seq,generation])?!=1{return Err(Fault::Storage)}
    budget_size(tx)?;
    Ok(json!({}))
}
