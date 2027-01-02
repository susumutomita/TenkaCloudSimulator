//! Fabric summaries and labels, without loading member credentials.
use crate::{
    attach::{Attachment, Hook, Input, fault, internal, reply, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{self, Raw},
    references::Result,
    store::page::{page_after, page_token},
    value::{Canonical, stamp},
};
use rusqlite::params;
use serde_json::{Value, json};
use time::OffsetDateTime;

pub(crate) const HOOKS: &[Attachment] = &[
    ("managedblockchain.TagResource.handle", Hook::Handle(labels)),
    (
        "managedblockchain.UntagResource.handle",
        Hook::Handle(labels),
    ),
    (
        "managedblockchain.ListTagsForResource.handle",
        Hook::Handle(labels),
    ),
    (
        "managedblockchain.ListMembers.handle",
        Hook::Handle(members),
    ),
    ("managedblockchain.ListNetworks.handle", Hook::Handle(list)),
    ("managedblockchain.GetNetwork.handle", Hook::Handle(get)),
];

fn arn(region: &str, id: &str) -> String {
    format!("arn:aws:managedblockchain:{region}::networks/{id}")
}

fn summary(region: &str, row: &rusqlite::Row<'_>) -> Result<Value> {
    let id: String = row.get("id")?;
    let created = OffsetDateTime::from_unix_timestamp_nanos(
        i128::from(row.get::<_, i64>("created_ms")?) * 1_000_000,
    )
    .map_err(|_| internal())?;
    let mut doc = json!({
        "Id":id, "Arn":arn(region,&id), "Name":row.get::<_,String>("name")?,
        "Framework":"HYPERLEDGER_FABRIC", "FrameworkVersion":row.get::<_,String>("framework_version")?,
        "Status":"AVAILABLE", "CreationDate":stamp::format(created)
    });
    if let Some(description) = row.get::<_, Option<String>>("description")? {
        doc["Description"] = description.into();
    }
    Ok(doc)
}

fn get(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let region = &q.call.region;
    let id = text(q.input, "NetworkId");
    q.auth.authorize(&arn(region, id))?;
    let mut stmt = q.db.prepare(
        "SELECT id,name,description,framework_version,created_ms,edition,voting,tags
        FROM aws_mb_networks WHERE region=? AND id=?",
    )?;
    let mut rows = stmt.query(params![region, id])?;
    let row = rows
        .next()?
        .ok_or_else(|| fault("notfound", "", format!("The network {id} does not exist.")))?;
    let mut doc = summary(region, row)?;
    doc["FrameworkAttributes"] = json!({"Fabric":{"Edition":row.get::<_,String>("edition")?}});
    for (member, column) in [("VotingPolicy", "voting"), ("Tags", "tags")] {
        let value: Value =
            serde_json::from_str(&row.get::<_, String>(column)?).map_err(|_| internal())?;
        doc[member] = value;
    }
    reply(q, &json!({"Network":doc}))
}

fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let region = &q.call.region;
    let [name, framework, status] = ["Name", "Framework", "Status"].map(|key| text(q.input, key));
    // The reference binds the cursor to this ordered JSON array.
    let scope = raw::escape(&json!([name, framework, status]).to_string());
    let after = match q.input.get("NextToken") {
        Some(Raw::String(token)) => page_after(token, q.call.name, region, &scope)
            .ok_or_else(|| fault("token", "", "The NextToken is not valid for this request."))?,
        _ => 0,
    };
    let limit = match input.get("MaxResults") {
        Some(Canonical::Integer(n)) => *n,
        _ => 10,
    };
    let mut stmt = q.db.prepare(
        "SELECT id,name,description,framework_version,created_ms,seq
        FROM aws_mb_networks WHERE region=?1 AND (?2='' OR name=?2)
        AND (?3='' OR ?3='HYPERLEDGER_FABRIC') AND (?4='' OR ?4='AVAILABLE')
        AND seq>?5 ORDER BY seq LIMIT ?6",
    )?;
    let mut rows = stmt.query(params![region, name, framework, status, after, limit + 1])?;
    let mut networks = Vec::new();
    let mut result = json!({});
    let mut seq = after;
    while let Some(row) = rows.next()? {
        if networks.len() == limit as usize {
            result["NextToken"] = page_token(q.call.name, region, &scope, seq).into();
            break;
        }
        seq = row.get("seq")?;
        networks.push(summary(region, row)?);
    }
    result["Networks"] = Value::Array(networks);
    reply(q, &result)
}

fn members(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let region = &q.call.region;
    let network = text(q.input, "NetworkId");
    q.auth.authorize(&arn(region, network))?;
    if !q.db.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_mb_networks WHERE region=? AND id=?)",
        params![region, network],
        |r| r.get::<_, bool>(0),
    )? {
        return Err(fault(
            "notfound",
            "",
            format!("The network {network} does not exist."),
        )
        .into());
    }
    let name = text(q.input, "Name");
    let status = text(q.input, "Status");
    let owned = match q.input.get("IsOwned") {
        Some(Raw::Bool(v)) => i64::from(*v),
        _ => -1,
    };
    let scope = raw::escape(&json!([network, name, status, owned]).to_string());
    let after = match q.input.get("NextToken") {
        Some(Raw::String(token)) => page_after(token, q.call.name, region, &scope)
            .ok_or_else(|| fault("token", "", "The NextToken is not valid for this request."))?,
        _ => 0,
    };
    let limit = match input.get("MaxResults") {
        Some(Canonical::Integer(n)) => *n,
        _ => 20,
    };
    let mut stmt = q.db.prepare(
        "SELECT seq,id,name,description,created_ms FROM aws_mb_members
        WHERE region=?1 AND network_id=?2 AND (?3='' OR name=?3)
        AND (?4='' OR ?4='AVAILABLE') AND ?5<>0 AND seq>?6 ORDER BY seq LIMIT ?7",
    )?;
    let mut rows = stmt.query(params![
        region,
        network,
        name,
        status,
        owned,
        after,
        limit + 1
    ])?;
    let mut items = Vec::new();
    let mut result = json!({});
    let mut last = after;
    while let Some(row) = rows.next()? {
        if items.len() == limit as usize {
            result["NextToken"] = page_token(q.call.name, region, &scope, last).into();
            break;
        }
        last = row.get(0)?;
        let id: String = row.get(1)?;
        let created = OffsetDateTime::from_unix_timestamp_nanos(
            i128::from(row.get::<_, i64>(4)?) * 1_000_000,
        )
        .map_err(|_| internal())?;
        let mut member = json!({
            "Id":id, "Name":row.get::<_,String>(2)?, "IsOwned":true,
            "Arn":format!("arn:aws:managedblockchain:{region}:{}:members/{id}",q.env.account),
            "Status":"AVAILABLE","CreationDate":stamp::format(created)
        });
        if let Some(desc) = row.get::<_, Option<String>>(3)? {
            member["Description"] = desc.into();
        }
        items.push(member);
    }
    result["Members"] = items.into();
    reply(q, &result)
}

// Table names are selected from constants. Only the tags column is read
// or written; a member's other fields are never materialized here.
fn labels(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    use rusqlite::OptionalExtension;
    let arn = text(q.input, "ResourceArn");
    q.auth.authorize(arn)?;
    let region = &q.call.region;
    let missing = || {
        fault(
            "notfound",
            "",
            format!("The resource {arn} does not exist."),
        )
    };
    let (account, resource) = arn
        .strip_prefix(&format!("arn:aws:managedblockchain:{region}:"))
        .and_then(|rest| rest.split_once(':'))
        .ok_or_else(missing)?;
    let (kind, id) = resource.split_once('/').ok_or_else(missing)?;
    let table = match kind {
        "networks" if account.is_empty() => "aws_mb_networks",
        "proposals" if account.is_empty() => "aws_mb_proposals",
        "nodes" if account == q.env.account => "aws_mb_nodes",
        "members" if account == q.env.account => "aws_mb_members",
        "invitations" if account == q.env.account => "aws_mb_invitations",
        "accessors" => {
            return Err(fault(
                "unimplemented",
                "",
                "Accessor billing metadata is outside the Fabric label store.",
            )
            .into());
        }
        _ => return Err(missing().into()),
    };
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    let encoded: String = tx
        .query_row(
            &format!("SELECT tags FROM {table} WHERE region=? AND id=?"),
            params![region, id],
            |r| r.get(0),
        )
        .optional()?
        .ok_or_else(missing)?;
    let mut tags: std::collections::BTreeMap<String, String> =
        serde_json::from_str(&encoded).map_err(|_| internal())?;
    match q.call.name {
        "ListTagsForResource" => return reply(q, &json!({"Tags":tags})),
        "TagResource" => {
            tags.extend(crate::attach::requested_tags(q, "Tags"));
            if tags.len() > 50 {
                return Err(
                    fault("tags", "", "At most 50 tags are supported per resource.").into(),
                );
            }
        }
        "UntagResource" => {
            let Some(Raw::Array(keys)) = q.input.get("TagKeys") else {
                return Err(internal().into());
            };
            for key in keys {
                let Raw::String(key) = key else {
                    return Err(internal().into());
                };
                tags.remove(key);
            }
        }
        _ => return Err(internal().into()),
    }
    let encoded = serde_json::to_string(&tags).map_err(|_| internal())?;
    crate::store::write::exactly_one(tx.execute(
        &format!("UPDATE {table} SET tags=? WHERE region=? AND id=?"),
        params![encoded, region, id],
    ))?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
