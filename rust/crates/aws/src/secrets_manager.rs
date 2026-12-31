//! Metadata operations on the existing Go Secrets Manager schema.
use rusqlite::{Connection, OptionalExtension, params};
use tenka_sim_rules::aws::REGIONS;

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    InvalidParameter,
    ResourceNotFound,
    AccessDenied,
    Internal,
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::Internal
    }
}

#[derive(Debug, PartialEq, Eq, serde::Serialize)]
pub struct Identity {
    #[serde(rename = "ARN")]
    pub arn: String,
    #[serde(rename = "Name")]
    pub name: String,
}

fn valid_name(name: &str) -> bool {
    (1..=512).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"/_+=.@-".contains(&b))
}

fn physical_name<'a>(region: &str, arn: &'a str) -> Option<&'a str> {
    let prefix = format!("arn:aws:secretsmanager:{region}:000000000000:secret:");
    let (name, suffix) = arn.strip_prefix(&prefix)?.rsplit_once('-')?;
    (valid_name(name) && suffix.len() == 6 && suffix.bytes().all(|b| b.is_ascii_alphanumeric()))
        .then_some(name)
}

struct Metadata {
    identity: Identity,
    description: String,
    created: i64,
    changed: i64,
}

fn resolve(db: &Connection, region: &str, id: &str) -> Result<Metadata, Error> {
    let sql = if valid_name(id) {
        "SELECT arn,name,description,created,changed FROM aws_secrets WHERE region=? AND name=?"
    } else if physical_name(region, id).is_some() {
        "SELECT arn,name,description,created,changed FROM aws_secrets WHERE region=? AND arn=?"
    } else {
        return Err(Error::InvalidParameter);
    };
    let meta = db
        .query_row(sql, [region, id], |row| {
            Ok(Metadata {
                identity: Identity {
                    arn: row.get(0)?,
                    name: row.get(1)?,
                },
                description: row.get(2)?,
                created: row.get(3)?,
                changed: row.get(4)?,
            })
        })
        .optional()?
        .ok_or(Error::ResourceNotFound)?;
    if physical_name(region, &meta.identity.arn) != Some(meta.identity.name.as_str()) {
        return Err(Error::Internal);
    }
    Ok(meta)
}

/// ClientRequestToken is checked but never reserved for a metadata-only update.
/// The caller supplies the captured IAM decision function and Host clock.
pub fn update_description(
    db: &mut Connection,
    region: &str,
    id: &str,
    description: &str,
    token: Option<&str>,
    authorize: impl FnOnce(&str, &str) -> Result<(), Error>,
    unix_millis: impl FnOnce() -> i64,
) -> Result<Identity, Error> {
    if !REGIONS.contains(&region)
        || description.chars().count() > 2048
        || token.is_some_and(|t| !(32..=64).contains(&t.chars().count()))
    {
        return Err(Error::InvalidParameter);
    }
    let tx = db.transaction()?;
    let before = resolve(&tx, region, id)?;
    let arn = &before.identity.arn;
    authorize("secretsmanager:UpdateSecret", arn)?;
    let now = unix_millis();
    if tx.execute(
        "UPDATE aws_secrets SET description=?,changed=? WHERE region=? AND arn=?",
        params![description, now, region, arn],
    )? != 1
    {
        return Err(Error::Internal);
    }
    let saved = resolve(&tx, region, arn).map_err(|_| Error::Internal)?;
    if saved.identity != before.identity
        || saved.description != description
        || saved.created != before.created
        || saved.changed != now
    {
        return Err(Error::Internal);
    }
    tx.commit()?;
    Ok(before.identity)
}

#[derive(Debug, serde::Serialize)]
pub struct Deletion {
    #[serde(flatten)]
    pub identity: Identity,
    #[serde(rename = "DeletionDate")]
    pub deletion_date: f64,
}

/// Delete by physical ARN only. The reservation survives deletion, so retrying
/// an old request cannot target a later secret with the same display name.
pub fn delete_secret(
    db: &mut Connection,
    region: &str,
    arn: &str,
    force_without_recovery: bool,
    authorize: impl FnOnce(&str, &str) -> Result<(), Error>,
    unix_millis: impl FnOnce() -> i64,
) -> Result<Deletion, Error> {
    if !force_without_recovery || !REGIONS.contains(&region) {
        return Err(Error::InvalidParameter);
    }
    let name = physical_name(region, arn).ok_or(Error::InvalidParameter)?;
    let tx = db.transaction()?;
    let expected = match resolve(&tx, region, arn) {
        Ok(_) => 1,
        Err(Error::ResourceNotFound) => 0,
        Err(err) => return Err(err),
    };
    authorize("secretsmanager:DeleteSecret", arn)?;
    if tx.execute(
        "DELETE FROM aws_secrets WHERE region=? AND arn=?",
        [region, arn],
    )? != expected
    {
        return Err(Error::Internal);
    }
    tx.commit()?;
    Ok(Deletion {
        identity: Identity {
            arn: arn.to_owned(),
            name: name.to_owned(),
        },
        deletion_date: unix_millis() as f64 / 1000.0,
    })
}
