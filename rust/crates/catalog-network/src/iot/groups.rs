//! Which things belong to which static thing groups. A membership binds the
//! identifiers, so a new thing or group of the same name starts without any.
use super::{answer, fields, given, named, number, object, refuse, registered, scope, words};
use rusqlite::params;
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{Error::Database, page},
};

pub(super) const HOOKS: &[Attachment] = &[
    ("iot.AddThingToThingGroup.handle", Hook::Handle(change)),
    ("iot.RemoveThingFromThingGroup.handle", Hook::Handle(change)),
    ("iot.ListThingsInThingGroup.handle", Hook::Handle(list)),
    ("iot.ListThingGroupsForThing.handle", Hook::Handle(list)),
];

/// The documented quota of thing groups that a thing can belong to.
const GROUPS: i64 = 10;
const PAGE: i64 = 100;

/// A request names each side by name or by ARN. When it sends both, they must
/// name the same resource.
fn side(
    q: &Lookup<'_, '_, '_, '_>,
    by_name: &str,
    by_arn: &str,
    kind: &str,
    label: &str,
) -> Result<String> {
    match (given(q.input, by_name), given(q.input, by_arn)) {
        (Some(name), Some(arn)) if arn != named(q, kind, name) => {
            Err(refuse(format!("{by_name} and {by_arn} name different {label}s.")).into())
        }
        (Some(name), _) => Ok(named(q, kind, name)),
        (None, Some(arn)) => Ok(arn.into()),
        (None, None) => Err(refuse(format!("Specify {by_name} or {by_arn}.")).into()),
    }
}

fn change(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let thing = side(q, "thingName", "thingArn", "thing", "thing")?;
    let group = side(
        q,
        "thingGroupName",
        "thingGroupArn",
        "thinggroup",
        "thing group",
    )?;
    q.auth.authorize(&thing)?;
    q.auth.authorize(&group)?;
    let region = q.call.region.as_str();
    let tx = mutation::begin(q.call.request, q.db)?;
    let thing = registered(&tx, region, q.env.account, &thing, "thing")?;
    let group = registered(&tx, region, q.env.account, &group, "thingGroup")?;
    tx.execute(
        "DELETE FROM aws_iot_group_members WHERE region=? AND (
            NOT EXISTS (SELECT 1 FROM aws_catalog_resources r WHERE r.service='iot' AND r.region=aws_iot_group_members.region AND r.kind='thing' AND r.parent='' AND r.id=thing_id) OR
            NOT EXISTS (SELECT 1 FROM aws_catalog_resources r WHERE r.service='iot' AND r.region=aws_iot_group_members.region AND r.kind='thingGroup' AND r.parent='' AND r.id=group_id))",
        [region],
    )
    .map_err(Database)?;
    if q.call.name == "RemoveThingFromThingGroup" {
        tx.execute(
            "DELETE FROM aws_iot_group_members WHERE region=? AND group_id=? AND thing_id=?",
            [region, &group.id, &thing.id],
        )
        .map_err(Database)?;
    } else {
        let (groups, member): (i64, i64) = tx
            .query_row(
                "SELECT COUNT(*), COALESCE(SUM(group_id=?),0) FROM aws_iot_group_members WHERE region=? AND thing_id=?",
                [&group.id, region, &thing.id],
                |row| Ok((row.get(0)?, row.get(1)?)),
            )
            .map_err(Database)?;
        if member == 0 {
            if groups >= GROUPS {
                return Err(refuse(format!(
                    "A thing can be added to a maximum of {GROUPS} thing groups; {} already belongs to {groups}.",
                    thing.name
                ))
                .into());
            }
            tx.execute(
                "INSERT INTO aws_iot_group_members(region, group_id, thing_id) VALUES(?,?,?)",
                [region, &group.id, &thing.id],
            )
            .map_err(Database)?;
        }
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

/// The live rows on the other side of a membership, in the order added.
fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let things = q.call.name == "ListThingsInThingGroup";
    let (arn, kind) = if things {
        let name = text(q.input, "thingGroupName");
        (named(q, "thinggroup", name), "thingGroup")
    } else {
        (named(q, "thing", text(q.input, "thingName")), "thing")
    };
    q.auth.authorize(&arn)?;
    let (name, region) = (q.call.name, q.call.region.as_str());
    let scope = format!("{}\0{}", q.call.principal, scope(input)?);
    let limit = number(q.input, "maxResults").unwrap_or(PAGE);
    let after = match given(q.input, "nextToken") {
        None => 0,
        Some(token) => page::page_after(token, name, region, &scope)
            .ok_or_else(|| refuse("The nextToken was not issued for this request."))?,
    };
    let subject = registered(q.db, region, q.env.account, &arn, kind)?;
    let (other, column, key) = if things {
        ("thing", "thing_id", "group_id")
    } else {
        ("thingGroup", "group_id", "thing_id")
    };
    let mut statement = q
        .db
        .prepare(&format!(
            "SELECT m.rowid, r.name, r.arn FROM aws_iot_group_members m JOIN aws_catalog_resources r
                ON r.service='iot' AND r.region=m.region AND r.parent='' AND r.kind=? AND r.id=m.{column}
                WHERE m.region=? AND m.{key}=? AND m.rowid>? ORDER BY m.rowid LIMIT ?"
        ))
        .map_err(Database)?;
    let found = statement
        .query_map(
            params![other, region, subject.id, after, limit + 1],
            |row| {
                let (name, arn): (String, String) = (row.get(1)?, row.get(2)?);
                let item = if things {
                    words(name)
                } else {
                    object([("groupName", words(name)), ("groupArn", words(arn))])
                };
                Ok((row.get::<_, i64>(0)?, item))
            },
        )
        .and_then(|rows| rows.collect::<rusqlite::Result<Vec<_>>>())
        .map_err(Database)?;
    let (shown, next) = super::cut(found, None, limit, true);
    let member = if things { "things" } else { "thingGroups" };
    let mut out = fields([(member, Raw::Array(shown))]);
    if let Some(last) = next {
        let token = page::page_token(name, region, &scope, last);
        out.insert("nextToken".into(), words(token));
    }
    answer(q, out)
}
