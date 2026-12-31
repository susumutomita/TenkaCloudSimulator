// SPDX-License-Identifier: MIT
// Historical notice retained for earlier, replaced Kumo adaptations:
// Copyright (c) 2025 sivchari
// Original permission and historical provenance: third_party/KUMO-LICENSE.txt
// and the corresponding third_party/kumo-*.json record.
use super::*;
use std::fmt::Write;
type Parts = BTreeMap<String, String>;

fn rows(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Parts> {
    let mut parts = Parts::new();
    for (index,query) in [
 "SELECT id,document FROM aws_apigateway_apis WHERE region=? AND id=? ORDER BY id",
 "SELECT id,document FROM aws_apigateway_resources WHERE region=? AND api_id=? ORDER BY id",
 "SELECT id,document || snapshot FROM aws_apigateway_deployments WHERE region=? AND api_id=? ORDER BY id",
 "SELECT name,document FROM aws_apigateway_stages WHERE region=? AND api_id=? ORDER BY name"
 ].iter().enumerate(){
 let mut statement=tx.prepare(query)?;
 let mut rows=statement.query([region,id])?;
 while let Some(row)=rows.next()?{
 let key:String=row.get(0)?;
 let hash=digest_text(row.get_ref(1)?.as_bytes().map_err(|_|internal())?);
 parts.insert(format!("{index}/{key}"),hash);
 }
 }
    if !parts.is_empty() && !parts.contains_key(&format!("0/{id}")) {
        return Err(internal());
    }
    Ok(parts)
}

fn fingerprint(tx: &Transaction<'_>, region: &str, r: &Resource) -> Result<(String, Parts)> {
    let mut data = String::new();
    let mut parts = Parts::new();
    let id = &r.physical_id;
    match r.kind.as_str() {
        REST => {
            parts = rows(tx, region, id)?;
            for (key, hash) in &parts {
                write!(data, "{key}:{hash}").unwrap();
            }
        }
        PERMISSION => {
            let name = function(region, field(&r.properties, "FunctionName"));
            match policy::read(tx, region, name) {
                Ok((policy, _)) => {
                    for statement in policy.statement {
                        if statement.sid == *id {
                            data.push_str(&encode(&statement))
                        }
                    }
                }
                Err(e) if missing(e.0) => {}
                Err(e) => return Err(e.into()),
            }
            if data.is_empty() {
                return Ok(Default::default());
            }
        }
        URL => {
            let found: Option<String> = tx
                .query_row(
                    "SELECT id FROM aws_lambda_urls WHERE region=? AND function_name=?",
                    [region, function(region, id)],
                    |r| r.get(0),
                )
                .optional()?;
            let Some(found) = found else {
                return Ok(Default::default());
            };
            data = found;
        }
        _ => return Ok(Default::default()),
    }
    Ok((digest_text(data.as_bytes()), parts))
}

pub(in crate::cloudformation) fn save(tx: &Transaction<'_>, record: &mut Record) -> Result<()> {
    for r in &mut record.resources {
        if kind(&r.kind) {
            (r.state_hash, r.state_parts) = fingerprint(tx, &record.region, r)?;
        }
    }
    Ok(())
}

// Missing API children are harmless. Refuse any additional or modified row
// before a cascade could erase a native change. Older records use one hash.
pub(in crate::cloudformation) fn check(tx: &Transaction<'_>, record: &Record) -> Result<()> {
    for r in &record.resources {
        if r.kind == REST && !r.state_parts.is_empty() {
            for (key, hash) in rows(tx, &record.region, &r.physical_id)? {
                if r.state_parts.get(&key) != Some(&hash) {
                    return Err(Error::validation(
                        "Stack API state changed or includes unowned rows; deletion refused.",
                    ));
                }
            }
        } else if !r.state_hash.is_empty() {
            let (current, _) = fingerprint(tx, &record.region, r)?;
            if !current.is_empty() && current != r.state_hash {
                return Err(Error::validation(
                    "Stack API state drifted; deletion refused to protect changed or unowned resources.",
                ));
            }
        }
    }
    Ok(())
}
