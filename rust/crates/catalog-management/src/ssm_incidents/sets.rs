//! The replication set of the account, whose Regions are only recorded.
use super::{GLOBAL, MODEL, SET, array, commit, document, insert, invalid, object, row, string};
use crate::{
    paged::{paged, shown},
    seal::Seal,
};
use rusqlite::{Connection, params};
use tenka_sim_aws_catalog::{
    attach::{self, Input, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{Row, read, write},
    value::{Failure, stamp},
};
use tenka_sim_rules::aws::REGIONS;
use time::{Duration, OffsetDateTime, format_description::well_known::Rfc3339};

const REGION_LIMIT: usize = 3;

pub(super) fn current(db: &Connection) -> Result<Option<Row>> {
    Ok(read::list(db, MODEL, GLOBAL, SET, "")?.into_iter().next())
}

fn known(region: &str) -> std::result::Result<(), Failure> {
    if REGIONS.contains(&region) {
        return Ok(());
    }
    Err(invalid(format!(
        "{region} is not a Region of the simulator."
    )))
}

fn active(spec: Option<&Fields>, now: &str) -> Raw {
    let mut info = document([
        ("status", string("ACTIVE")),
        ("statusUpdateDateTime", string(now)),
    ]);
    let key = spec.map_or("", |spec| text(spec, "sseKmsKeyId"));
    if !key.is_empty() {
        info.insert("sseKmsKeyId".into(), string(key));
    }
    Raw::Object(info)
}

pub(super) fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let id = attach::issue(q, "uuid")?;
    let new = format!(
        "arn:aws:ssm-incidents::{}:replication-set/{id}",
        q.env.account
    );
    let token = Seal::of(input, "clientToken")?;
    let tags = attach::requested_tags(q, "tags");
    // The tags are for the new set, or for the existing one that a repeated
    // request gets. A token used with other details is refused below.
    let tagged = if tags.is_empty() {
        None
    } else {
        let same = token.replay(current(q.db)?.into_iter().collect());
        let arn = same
            .ok()
            .flatten()
            .map_or_else(|| new.clone(), |set| set.arn);
        q.auth.action("ssm-incidents:TagResource", &arn)?;
        Some(arn)
    };
    let none = Fields::new();
    let regions = object(q.input, "regions").unwrap_or(&none);
    regions.keys().try_for_each(|region| known(region))?;
    let now = stamp::format(q.env.now);
    let arn = commit(q, |q, tx| {
        let existing = current(tx)?;
        let first = existing.is_none();
        let same = token.replay(existing.into_iter().collect())?;
        if !first && same.is_none() {
            let message = "An account has at most one replication set.";
            return Err(fault("limit", "", message).into());
        }
        let arn = same.map_or(new, |set| set.arn);
        if tagged.is_some_and(|tagged| tagged != arn) {
            return Err(fault(
                "conflict",
                "",
                "The replication set changed while the request was authorized; retry the request.",
            )
            .into());
        }
        if !first {
            return Ok(arn);
        }
        let regions = regions.iter().map(|(name, spec)| {
            let spec = match spec {
                Raw::Object(spec) => Some(spec),
                _ => None,
            };
            (name.clone(), active(spec, &now))
        });
        let mut set = document([
            ("arn", string(&arn)),
            ("status", string("ACTIVE")),
            ("deletionProtected", Raw::Bool(false)),
            ("createdBy", string(q.call.principal)),
            ("createdTime", string(&now)),
            ("lastModifiedBy", string(q.call.principal)),
            ("lastModifiedTime", string(&now)),
            ("regionMap", Raw::Object(regions.collect())),
        ]);
        token.mark(&mut set);
        insert(
            tx,
            Row {
                kind: SET.into(),
                id,
                arn: arn.clone(),
                document: set,
                tags,
                ..Row::default()
            },
        )?;
        write::within_budget(tx)?;
        Ok(arn)
    })?;
    Ok(document([("arn", string(arn))]))
}

pub(super) fn get(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, "arn");
    q.auth.authorize(arn)?;
    let set = row(q.db, SET, arn)?;
    Ok(document([(
        "replicationSet",
        shown(q, "ReplicationSet", set.document),
    )]))
}

pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let sets = read::list(q.db, MODEL, GLOBAL, SET, "")?;
    let arns = sets.into_iter().map(|set| Raw::String(set.arn)).collect();
    paged(q, input, arns, "replicationSetArns")
}

/// Change the set of an ARN, and who changed it when.
fn change(
    q: &mut Lookup<'_, '_, '_, '_>,
    apply: impl FnOnce(&mut Fields) -> std::result::Result<(), Failure>,
) -> Result<Fields> {
    let arn = text(q.input, "arn");
    commit(q, |q, tx| {
        let mut set = row(tx, SET, arn)?;
        apply(&mut set.document)?;
        set.document.extend(document([
            ("lastModifiedBy", string(q.call.principal)),
            ("lastModifiedTime", string(stamp::format(q.env.now))),
        ]));
        Ok(write::update_row(tx, &set)?)
    })?;
    Ok(Fields::new())
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize(text(q.input, "arn"))?;
    let none = Fields::new();
    let action = match array(q.input, "actions").first() {
        Some(Raw::Object(action)) => action,
        _ => &none,
    };
    let add = object(action, "addRegionAction");
    let name = object(action, "deleteRegionAction")
        .or(add)
        .map_or("", |action| text(action, "regionName"));
    known(name)?;
    let now = q.env.now;
    change(q, |set| {
        let mut regions = match set.remove("regionMap") {
            Some(Raw::Object(regions)) => regions,
            _ => Fields::new(),
        };
        match add {
            Some(spec) => join(&mut regions, name, spec, now)?,
            None => leave(&mut regions, name, now)?,
        }
        set.insert("regionMap".into(), Raw::Object(regions));
        Ok(())
    })
}

fn join(
    regions: &mut Fields,
    name: &str,
    spec: &Fields,
    now: OffsetDateTime,
) -> std::result::Result<(), Failure> {
    if regions.contains_key(name) {
        return Err(invalid(format!(
            "The replication set already contains {name}."
        )));
    }
    if regions.len() >= REGION_LIMIT {
        return Err(fault(
            "limit",
            "",
            "A replication set holds at most 3 Regions.",
        ));
    }
    regions.insert(name.into(), active(Some(spec), &stamp::format(now)));
    Ok(())
}

/// AWS keeps a Region for 24 hours after it was added. A time that cannot be
/// read must refuse the deletion, not allow it.
fn leave(
    regions: &mut Fields,
    name: &str,
    now: OffsetDateTime,
) -> std::result::Result<(), Failure> {
    let Some(info) = regions.get(name) else {
        return Err(invalid(format!(
            "The replication set does not contain {name}."
        )));
    };
    let added = match info {
        Raw::Object(info) => {
            OffsetDateTime::parse(text(info, "statusUpdateDateTime"), &Rfc3339).ok()
        }
        _ => None,
    };
    let Some(added) = added else {
        return Err(fault(
            "internal",
            "",
            format!(
                "The stored replication set cannot be read: the time {name} was added is missing or invalid."
            ),
        ));
    };
    if now - added < Duration::HOUR * 24 {
        return Err(fault(
            "conflict",
            "",
            "A Region can be deleted from a replication set only 24 hours after it was added.",
        ));
    }
    if regions.len() == 1 {
        return Err(invalid(
            "The final Region cannot be removed with UpdateReplicationSet; delete the replication set.",
        ));
    }
    regions.remove(name);
    Ok(())
}

pub(super) fn protect(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize(text(q.input, "arn"))?;
    let protected = q.input.get("deletionProtected").cloned();
    change(q, |set| {
        set.insert("deletionProtected".into(), protected.unwrap_or(Raw::Null));
        Ok(())
    })
}

/// All data of Incident Manager goes with the set, as AWS documents it: the
/// rows of the service and of its contacts, and the client tokens that name
/// them.
pub(super) fn delete(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, "arn");
    q.auth.authorize(arn)?;
    commit(q, |_, tx| {
        let set = row(tx, SET, arn)?;
        if set.document.get("deletionProtected") == Some(&Raw::Bool(true)) {
            return Err(fault(
                "conflict",
                "",
                "Deletion protection is enabled; turn it off with UpdateDeletionProtection first.",
            )
            .into());
        }
        for table in ["aws_catalog_resources", "aws_catalog_idempotency"] {
            tx.execute(
                &format!("DELETE FROM {table} WHERE service IN (?,?)"),
                params![MODEL, crate::ssm_contacts::MODEL],
            )?;
        }
        Ok(())
    })?;
    Ok(Fields::new())
}
