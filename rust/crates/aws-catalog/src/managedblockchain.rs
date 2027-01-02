//! Read regional Fabric networks and member summaries without loading member credentials.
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
