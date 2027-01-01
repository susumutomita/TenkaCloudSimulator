//! Write the files of a report into the local S3, in the transaction of its
//! definition. A file that this service wrote is known by its version, so an
//! object that somebody else put under the same key is never replaced.
use super::{
    invalid,
    report::{Artifact, Plan, Usage},
};
use crate::{budgets, ce};
use rusqlite::{OptionalExtension, Transaction};
use std::cell::RefCell;
use tenka_sim_aws_catalog::{
    attach::{self, Alone},
    authorize::internal,
    lookup::Lookup,
    references::Result,
    store::Error,
};

/// The longest key of an S3 object.
const KEY_BYTES: usize = 1024;

pub(super) fn deliver(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    definition: i64,
    plan: &Plan<'_>,
) -> Result<()> {
    tx.execute_batch(include_str!(
        "../../../../generated/schema/source-aws_cur_artifacts.sql"
    ))
    .map_err(Error::from)?;
    let region: Option<String> = tx
        .query_row(
            "SELECT region FROM buckets WHERE name=?",
            [plan.bucket],
            |row| row.get(0),
        )
        .optional()
        .map_err(Error::from)?;
    if region.as_deref() != Some(plan.region) {
        return Err(attach::refuse(
            "ValidationException",
            "The named S3 destination does not exist in its configured region.",
        )
        .into());
    }
    let usage = usage(q, tx, plan)?;
    let artifacts = plan
        .artifacts(q.env.account, &usage)
        .map_err(|_| internal())?;
    for artifact in &artifacts {
        if artifact.key.len() > KEY_BYTES {
            return Err(attach::refuse(
                "ValidationException",
                "The resulting S3 report key is too long.",
            )
            .into());
        }
        q.auth.action(
            "s3:PutObject",
            &format!("arn:aws:s3:::{}/{}", plan.bucket, artifact.key),
        )?;
    }
    for artifact in &artifacts {
        write(q, tx, definition, plan, artifact)?;
    }
    observe(q, tx, plan)
}

/// The current bytes of every other bucket, without the reports themselves.
fn usage(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    plan: &Plan<'_>,
) -> Result<Vec<Usage>> {
    let mut usage: Vec<Usage> = Vec::new();
    let measured = budgets::measure_beside(tx, plan.bucket).map_err(|_| internal())?;
    for (bucket, region, bytes) in measured {
        q.auth
            .action("s3:ListBucket", &format!("arn:aws:s3:::{bucket}"))?;
        match usage.last_mut() {
            Some(last) if !plan.resources && last.region == region => last.bytes += bytes,
            _ => usage.push(Usage {
                bucket,
                region,
                bytes,
            }),
        }
    }
    Ok(usage)
}

fn write(
    q: &Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    definition: i64,
    plan: &Plan<'_>,
    artifact: &Artifact,
) -> Result<()> {
    let place = (plan.bucket, &artifact.key);
    let latest = tx
        .query_row(
            "SELECT marker,content_type,data,EXISTS(SELECT 1 FROM aws_cur_artifacts a
               WHERE a.bucket=v.bucket AND a.key=v.key AND a.definition_seq=?3 AND a.version_seq=v.seq)
             FROM aws_s3_versions v WHERE bucket=?1 AND key=?2 ORDER BY seq DESC LIMIT 1",
            (place.0, place.1, definition),
            |row| {
                let same = row.get_ref(1)?.as_bytes()? == artifact.content_type.as_bytes()
                    && row.get_ref(2)?.as_bytes()? == artifact.data;
                Ok((row.get::<_, bool>(0)?, same, row.get::<_, bool>(3)?))
            },
        )
        .optional()
        .map_err(Error::from)?;
    // An object of an earlier version of this program has no stored versions.
    let current: bool = tx
        .query_row(
            "SELECT EXISTS(SELECT 1 FROM objects WHERE bucket=? AND key=?)",
            place,
            |row| row.get(0),
        )
        .map_err(Error::from)?;
    match latest {
        Some((false, true, true)) => return Ok(()),
        Some((false, false, true)) => {}
        None if !current => {}
        _ => {
            return Err(attach::refuse(
                "ValidationException",
                "A report output key is already owned by another S3 object or marker.",
            )
            .into());
        }
    }
    q.rds
        .platform
        .unwrap_or(&Alone)
        .store(
            tx,
            plan.region,
            plan.bucket,
            &artifact.key,
            artifact.content_type,
            &artifact.data,
        )
        .map_err(|_| internal())?;
    let owned = tx
        .execute(
            "INSERT INTO aws_cur_artifacts(bucket,key,definition_seq,version_seq)
             SELECT ?1,?2,?3,max(seq) FROM aws_s3_versions WHERE bucket=?1 AND key=?2 HAVING count(*)>0",
            (place.0, place.1, definition),
        )
        .map_err(Error::from)?;
    if owned != 1 {
        return Err(internal().into());
    }
    Ok(())
}

/// Record what Cost Explorer reports, when the operator gave S3 bytes a price.
fn observe(q: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, plan: &Plan<'_>) -> Result<()> {
    let price = attach::operator(q).byte_day_price;
    if price == 0 {
        return Ok(());
    }
    let denied = RefCell::new(None);
    let recorded = {
        let auth = RefCell::new(&mut *q.auth);
        ce::record(tx, plan.at.unix_timestamp(), price, &|action, resource| {
            let refusal = auth.borrow_mut().action(action, resource).err();
            let allowed = refusal.is_none();
            denied.replace(refusal);
            allowed
        })
    };
    recorded.map_err(|error| match error {
        ce::Unrecorded::Refused(message) => invalid(message).into(),
        ce::Unrecorded::Fault(_) => denied.into_inner().unwrap_or_else(internal).into(),
    })
}
