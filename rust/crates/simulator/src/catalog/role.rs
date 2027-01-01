//! S3 objects that a role lets another service read. The access is that of
//! the role, not that of the caller.
use super::{catalog::attach::RoleRead, internal};
use crate::policy::{Decision, Policy};
use rusqlite::{OptionalExtension, Transaction};
use tenka_sim_aws::roles;
use tenka_sim_aws_catalog::{handover::quote, raw::Fault, value::Failure};
use tenka_sim_rules::roles::{PREFIX, role_name};

fn deny<T>(message: String) -> Result<T, Failure> {
    Err(Fault::invalid(message).into())
}

pub fn objects(
    tx: &Transaction<'_>,
    read: &RoleRead<'_>,
) -> Result<Vec<(String, Vec<u8>)>, Failure> {
    let broken = |_| internal();
    let RoleRead {
        service,
        noun,
        region,
        bucket,
        key,
        ..
    } = *read;
    let Some(name) = read
        .role
        .strip_prefix(PREFIX)
        .filter(|name| role_name(name))
    else {
        return deny(format!(
            "The {noun} {} is not a role of this simulator account.",
            quote(read.role)
        ));
    };
    match roles::get(tx, name) {
        Ok(_) => {}
        Err(error) if error.code == "NoSuchEntity" => {
            return deny(format!("The {noun} {name} does not exist."));
        }
        Err(_) => return Err(internal()),
    }
    if roles::trusted_by(tx, read.role, service)
        .map_err(|_| internal())?
        .is_none()
    {
        return deny(format!("The {noun} {name} does not trust {service}."));
    }
    let home: Option<String> = tx
        .query_row("SELECT region FROM buckets WHERE name=?", [bucket], |row| {
            row.get(0)
        })
        .optional()
        .map_err(broken)?;
    if home.is_none_or(|home| home != region) {
        return deny(format!("Bucket {bucket} does not exist in {region}."));
    }
    let policy: Option<String> = tx
        .query_row(
            "SELECT document FROM identity_policies WHERE name=?",
            [name],
            |row| row.get(0),
        )
        .optional()
        .map_err(broken)?;
    let Some(policy) = policy else {
        return deny(format!(
            "The {noun} {name} has no policy that allows S3 access."
        ));
    };
    let Ok(policy) = Policy::parse_role(policy.as_bytes()) else {
        return deny(format!("The policy of {noun} {name} cannot be evaluated."));
    };
    let allows =
        |action: &str, resource: &str| policy.evaluate(action, resource) == Decision::Allowed;
    for &(action, resource) in read.needs {
        if !allows(action, resource) {
            return deny(format!(
                "Access denied: role {name} may not call {action} on {resource}."
            ));
        }
    }
    if !read.exact && !allows("s3:ListBucket", &format!("arn:aws:s3:::{bucket}")) {
        return deny(format!(
            "Access denied: role {name} may not list bucket {bucket}."
        ));
    }
    let found = tx
        .prepare(if read.exact {
            "SELECT key, length(data) FROM objects WHERE bucket=?2 AND key=?1 ORDER BY key"
        } else {
            "SELECT key, length(data) FROM objects WHERE bucket=?2 AND substr(key, 1, length(?1))=?1 ORDER BY key"
        })
        .and_then(|mut query| {
            query
                .query_map([key, bucket], |row| {
                    let size = usize::try_from(row.get::<_, i64>(1)?).unwrap_or(usize::MAX);
                    Ok((row.get::<_, String>(0)?, size))
                })?
                .collect::<rusqlite::Result<Vec<_>>>()
        })
        .map_err(broken)?;
    let found = found
        .into_iter()
        .filter(|(key, size)| {
            !(*size == 0 && key.ends_with('/'))
                && read.select.is_none_or(|select| select(key, *size))
        })
        .collect::<Vec<_>>();
    if found.is_empty() && read.select.is_none() {
        return deny(format!(
            "No object of bucket {bucket} has a key that starts with {}.",
            quote(key)
        ));
    }
    if found.len() > read.objects {
        return deny(format!(
            "More than {} objects start with s3://{bucket}/{key}.",
            read.objects
        ));
    }
    if found
        .iter()
        .fold(0, |sum: usize, (_, size)| sum.saturating_add(*size))
        > read.bytes
    {
        return deny(format!(
            "The objects under s3://{bucket}/{key} hold more than {} bytes.",
            read.bytes
        ));
    }
    let limit = i64::try_from(read.bytes).unwrap_or(i64::MAX);
    found
        .into_iter()
        .map(|(key, _)| {
            let resource = format!("arn:aws:s3:::{bucket}/{key}");
            if !allows("s3:GetObject", &resource) {
                return deny(format!(
                    "Access denied: role {name} may not read {resource}."
                ));
            }
            let data = crate::store::read_object_snapshot(tx, region, bucket, &key, limit)
                .map_err(broken)?;
            Ok((key, data))
        })
        .collect()
}
