//! The immutable value bytes never enter metadata. Only an authorized Get
//! constructs a response containing the synthetic training value.
use super::{Error, Identity, Metadata, Policy, ResultOf, resolve, valid_name};
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_core::{Host, id::random_text};
pub(super) const CURRENT: &str = "AWSCURRENT";
pub(super) const PREVIOUS: &str = "AWSPREVIOUS";
pub(super) fn token(s: &str) -> bool {
    (32..=64).contains(&s.chars().count())
}
pub(super) fn stages(
    db: &Connection,
    region: &str,
    arn: &str,
) -> ResultOf<BTreeMap<String, Vec<String>>> {
    let mut stmt=db.prepare("SELECT version_id,stage FROM aws_secret_stages WHERE region=? AND arn=? ORDER BY version_id,stage")?;
    let mut rows = stmt.query([region, arn])?;
    let mut map = BTreeMap::<String, Vec<String>>::new();
    while let Some(row) = rows.next()? {
        map.entry(row.get(0)?).or_default().push(row.get(1)?);
    }
    Ok(map)
}
pub(super) fn metadata(
    db: &Connection,
    region: &str,
    m: &Metadata,
    field: &str,
) -> ResultOf<Value> {
    let mut out = json!({"ARN":m.identity.arn,"Name":m.identity.name,"CreatedDate":m.created as f64/1000.0,"LastChangedDate":m.changed as f64/1000.0});
    if !m.description.is_empty() {
        out["Description"] = json!(m.description)
    }
    out[field] = json!(stages(db, region, &m.identity.arn)?);
    Ok(out)
}
fn one(n: usize) -> ResultOf<()> {
    if n == 1 { Ok(()) } else { Err(Error::Internal) }
}
fn selected(db: &Connection, region: &str, arn: &str, stage: &str) -> ResultOf<Option<String>> {
    Ok(db
        .query_row(
            "SELECT version_id FROM aws_secret_stages WHERE region=? AND arn=? AND stage=?",
            [region, arn, stage],
            |r| r.get(0),
        )
        .optional()?)
}
fn current(db: &Connection, region: &str, arn: &str) -> ResultOf<String> {
    selected(db, region, arn, CURRENT)?.ok_or(Error::Internal)
}
pub(super) fn current_value(db: &Connection, region: &str, arn: &str) -> ResultOf<String> {
    let version = current(db, region, arn)?;
    let value: Vec<u8> = db.query_row(
        "SELECT value FROM aws_secret_versions WHERE region=? AND arn=? AND version_id=?",
        [region, arn, &version],
        |row| row.get(0),
    )?;
    String::from_utf8(value).map_err(|_| Error::Internal)
}
fn move_current(
    db: &Connection,
    region: &str,
    arn: &str,
    old: &str,
    new: &str,
    now: i64,
) -> ResultOf<()> {
    db.execute(
        "DELETE FROM aws_secret_stages WHERE region=? AND arn=?",
        [region, arn],
    )?;
    for (stage, version) in [(PREVIOUS, old), (CURRENT, new)] {
        one(db.execute(
            "INSERT INTO aws_secret_stages VALUES(?,?,?,?)",
            [region, arn, stage, version],
        )?)?;
    }
    one(db.execute(
        "UPDATE aws_secrets SET changed=? WHERE region=? AND arn=?",
        params![now, region, arn],
    )?)
}
fn quota(db: &Connection, size: usize) -> ResultOf<()> {
    let (n, bytes): (i64, i64) = db.query_row(
        "SELECT count(*),coalesce(sum(length(value)),0) FROM aws_secret_versions",
        [],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if n >= 10000 || bytes + size as i64 > 64 << 20 {
        return Err(Error::Limit(
            "Simulator retained secret storage limit reached.",
        ));
    }
    Ok(())
}
fn allocate(db: &Connection, region: &str, name: &str, host: &dyn Host) -> ResultOf<String> {
    for _ in 0..8 {
        let suffix = random_text(host).map_err(|_| Error::Internal)?;
        let arn = format!(
            "arn:aws:secretsmanager:{region}:000000000000:secret:{name}-{}",
            &suffix[..6]
        );
        let used: bool = db.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_secret_arns WHERE arn=?)",
            [&arn],
            |r| r.get(0),
        )?;
        if !used {
            return Ok(arn);
        }
    }
    Err(Error::Internal)
}
fn result(identity: &Identity, version: &str, labels: &[String]) -> Value {
    let mut out = json!({"ARN":identity.arn,"Name":identity.name,"VersionId":version});
    if !labels.is_empty() {
        out["VersionStages"] = json!(labels)
    }
    out
}
pub(super) struct Write<'a> {
    pub id: &'a str,
    pub description: Option<&'a str>,
    pub version: &'a str,
    pub material: &'a str,
}
impl Write<'_> {
    pub fn apply(
        self,
        db: &Connection,
        region: &str,
        authorize: &mut Policy<'_>,
        host: &dyn Host,
    ) -> ResultOf<Value> {
        let Self {
            id,
            description,
            version,
            material,
        } = self;
        if !token(version) || !(1..=65536).contains(&material.len()) {
            return Err(Error::InvalidParameter);
        }
        let create = description.is_some();
        let (identity, new) = if let Some(text) = description {
            if !valid_name(id) || text.chars().count() > 2048 {
                return Err(Error::InvalidParameter);
            }
            let existing: Option<String> = db
                .query_row(
                    "SELECT arn FROM aws_secrets WHERE region=? AND name=?",
                    [region, id],
                    |r| r.get(0),
                )
                .optional()?;
            let new = existing.is_none();
            let arn = match existing {
                Some(arn) => arn,
                None => allocate(db, region, id, host)?,
            };
            authorize("secretsmanager:CreateSecret", &arn)?;
            (
                Identity {
                    arn,
                    name: id.into(),
                },
                new,
            )
        } else {
            let identity = resolve(db, region, id)?.identity;
            authorize("secretsmanager:PutSecretValue", &identity.arn)?;
            (identity, false)
        };
        let arn = identity.arn.as_str();
        if !new {
            let prior:Option<Vec<u8>>=db.query_row("SELECT value FROM aws_secret_versions WHERE region=? AND arn=? AND version_id=?",[region,arn,version],|r|r.get(0)).optional()?;
            if let Some(prior) = prior {
                if !constant_time_eq::constant_time_eq(&prior, material.as_bytes()) {
                    return Err(Error::Exists(
                        "A version ID cannot replace an existing value.",
                    ));
                }
                let labels = if create {
                    Vec::new()
                } else {
                    stages(db, region, arn)?.remove(version).unwrap_or_default()
                };
                return Ok(result(&identity, version, &labels));
            }
            if create {
                return Err(Error::Exists(
                    "Use PutSecretValue to create another version.",
                ));
            }
            let n: i64 = db.query_row(
                "SELECT count(*) FROM aws_secret_versions WHERE region=? AND arn=?",
                [region, arn],
                |r| r.get(0),
            )?;
            if n >= 100 {
                return Err(Error::Limit("Simulator per-secret version limit reached."));
            }
        } else {
            if db.query_row("SELECT count(*) FROM aws_secrets", [], |r| {
                r.get::<_, i64>(0)
            })? >= 100
            {
                return Err(Error::Limit("Simulator secret limit reached."));
            }
            if db.query_row("SELECT count(*) FROM aws_secret_arns", [], |r| {
                r.get::<_, i64>(0)
            })? >= 10000
            {
                return Err(Error::Limit(
                    "Simulator lifetime ARN reservation limit reached.",
                ));
            }
        }
        quota(db, material.len())?;
        let now = host.unix_millis();
        if let Some(text) = description {
            one(db.execute(
                "INSERT INTO aws_secret_arns VALUES(?,?,?,?)",
                params![arn, region, id, now],
            )?)?;
            one(db.execute(
                "INSERT INTO aws_secrets VALUES(?,?,?,?,?,?)",
                params![region, arn, id, text, now, now],
            )?)?;
        }
        one(db.execute(
            "INSERT INTO aws_secret_versions VALUES(?,?,?,?,?)",
            params![region, arn, version, material.as_bytes(), now],
        )?)?;
        if create {
            one(db.execute(
                "INSERT INTO aws_secret_stages VALUES(?,?,?,?)",
                [region, arn, CURRENT, version],
            )?)?;
            Ok(result(&identity, version, &[]))
        } else {
            move_current(db, region, arn, &current(db, region, arn)?, version, now)?;
            Ok(result(&identity, version, &[CURRENT.into()]))
        }
    }
}

pub(super) fn promote(
    db: &Connection,
    region: &str,
    identity: Identity,
    target: &str,
    remove: Option<&str>,
    host: &dyn Host,
) -> ResultOf<Value> {
    let arn = &identity.arn;
    let old = current(db, region, arn)?;
    if remove.is_some_and(|id| id != old) {
        return Err(Error::InvalidRequest(
            "RemoveFromVersionId does not own AWSCURRENT.",
        ));
    }
    if target != old {
        if remove.is_none() {
            return Err(Error::InvalidRequest(
                "Moving AWSCURRENT requires its current owner.",
            ));
        }
        let found:bool=db.query_row("SELECT EXISTS(SELECT 1 FROM aws_secret_versions WHERE region=? AND arn=? AND version_id=?)",[region,arn,target],|r|r.get(0))?;
        if !found {
            return Err(Error::ResourceNotFound);
        }
        move_current(db, region, arn, &old, target, host.unix_millis())?;
    }
    Ok(json!(identity))
}
pub(super) fn get(
    db: &Connection,
    region: &str,
    identity: Identity,
    id: Option<&str>,
    stage: Option<&str>,
) -> ResultOf<Value> {
    let arn = &identity.arn;
    let version = match (id, stage) {
        (Some(id), None) => id.to_owned(),
        (_, label) => {
            let v = selected(db, region, arn, label.unwrap_or(CURRENT))?
                .ok_or(Error::ResourceNotFound)?;
            if id.is_some_and(|s| s != v) {
                return Err(Error::InvalidRequest(
                    "VersionId and VersionStage do not select the same version.",
                ));
            }
            v
        }
    };
    let (bytes,created):(Vec<u8>,i64)=db.query_row("SELECT value,created FROM aws_secret_versions WHERE region=? AND arn=? AND version_id=?",[region,arn,&version],|row|Ok((row.get(0)?,row.get(1)?))).optional()?.ok_or(Error::ResourceNotFound)?;
    let labels = stages(db, region, arn)?
        .remove(&version)
        .unwrap_or_default();
    let mut output = result(&identity, &version, &labels);
    output["CreatedDate"] = json!(created as f64 / 1000.0);
    output["SecretString"] = json!(String::from_utf8(bytes).map_err(|_| Error::Internal)?);
    Ok(output)
}
