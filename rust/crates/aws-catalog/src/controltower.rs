//! Regional baseline definitions, landing zone metadata and stored operation history.
//! A baseline definition is regional. It has no account or enabled state.
use crate::{
    attach::{Attachment, Hook, Input, fault, generic, internal, reply, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    store::page::{page_after, page_token},
    value::{Canonical, stamp},
};

// These reads have no additional Control Tower preflight actions.
// The generic catalog still handles the normal request checks and projection.
// Only the separate labels can change, never a control or baseline.
pub(crate) const HOOKS: &[Attachment] = &[
    ("controltower.TagResource.handle", Hook::Handle(labels)),
    ("controltower.UntagResource.handle", Hook::Handle(labels)),
    (
        "controltower.ListTagsForResource.handle",
        Hook::Handle(labels),
    ),
    ("controltower.GetLandingZone", Hook::Handle(generic)),
    (
        "controltower.Resources.landingZone.projectResponse",
        Hook::Document(zone_status),
    ),
    ("controltower.ListLandingZones", Hook::Handle(zones)),
    ("controltower.GetControlOperation", Hook::Handle(history)),
    ("controltower.ListControlOperations", Hook::Handle(history)),
    (
        "controltower.GetLandingZoneOperation",
        Hook::Handle(history),
    ),
    (
        "controltower.ListLandingZoneOperations",
        Hook::Handle(history),
    ),
    ("controltower.ListBaselines", Hook::Handle(generic)),
    ("controltower.GetBaseline", Hook::Handle(generic)),
    (
        "controltower.Resources.baseline.supplied",
        Hook::Supplied(|_| {
            Ok(BASELINES
                .iter()
                .map(|&(id, name, description)| {
                    Fields::from([
                        ("id".into(), Raw::String(id.into())),
                        ("name".into(), Raw::String(name.into())),
                        ("description".into(), Raw::String(description.into())),
                    ])
                })
                .collect())
        }),
    ),
];

const BASELINES: &[(&str, &str, &str)] = &[
    (
        "4T4HA1KMO10S6311",
        "AuditBaseline",
        "Sets up resources to monitor security and compliance of accounts in your organization.",
    ),
    (
        "J8HX46AHS5MIKQPD",
        "LogArchiveBaseline",
        "Sets up a central repository for logs of API activities and resource configurations from accounts in your organization.",
    ),
    (
        "LN25R72TTG6IGPTQ",
        "IdentityCenterBaseline",
        "Sets up shared resources for AWS Identity Center, which prepares the AWSControlTowerBaseline to set up Identity Center access for accounts.",
    ),
    (
        "17BSJV3IGJ2QSGA2",
        "AWSControlTowerBaseline",
        "Sets up resources and mandatory controls for member accounts within the target OU, required for AWS Control Tower governance.",
    ),
    (
        "3WPD0NA6TJ9AOMU2",
        "BackupCentralVaultBaseline",
        "Sets up central AWS Backup vault in your organization.",
    ),
    (
        "H6C5JFCJJ3CPU3J5",
        "BackupAdminBaseline",
        "Sets up delegated admin and AWS Backup Audit Manager.",
    ),
    (
        "APO9ATVPBKFRRGLK",
        "BackupBaseline",
        "Sets up local Backup vault and attach Backup policy.",
    ),
];

use serde_json::{Value, json};
use time::OffsetDateTime;

fn zone_status(document: &mut Fields) {
    let deployed = matches!(document.get("manifest"),Some(Raw::Object(parts)) if parts.iter().any(|(name,part)|{
        let Raw::Object(settings)=part else{return false};
        match settings.get("enabled"){
            Some(Raw::Bool(enabled))=>*enabled,
            _=>name!="backup",
        }
    }));
    document.insert(
        "status".into(),
        Raw::String(if deployed { "FAILED" } else { "ACTIVE" }.into()),
    );
    document.insert("latestAvailableVersion".into(), Raw::String("4.0".into()));
}

// The account's single landing zone is visible from every Region.
fn zones(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    q.auth.authorize("*")?;
    let after = cursor(q, "")?;
    let mut rows = crate::store::read::list_kind(q.db, "controltower", "landingZone")?
        .into_iter()
        .filter(|row| after.is_none_or(|seq| row.seq > seq));
    let mut out = json!({"landingZones":[]});
    if let Some(row) = rows.next() {
        out["landingZones"] = json!([{"arn":row.arn}]);
        if rows.next().is_some() {
            out["nextToken"] = page_token(q.call.name, &q.call.region, "", row.seq).into();
        }
    }
    reply(q, &out)
}

// Filter order is part of the cursor format shared with ctPage.
const CONTROL: &[(&str, &str)] = &[
    ("controlIdentifiers", "controlIdentifier"),
    ("targetIdentifiers", "targetIdentifier"),
    ("enabledControlIdentifiers", "enabledControlIdentifier"),
    ("statuses", "status"),
    ("controlOperationTypes", "operationType"),
];
const ZONE: &[(&str, &str)] = &[("types", "operationType"), ("statuses", "status")];

fn history(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let region = &q.call.region;
    let op = q.call.name;
    let control = matches!(op, "GetControlOperation" | "ListControlOperations");
    let get = op.starts_with("Get");
    let id = text(q.input, "operationIdentifier");
    let filters = if control { CONTROL } else { ZONE };
    let values = filters
        .iter()
        .map(|(key, _)| {
            if let Some(Raw::Object(filter)) = q.input.get("filter")
                && let Some(Raw::Array(items)) = filter.get(*key)
            {
                return items
                    .iter()
                    .filter_map(|v| {
                        if let Raw::String(s) = v {
                            Some(s.as_str())
                        } else {
                            None
                        }
                    })
                    .collect::<Vec<_>>();
            }
            vec![]
        })
        .collect::<Vec<_>>();
    let scope = values
        .iter()
        .map(|v| {
            format!(
                "[{}]",
                v.iter()
                    .map(|s| format!("{s:?}"))
                    .collect::<Vec<_>>()
                    .join(" ")
            )
        })
        .collect::<Vec<_>>()
        .join("\0");
    let after = cursor(q, &scope)?;
    let limit = match input.get("maxResults") {
        Some(Canonical::Integer(n)) => *n as usize,
        _ => 100,
    };
    let cutoff = (q.env.now - time::Duration::days(90))
        .unix_timestamp_nanos()
        .div_euclid(1_000_000) as i64;
    let sql = if control {
        "SELECT seq,id,type,at_ms,control,target,enabled_control FROM aws_ct_operations
         WHERE region=?1 AND at_ms>=?2 AND (?3 IS NULL OR seq<?3) AND (?4 IS NULL OR id=?4) ORDER BY seq DESC"
    } else {
        "SELECT seq,id,type,at_ms,failure FROM aws_ct_landing_zone_operations
         WHERE region=?1 AND at_ms>=?2 AND (?3 IS NULL OR seq<?3) AND (?4 IS NULL OR id=?4) ORDER BY seq DESC"
    };
    let mut stmt = q.db.prepare(sql)?;
    let mut rows = stmt.query(rusqlite::params![region, cutoff, after, get.then_some(id)])?;
    let mut items = Vec::new();
    let mut last = 0;
    let mut result = json!({});
    while let Some(row) = rows.next()? {
        let at = OffsetDateTime::from_unix_timestamp_nanos(
            i128::from(row.get::<_, i64>(3)?) * 1_000_000,
        )
        .map_err(|_| internal())?;
        let time = stamp::format(at);
        let mut item = json!({"operationIdentifier":row.get::<_,String>(1)?,"operationType":row.get::<_,String>(2)?,"status":"SUCCEEDED","startTime":time,"endTime":time});
        if control {
            for (index, key) in [
                "controlIdentifier",
                "targetIdentifier",
                "enabledControlIdentifier",
            ]
            .iter()
            .enumerate()
            {
                item[*key] = row.get::<_, String>(4 + index)?.into();
            }
        } else {
            let failure: String = row.get(4)?;
            if !failure.is_empty() {
                item["status"] = "FAILED".into();
                item["statusMessage"] = failure.into();
            }
        }
        if get {
            result[if control {
                "controlOperation"
            } else {
                "operationDetails"
            }] = item;
            return reply(q, &result);
        }
        if filters.iter().zip(&values).any(|((_, key), choices)| {
            !choices.is_empty() && !choices.iter().any(|s| item[*key] == *s)
        }) {
            continue;
        }
        if items.len() == limit {
            result["nextToken"] = page_token(op, region, &scope, last).into();
            break;
        }
        last = row.get(0)?;
        items.push(item);
    }
    if get {
        let kind = if control {
            "control operation"
        } else {
            "operation"
        };
        return Err(fault(
            "notfound",
            "ResourceNotFoundException",
            format!("The {kind} {id} does not exist."),
        )
        .into());
    }
    result[if control {
        "controlOperations"
    } else {
        "landingZoneOperations"
    }] = Value::Array(items);
    reply(q, &result)
}

fn cursor(q: &Lookup<'_, '_, '_, '_>, scope: &str) -> Result<Option<i64>> {
    Ok(match text(q.input, "nextToken") {
        "" => None,
        token => Some(
            page_after(token, q.call.name, &q.call.region, scope).ok_or_else(|| {
                fault(
                    "validation",
                    "ValidationException",
                    "The pagination token does not match this request.",
                )
            })?,
        ),
    })
}

// Enabled controls use a dedicated label table. Ordinary catalog labels
// on stored landing zones and baselines retain the shared row checks.
fn labels(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, "resourceArn");
    if !arn.contains(":enabledcontrol/") {
        return generic(q, input, out);
    }
    q.auth.authorize(arn)?;
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    let exists: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_ct_enabled_controls WHERE arn=? AND region=?)",
        rusqlite::params![arn, q.call.region],
        |r| r.get(0),
    )?;
    if !exists {
        return Err(fault(
            "notfound",
            "ResourceNotFoundException",
            format!("The enabled control {arn} does not exist."),
        )
        .into());
    }
    match q.call.name {
        "TagResource" => {
            for (key, value) in crate::attach::requested_tags(q, "tags") {
                tx.execute("INSERT INTO aws_ct_tags(arn,key,value) VALUES(?,?,?) ON CONFLICT(arn,key) DO UPDATE SET value=excluded.value",rusqlite::params![arn,key,value])?;
            }
            let count: i64 =
                tx.query_row("SELECT count(*) FROM aws_ct_tags WHERE arn=?", [arn], |r| {
                    r.get(0)
                })?;
            if count > 200 {
                return Err(fault(
                    "validation",
                    "ValidationException",
                    "An enabled control holds at most 200 tags.",
                )
                .into());
            }
        }
        "UntagResource" => {
            let Some(Raw::Array(keys)) = q.input.get("tagKeys") else {
                return Err(internal().into());
            };
            for key in keys {
                let Raw::String(key) = key else {
                    return Err(internal().into());
                };
                tx.execute("DELETE FROM aws_ct_tags WHERE arn=? AND key=?", [arn, key])?;
            }
        }
        "ListTagsForResource" => {
            let tags: std::collections::BTreeMap<String, String> = tx
                .prepare("SELECT key,value FROM aws_ct_tags WHERE arn=?")?
                .query_map([arn], |r| Ok((r.get(0)?, r.get(1)?)))?
                .collect::<rusqlite::Result<_>>()?;
            return reply(q, &serde_json::json!({"tags":tags}));
        }
        _ => return Err(internal().into()),
    }
    crate::mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
