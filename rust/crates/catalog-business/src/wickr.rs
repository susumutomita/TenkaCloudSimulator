//! Existing local Wickr network records. Only the label column can change.
//! No account provisioning, group settings, credentials or communication.
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{self, Row, page, read, write},
    value::{Canonical, Failure},
};

pub(super) const HOOKS: &[Attachment] = &[
    ("wickr.GetNetwork", Hook::Handle(record)),
    ("wickr.ListNetworks", Hook::Handle(list)),
    ("wickr.GetUsersCount", Hook::Handle(record)),
    ("wickr.GetBotsCount", Hook::Handle(record)),
    ("wickr.ListTagsForResource", Hook::Handle(record)),
    ("wickr.TagResource", Hook::Handle(record)),
    ("wickr.UntagResource", Hook::Handle(record)),
];

fn invalid(message: &str) -> Failure {
    attach::fault("validation", "ValidationError", message)
}
fn label(key: &str) -> Result<()> {
    if key.to_ascii_lowercase().starts_with("aws:") {
        return Err(invalid("Reserved tag key.").into());
    }
    Ok(())
}
fn missing() -> Failure {
    attach::fault(
        "notfound",
        "ResourceNotFoundError",
        "Network does not exist in this Region.",
    )
}
fn summary(row: &Row, account: &str) -> Result<Value> {
    let mut item = json!({"networkId":row.id,"networkArn":row.arn,
        "awsAccountId":account,"tags":row.tags,"migrationState":0});
    let doc = attach::plain(&row.document)?;
    for field in [
        "networkName",
        "accessLevel",
        "standing",
        "freeTrialExpiration",
    ] {
        if let Some(v) = doc.get(field) {
            item[field] = v.clone();
        }
    }
    Ok(item)
}

fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let size = match input.get("maxResults") {
        Some(Canonical::Integer(n)) if (1..=100).contains(n) => *n as usize,
        None => 10,
        _ => return Err(invalid("maxResults must be between 1 and 100.").into()),
    };
    let sort = match text(q.input, "sortFields") {
        "" | "networkId" => "networkId",
        "networkName" => "networkName",
        _ => return Err(invalid("Sort by networkId or networkName.").into()),
    };
    let ascending = text(q.input, "sortDirection") == "ASC";
    let scope = format!("{}:{sort}:{ascending}", q.env.account);
    let region = &q.call.region;
    let mut rows = read::list(q.db, "wickr", region, "network", "")?;
    rows.retain(|r| r.arn == format!("arn:aws:wickr:{region}:{}:network/{}", q.env.account, r.id));
    rows.sort_by(|a, b| {
        if sort == "networkName" {
            a.name.cmp(&b.name).then(a.id.cmp(&b.id))
        } else {
            a.id.cmp(&b.id)
        }
    });
    if !ascending {
        rows.reverse();
    }
    let start = match text(q.input, "nextToken") {
        "" => 0,
        token => page::page_after(token, q.call.name, region, &scope)
            .and_then(|n| usize::try_from(n).ok())
            .filter(|n| *n <= rows.len())
            .ok_or_else(|| invalid("Invalid nextToken."))?,
    };
    let end = (start + size).min(rows.len());
    let items = rows[start..end]
        .iter()
        .map(|r| summary(r, q.env.account))
        .collect::<Result<Vec<_>>>()?;
    let mut result = json!({"networks":items});
    if end < rows.len() {
        result["nextToken"] = page::page_token(q.call.name, region, &scope, end as i64).into();
    }
    attach::reply(q, &result)
}

fn record(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let region = &q.call.region;
    let prefix = format!("arn:aws:wickr:{region}:{}:network/", q.env.account);
    let arn = if q.input.contains_key("arn") {
        text(q.input, "arn").to_owned()
    } else {
        format!("{prefix}{}", text(q.input, "networkId"))
    };
    q.auth.authorize(&arn)?;
    let id = arn
        .strip_prefix(&prefix)
        .filter(|v| v.len() == 8 && v.bytes().all(|b| b.is_ascii_digit()))
        .ok_or_else(missing)?;
    let writing = matches!(q.call.name, "TagResource" | "UntagResource");
    let tx = if writing {
        mutation::begin(q.call.request, q.db)?
    } else {
        q.db.unchecked_transaction()?
    };
    let mut row = match read::find_identity(&tx, "wickr", region, "network", "", id) {
        Ok(row) if row.arn == arn && row.id == id => row,
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(attach::fault(
                "notfound",
                "ResourceNotFoundError",
                format!("The network {id} does not exist."),
            )
            .into());
        }
        Err(e) => return Err(e.into()),
    };
    let result = match q.call.name {
        "GetNetwork" => summary(&row, q.env.account)?,
        "GetUsersCount" | "GetBotsCount" => {
            let users = q.call.name == "GetUsersCount";
            let kind = if users { "user" } else { "bot" };
            let n: i64 = tx.query_row(
                "SELECT count(*) FROM aws_catalog_resources
                 WHERE service='wickr' AND region=? AND kind=? AND parent=?",
                [region.as_str(), kind, id],
                |r| r.get(0),
            )?;
            if users {
                json!({"active":0,"pending":n,"rejected":0,"total":n,"remaining":(30-n).max(0)})
            } else {
                json!({"active":0,"pending":n,"total":n})
            }
        }
        "ListTagsForResource" => json!({"tags":row.tags}),
        "TagResource" | "UntagResource" => {
            if q.call.name == "TagResource" {
                let tags = attach::requested_tags(q, "tags");
                for key in tags.keys() {
                    label(key)?;
                }
                row.tags.extend(tags);
                if row.tags.len() > 50 {
                    return Err(invalid("A network holds at most 50 tags.").into());
                }
            } else {
                let Some(Raw::Array(keys)) = q.input.get("tagKeys") else {
                    return Err(internal().into());
                };
                for key in keys {
                    let Raw::String(k) = key else {
                        return Err(internal().into());
                    };
                    label(k)?;
                    row.tags.remove(k);
                }
            }
            write::update_row(&tx, &row)?;
            json!({})
        }
        _ => return Err(internal().into()),
    };
    let reply = attach::reply(q, &result)?;
    if writing {
        mutation::commit(q.call.request, tx)?;
    } else {
        tx.commit()?;
    }
    Ok(reply)
}
