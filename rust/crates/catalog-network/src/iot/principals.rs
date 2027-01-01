//! The policies and the things that a certificate is attached to. Both are
//! named by ARN, so a deleted policy or thing leaves no attachment behind.
use super::{
    BY_MARKER, BY_TOKEN, Item, absent, certificates, named, not_found, object, paged, refuse, words,
};
use rusqlite::{Connection, Params, params};
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, Input, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{Error::Database, Row, read, write},
};

pub(super) const HOOKS: &[Attachment] = &[
    ("iot.AttachPolicy.handle", Hook::Handle(attach_policy)),
    ("iot.DetachPolicy.handle", Hook::Handle(detach_policy)),
    ("iot.ListAttachedPolicies.handle", Hook::Handle(policies)),
    ("iot.ListTargetsForPolicy.handle", Hook::Handle(targets)),
    (
        "iot.AttachThingPrincipal.handle",
        Hook::Handle(attach_thing),
    ),
    (
        "iot.DetachThingPrincipal.handle",
        Hook::Handle(detach_thing),
    ),
    ("iot.ListThingPrincipals.handle", Hook::Handle(principals)),
    ("iot.ListPrincipalThings.handle", Hook::Handle(things)),
];

/// The documented quota of policies that one certificate can have.
const POLICIES: i64 = 10;
/// Attachments per Region, a simulator choice.
const ATTACHMENTS: i64 = 10_000;

/// The certificate that an ARN names, and whether it is one of this Region
/// and account.
struct Target {
    id: String,
    local: bool,
}

fn certificate(q: &Lookup<'_, '_, '_, '_>, member: &str) -> Result<Target> {
    let parts = text(q.input, member).splitn(6, ':').collect::<Vec<_>>();
    if let ["arn", "aws", "iot", region, account, resource] = parts[..]
        && let Some(id) = resource.strip_prefix("cert/")
        && !region.is_empty()
        && region
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
        && account.len() == 12
        && account.bytes().all(|b| b.is_ascii_digit())
        && id.len() == 64
        && id.bytes().all(|b| matches!(b, b'a'..=b'f' | b'0'..=b'9'))
    {
        return Ok(Target {
            id: id.into(),
            local: region == q.call.region && account == q.env.account,
        });
    }
    Err(refuse(format!("{member} must be the ARN of an X.509 certificate (arn:aws:iot:<region>:<account>:cert/<certificateId>); thing groups, Amazon Cognito identities and other principals are not supported by the simulator.")).into())
}

/// Refuse a certificate of another Region or account.
fn local(q: &Lookup<'_, '_, '_, '_>, member: &str, target: &Target) -> Result<()> {
    if target.local {
        return Ok(());
    }
    let arn = text(q.input, member);
    Err(not_found(format!(
        "The certificate {arn} does not exist in this Region and account."
    ))
    .into())
}

fn policy(db: &Connection, arn: &str, name: &str) -> Result<()> {
    match read::find_arn(db, "iot", arn) {
        Ok(_) => Ok(()),
        Err(error) if absent(&error) => {
            Err(not_found(format!("The policy {name} does not exist.")).into())
        }
        Err(error) => Err(error.into()),
    }
}

/// Only the name identifies a thing here.
fn thing(db: &Connection, region: &str, name: &str) -> Result<Row> {
    read::find_by(db, "iot", region, "thing", "", name, "name").map_err(|error| {
        if absent(&error) {
            not_found(format!("The thing {name} does not exist.")).into()
        } else {
            error.into()
        }
    })
}

/// The rows of a list in attachment order: a place and up to two texts.
pub(super) fn rows(
    db: &Connection,
    query: &str,
    args: impl Params,
    shown: impl Fn(String, String) -> Raw,
) -> Result<Vec<Item>> {
    let mut statement = db.prepare(query).map_err(Database)?;
    let found = statement
        .query_map(args, |row| {
            Ok((row.get(0)?, shown(row.get(1)?, row.get(2)?)))
        })
        .and_then(Iterator::collect)
        .map_err(Database)?;
    Ok(found)
}

fn attach_policy(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let name = text(q.input, "policyName");
    let target = certificate(q, "target")?;
    q.auth.authorize(text(q.input, "target"))?;
    local(q, "target", &target)?;
    let region = q.call.region.as_str();
    let arn = named(q, "policy", name);
    let tx = mutation::begin(q.call.request, q.db)?;
    policy(&tx, &arn, name)?;
    certificates::read(&tx, region, &target.id)?;
    let (attached, count): (i64, i64) = tx
        .query_row(
            "SELECT (SELECT count(*) FROM aws_iot_policy_targets WHERE region=?1 AND certificate=?2 AND policy=?3),(SELECT count(*) FROM aws_iot_policy_targets WHERE region=?1 AND certificate=?2)",
            [region, &target.id, &arn],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .map_err(Database)?;
    if attached == 0 {
        if count >= POLICIES {
            return Err(fault(
                "limit",
                "LimitExceededException",
                "At most 10 policies can be attached to a certificate.",
            )
            .into());
        }
        let seq = write::next_seq(&tx)?;
        write::exactly_one(tx.execute(
            "INSERT INTO aws_iot_policy_targets VALUES(?,?,?,?)",
            params![region, arn, target.id, seq],
        ))?;
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

fn detach_policy(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let target = certificate(q, "target")?;
    q.auth.authorize(text(q.input, "target"))?;
    if target.local {
        let arn = named(q, "policy", text(q.input, "policyName"));
        let tx = mutation::begin(q.call.request, q.db)?;
        tx.execute(
            "DELETE FROM aws_iot_policy_targets WHERE region=? AND certificate=? AND policy=?",
            [&q.call.region, &target.id, &arn],
        )
        .map_err(Database)?;
        mutation::commit(q.call.request, tx)?;
    }
    Ok(Fields::new())
}

fn policies(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let target = certificate(q, "target")?;
    q.auth.authorize("*")?;
    local(q, "target", &target)?;
    certificates::read(q.db, &q.call.region, &target.id)?;
    let items = rows(
        q.db,
        "SELECT t.seq,r.name,r.arn FROM aws_iot_policy_targets t JOIN aws_catalog_resources r ON r.arn=t.policy WHERE t.region=? AND t.certificate=? ORDER BY t.seq",
        [&q.call.region, &target.id],
        |name, arn| object([("policyName", words(name)), ("policyArn", words(arn))]),
    )?;
    paged(q, items, &target.id, true, &BY_MARKER, "policies")
}

fn targets(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let name = text(q.input, "policyName");
    let arn = named(q, "policy", name);
    q.auth.authorize(&arn)?;
    policy(q.db, &arn, name)?;
    let items = rows(
        q.db,
        "SELECT seq,certificate,'' FROM aws_iot_policy_targets WHERE region=? AND policy=? ORDER BY seq",
        [&q.call.region, &arn],
        |id, _| words(certificates::arn(q, &id)),
    )?;
    paged(q, items, &arn, true, &BY_MARKER, "targets")
}

/// Whether a certificate that other things have can go to one more.
fn shareable(others: i64, exclusive_others: i64, exclusive: bool) -> Result<()> {
    if exclusive_others > 0 {
        return Err(refuse("The certificate is attached exclusively to another thing; detach it from that thing first.").into());
    }
    if exclusive && others > 0 {
        return Err(refuse(
            "The certificate is attached to other things, so it cannot be attached exclusively.",
        )
        .into());
    }
    Ok(())
}

fn attach_thing(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let exclusive = text(q.input, "thingPrincipalType") == "EXCLUSIVE_THING";
    let target = certificate(q, "principal")?;
    q.auth.authorize(text(q.input, "principal"))?;
    local(q, "principal", &target)?;
    let region = q.call.region.as_str();
    let tx = mutation::begin(q.call.request, q.db)?;
    let thing = thing(&tx, region, text(q.input, "thingName"))?;
    certificates::read(&tx, region, &target.id)?;
    let (others, exclusive_others) = tx
        .query_row(
            "SELECT count(*),COALESCE(sum(exclusive),0) FROM aws_iot_thing_principals WHERE region=? AND certificate=? AND thing<>?",
            [region, &target.id, &thing.arn],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .map_err(Database)?;
    shareable(others, exclusive_others, exclusive)?;
    let total: i64 = tx
        .query_row(
            "SELECT count(*) FROM aws_iot_thing_principals WHERE region=?",
            [region],
            |row| row.get(0),
        )
        .map_err(Database)?;
    if total >= ATTACHMENTS {
        return Err(refuse(format!(
            "The simulator stores at most {ATTACHMENTS} thing-principal attachments per Region."
        ))
        .into());
    }
    let seq = write::next_seq(&tx)?;
    tx.execute(
        "INSERT INTO aws_iot_thing_principals VALUES(?,?,?,?,?) ON CONFLICT(region,thing,certificate) DO UPDATE SET exclusive=excluded.exclusive",
        params![region, thing.arn, target.id, exclusive, seq],
    )
    .map_err(Database)?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

fn detach_thing(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let target = certificate(q, "principal")?;
    q.auth.authorize(text(q.input, "principal"))?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let thing = thing(&tx, &q.call.region, text(q.input, "thingName"))?;
    if target.local {
        tx.execute(
            "DELETE FROM aws_iot_thing_principals WHERE region=? AND thing=? AND certificate=?",
            [&q.call.region, &thing.arn, &target.id],
        )
        .map_err(Database)?;
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

fn principals(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let name = text(q.input, "thingName");
    let arn = named(q, "thing", name);
    q.auth.authorize(&arn)?;
    thing(q.db, &q.call.region, name)?;
    let items = rows(
        q.db,
        "SELECT seq,certificate,'' FROM aws_iot_thing_principals WHERE region=? AND thing=? ORDER BY seq",
        [&q.call.region, &arn],
        |id, _| words(certificates::arn(q, &id)),
    )?;
    paged(q, items, &arn, true, &BY_TOKEN, "principals")
}

fn things(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let target = certificate(q, "principal")?;
    q.auth.authorize(text(q.input, "principal"))?;
    local(q, "principal", &target)?;
    certificates::read(q.db, &q.call.region, &target.id)?;
    let items = rows(
        q.db,
        "SELECT p.seq,r.name,'' FROM aws_iot_thing_principals p JOIN aws_catalog_resources r ON r.arn=p.thing WHERE p.region=? AND p.certificate=? ORDER BY p.seq",
        [&q.call.region, &target.id],
        |name, _| words(name),
    )?;
    paged(q, items, &target.id, true, &BY_TOKEN, "things")
}
