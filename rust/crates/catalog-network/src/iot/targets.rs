//! What a security profile of Device Defender is attached to. Every row that
//! follows from a target hangs on it by foreign key, so a deleted profile,
//! group, membership or thing removes what was derived through it.
use super::{BY_TOKEN, absent, named, not_found, object, paged, principals, refuse, target, words};
use rusqlite::{Connection, params};
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, Input, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    references::Result,
    store::{Error::Database, read},
};

pub(super) const HOOKS: &[Attachment] = &[
    ("iot.AttachSecurityProfile.handle", Hook::Handle(change)),
    ("iot.DetachSecurityProfile.handle", Hook::Handle(change)),
    (
        "iot.ListTargetsForSecurityProfile.handle",
        Hook::Handle(targets),
    ),
    (
        "iot.ListSecurityProfilesForTarget.handle",
        Hook::Handle(profiles),
    ),
];

/// The documented quota of security profiles that one target can have.
const PROFILES: i64 = 5;

/// The target that the request names, and whether it is a thing group. It is
/// one of those, or all registered things. all/things also names the
/// unregistered devices of an account, of which there can be none here.
fn chosen(q: &Lookup<'_, '_, '_, '_>) -> Result<(String, bool)> {
    let arn = text(q.input, "securityProfileTargetArn");
    let (all, registered) = (
        named(q, "all", "things"),
        named(q, "all", "registered-things"),
    );
    if arn == all || arn == registered {
        return Ok((arn.into(), false));
    }
    if matches!(target(arn), Some([_, _, "thinggroup", _])) {
        return Ok((arn.into(), true));
    }
    Err(refuse(format!("securityProfileTargetArn must be the ARN of a static thing group, or {all} or {registered}; MQTT clients are not observed as devices.")).into())
}

/// Require a registry resource by its ARN.
pub(super) fn exists(db: &Connection, arn: &str) -> Result<()> {
    match read::find_arn(db, "iot", arn) {
        Ok(_) => Ok(()),
        Err(error) if absent(&error) => Err(not_found(format!("{arn} does not exist.")).into()),
        Err(error) => Err(error.into()),
    }
}

fn change(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let (target, group) = chosen(q)?;
    let profile = named(q, "securityprofile", text(q.input, "securityProfileName"));
    q.auth.authorize(&profile)?;
    if group {
        q.auth.authorize(&target)?;
    }
    let region = q.call.region.as_str();
    let tx = mutation::begin(q.call.request, q.db)?;
    exists(&tx, &profile)?;
    if group {
        super::registered(&tx, region, q.env.account, &target, "thingGroup")?;
    }
    if q.call.name == "DetachSecurityProfile" {
        tx.execute(
            "DELETE FROM aws_iot_profile_targets WHERE profile=? AND target=?",
            [&profile, &target],
        )
        .map_err(Database)?;
    } else {
        let others: i64 = tx
            .query_row(
                "SELECT count(*) FROM aws_iot_profile_targets WHERE region=? AND target=? AND profile<>?",
                [region, &target, &profile],
                |row| row.get(0),
            )
            .map_err(Database)?;
        if others >= PROFILES {
            return Err(fault(
                "limit",
                "LimitExceededException",
                format!("At most {PROFILES} security profiles can be attached to a target."),
            )
            .into());
        }
        tx.execute(
            "INSERT INTO aws_iot_profile_targets(region,profile,target,thing_group) VALUES(?,?,?,?) ON CONFLICT(profile,target) DO NOTHING",
            params![region, profile, target, group.then_some(&target)],
        )
        .map_err(Database)?;
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

fn targets(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let profile = named(q, "securityprofile", text(q.input, "securityProfileName"));
    q.auth.authorize(&profile)?;
    exists(q.db, &profile)?;
    let items = principals::rows(
        q.db,
        "SELECT seq,target,'' FROM aws_iot_profile_targets WHERE profile=? ORDER BY seq",
        [&profile],
        |arn, _| object([("arn", words(arn))]),
    )?;
    paged(
        q,
        items,
        &profile,
        true,
        &BY_TOKEN,
        "securityProfileTargets",
    )
}

/// Thing groups have no parents, so recursive changes nothing.
fn profiles(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (target, group) = chosen(q)?;
    q.auth.authorize(if group { &target } else { "*" })?;
    if group {
        exists(q.db, &target)?;
    }
    let items = principals::rows(
        q.db,
        "SELECT t.seq,r.name,r.arn FROM aws_iot_profile_targets t JOIN aws_catalog_resources r ON r.arn=t.profile WHERE t.region=? AND t.target=? ORDER BY t.seq",
        [&q.call.region, &target],
        |name, arn| {
            object([
                (
                    "securityProfileIdentifier",
                    object([("name", words(name)), ("arn", words(arn))]),
                ),
                ("target", object([("arn", words(target.as_str()))])),
            ])
        },
    )?;
    paged(
        q,
        items,
        &target,
        true,
        &BY_TOKEN,
        "securityProfileTargetMappings",
    )
}
