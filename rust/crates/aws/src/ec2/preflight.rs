//! EC2 catalog reads: the records of the VPC deletion preflight, security group
//! rules, network interfaces, addresses and tags. The operation's filter paths
//! and resource kind come from the same catalog as the SDK.
mod computed;
mod output;
#[cfg(test)]
mod tests;
use super::{
    Failure, Result,
    security::rules::{
        self,
        input::{self, form},
    },
    selection::filters::Filter,
};
use http::Response;
use rusqlite::Transaction;
use serde_json::Value;
use std::{collections::BTreeMap, sync::OnceLock};
use tenka_sim_core::{
    Host,
    policy::{Decision, Snapshot},
};

struct Spec {
    kind: String,
    names: String,
    missing: String,
    paths: BTreeMap<String, String>,
}

fn catalog() -> &'static Value {
    static CATALOG: OnceLock<Value> = OnceLock::new();
    CATALOG.get_or_init(|| {
        serde_json::from_str(include_str!(concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../../generated/catalog/ec2.json"
        )))
        .expect("generated EC2 catalog")
    })
}

fn spec(action: &str) -> Result<&'static Spec> {
    static SPECS: OnceLock<BTreeMap<String, Spec>> = OnceLock::new();
    SPECS
        .get_or_init(|| {
            let catalog = catalog();
            let resources = catalog["Resources"].as_array().expect("catalog resources");
            catalog["Ops"]
                .as_array()
                .expect("catalog operations")
                .iter()
                .filter_map(|op| {
                    let name = op["Name"].as_str()?;
                    if !supported(name)
                        || op["Kind"] != "list"
                        || op["ListRequiresWildcard"] != true
                    {
                        return None;
                    }
                    let resource = resources.iter().find(|r| r["Kind"] == op["Resource"])?;
                    Some((
                        name.into(),
                        Spec {
                            kind: op["Resource"].as_str()?.into(),
                            names: op["Names"].as_str()?.into(),
                            missing: resource["Missing"].as_str()?.into(),
                            paths: serde_json::from_value(op["Filters"].clone()).ok()?,
                        },
                    ))
                })
                .collect()
        })
        .get(action)
        .ok_or_else(Failure::internal)
}

pub(super) fn supported(action: &str) -> bool {
    matches!(
        action,
        "DescribeVpnGateways"
            | "DescribeVpcEndpoints"
            | "DescribeTransitGatewayVpcAttachments"
            | "DescribeDhcpOptions"
            | "DescribeManagedPrefixLists"
    ) || computed::supported(action)
}

#[derive(Default)]
struct Row {
    seq: i64,
    identities: [String; 3],
    doc: Value,
    tags: BTreeMap<String, String>,
}

/// The records of a kind. Without `parents`, only those that belong to no other.
fn read(tx: &Transaction<'_>, region: &str, kind: &str, parents: bool) -> Result<Vec<Row>> {
    let mut query = tx.prepare(
        "SELECT seq,id,name,arn,document,tags FROM aws_catalog_resources
        WHERE service='ec2' AND region=?1 AND kind=?2 AND (parent='' OR ?3) ORDER BY seq",
    )?;
    let mut rows = query.query((region, kind, parents))?;
    let mut out = vec![];
    while let Some(row) = rows.next()? {
        let doc: Value =
            serde_json::from_str(&row.get::<_, String>(4)?).map_err(|_| Failure::internal())?;
        if !doc.is_object() {
            return Err(Failure::internal());
        }
        let tags: BTreeMap<String, String> =
            serde_json::from_str(&row.get::<_, String>(5)?).map_err(|_| Failure::internal())?;
        if !parents
            && kind == "transitGatewayAttachment"
            && doc["ResourceType"] == "direct-connect-gateway"
        {
            continue;
        }
        out.push(Row {
            seq: row.get(0)?,
            identities: [row.get(1)?, row.get(2)?, row.get(3)?],
            doc,
            tags,
        });
    }
    Ok(out)
}

/// The values that a path such as `Groups[].GroupId` names in a document.
fn items<'a>(document: &'a Value, path: &str) -> Vec<&'a Value> {
    path.split('.').fold(vec![document], |found, segment| {
        let (name, list) = segment
            .strip_suffix("[]")
            .map_or((segment, false), |name| (name, true));
        let values = found.into_iter().filter_map(|value| value.get(name));
        if list {
            values.filter_map(Value::as_array).flatten().collect()
        } else {
            values.collect()
        }
    })
}

impl Row {
    fn selected(&self, filter: &Filter, paths: &BTreeMap<String, String>) -> bool {
        if let Some(key) = filter.name.strip_prefix("tag:") {
            return self.tags.get(key).is_some_and(|value| filter.test(value));
        }
        if filter.name == "tag-key" {
            return self.tags.keys().any(|key| filter.test(key));
        }
        items(&self.doc, &paths[&filter.name])
            .into_iter()
            .any(|value| match value {
                Value::String(s) => filter.test(s),
                Value::Number(n) => filter.test(&n.to_string()),
                Value::Bool(b) => filter.test(if *b { "true" } else { "false" }),
                _ => false,
            })
    }
}

fn filters(input: &Value, paths: &BTreeMap<String, String>) -> Result<Vec<Filter>> {
    Filter::catalog(
        input["Filters"].as_array().into_iter().flatten().map(|f| {
            let values = f["Values"]
                .as_array()
                .into_iter()
                .flatten()
                .filter_map(Value::as_str)
                .map(String::from)
                .collect();
            (f["Name"].as_str().unwrap_or_default().into(), values)
        }),
        &paths.keys().map(String::as_str).collect::<Vec<_>>(),
    )
}

// Catalog cursors bind the canonical input, excluding DryRun and paging
// controls. The suffix is a sequence number, never a position in this page.
fn digest(action: &str, region: &str, input: &Value) -> String {
    let scope = crate::sdk::digest_text(crate::shared::wire::encode(input).as_bytes());
    crate::sdk::digest_text(format!("{action}\0{region}\0{scope}").as_bytes())[..16].into()
}

/// What a cursor continues after.
fn after(token: &Value, prefix: &str) -> Result<i64> {
    match token.as_str() {
        None | Some("") => Ok(0),
        Some(text) => text
            .strip_prefix(prefix)
            .filter(|v| {
                v.len() == 16
                    && v.bytes()
                        .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
            })
            .and_then(|v| i64::from_str_radix(v, 16).ok())
            .ok_or_else(|| {
                Failure::invalid(
                    "InvalidNextToken",
                    "Invalid pagination token for this request.",
                )
            }),
    }
}

fn damaged(_: Failure) -> Failure {
    Failure {
        message: "Simulator catalog state operation failed.".into(),
        ..Failure::internal()
    }
}

fn dry_run() -> Failure {
    Failure {
        status: 412,
        ..Failure::invalid(
            "DryRunOperation",
            "Request would have succeeded, but DryRun flag is set.",
        )
    }
}

fn page(
    tx: &Transaction<'_>,
    region: &str,
    action: &str,
    fields: &rules::Fields,
    grant: impl FnOnce() -> Result<()>,
) -> Result<String> {
    let mut input = form::decode(action, fields)?;
    input::listed(&input)?;
    if computed::supported(action) {
        return computed::page(tx, region, action, input, grant);
    }
    let spec = spec(action)?;
    let args = input.as_object_mut().ok_or_else(Failure::internal)?;
    let dry = args.remove("DryRun") == Some(Value::Bool(true));
    let token = args.remove("NextToken").unwrap_or_default();
    let max = args.remove("MaxResults").and_then(|n| n.as_i64());
    let filters = filters(&input, &spec.paths)?;
    if max.is_some_and(|n| n < 1) {
        return Err(Failure::invalid(
            "InvalidParameterValue",
            "MaxResults must be at least 1.",
        ));
    }
    grant()?;
    let rows = read(tx, region, &spec.kind, false).map_err(damaged)?;
    let mut selected = vec![];
    if let Some(ids) = input[&spec.names].as_array() {
        for id in ids {
            let id = id.as_str().unwrap_or_default();
            let row = rows
                .iter()
                .rev()
                .find(|r| r.identities.iter().any(|v| v == id))
                .ok_or_else(|| {
                    Failure::invalid(
                        &spec.missing,
                        &format!("The {} {id} does not exist.", spec.kind),
                    )
                })?;
            selected.push(row)
        }
    } else {
        selected.extend(&rows)
    }
    selected.retain(|row| filters.iter().all(|f| row.selected(f, &spec.paths)));
    let prefix = digest(action, region, &input);
    let after = after(&token, &prefix)?;
    let limit = if action == "DescribeVpnGateways" {
        usize::MAX
    } else {
        max.unwrap_or(100).min(100) as usize
    };
    if after > 0 || selected.len() > limit {
        selected.sort_by_key(|r| r.seq)
    }
    selected.retain(|r| r.seq > after);
    let next = if selected.len() > limit {
        selected.truncate(limit);
        Some(format!("{prefix}{:016x}", selected[limit - 1].seq))
    } else {
        None
    };
    if dry {
        return Err(dry_run());
    }
    output::render(action, &selected, next)
}

pub(super) fn handle(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    policy: &Snapshot,
    action: &str,
    fields: &rules::Fields,
) -> Result<Response<Vec<u8>>> {
    let id = crate::shared::audit::uuid(host).map_err(|_| Failure::internal())?;
    let mut decision = None;
    let result = page(tx, region, action, fields, || {
        let d = policy.decision(&format!("ec2:{action}"), "*");
        decision = Some(d.as_str());
        if d == Decision::Allowed {
            Ok(())
        } else {
            Err(Failure::denied(
                "UnauthorizedOperation",
                &format!("IAM evaluation: {}", d.as_str()),
            ))
        }
    });
    rules::response(action, &id, decision, result)
}
