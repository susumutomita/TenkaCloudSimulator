//! The stored rings, keys and versions. Times are microseconds. The spec of a
//! key is its message without the members that columns hold.
use super::*;
use crate::front::{Fault, exhausted, missing};
use rusqlite::{OptionalExtension, ToSql};

/// The versions with material, of all keys and of one.
const MAX_LIVE: i64 = 2000;
const MAX_KEY_LIVE: i64 = 100;
/// The numbers behind the newest version of a key in which its destroyed
/// versions stay listed.
const KEPT_NUMBERS: i64 = 1000;

const COLLECTIONS: [&str; 4] = [
    "/locations/",
    "/keyRings/",
    "/cryptoKeys/",
    "/cryptoKeyVersions/",
];

/// The name of the resource with these IDs in the path.
pub(super) fn name(ids: &[String]) -> String {
    let parts = COLLECTIONS.iter().zip(ids);
    let path: String = parts.map(|(c, id)| format!("{c}{id}")).collect();
    full(path.trim_start_matches('/'))
}

pub(super) struct Key {
    pub seq: i64,
    pub id: String,
    pub spec: Map<String, Value>,
    pub created: i64,
    /// The number of the primary version, 0 without one.
    pub primary: i64,
    pub last: i64,
}

impl Key {
    pub fn purpose(&self) -> &str {
        text(&self.spec, "purpose")
    }
    pub fn algorithm(&self) -> String {
        let template = self.spec.get("versionTemplate").and_then(Value::as_object);
        template.map_or("", |t| text(t, "algorithm")).to_owned()
    }
    /// Writes what can change of a key.
    pub fn save(&self, tx: &Transaction<'_>) -> Result<()> {
        let next = moment::parse(text(&self.spec, "nextRotationTime")).map(micros);
        tx.execute(
            "UPDATE gcp_kms_keys SET spec=?, next_rotation=?, primary_number=? WHERE seq=?",
            params![
                serde_json::to_string(&self.spec)?,
                next,
                self.primary,
                self.seq
            ],
        )?;
        Ok(())
    }
}

#[derive(Clone, PartialEq)]
pub(super) struct Version {
    pub seq: i64,
    pub number: i64,
    pub algorithm: String,
    pub state: String,
    pub created: i64,
    pub destroy_at: Option<i64>,
    pub destroyed: Option<i64>,
}

/// Erases the material of the versions whose time has come, and rotates the
/// keys whose time has come.
pub(super) fn settle(m: &Material<'_>, host: &dyn Host) -> Result<()> {
    let (tx, now) = (m.transaction(), host.unix_nanos());
    let due = [micros(now)];
    tx.execute(
        "DELETE FROM gcp_kms_material WHERE version IN (SELECT seq FROM gcp_kms_versions WHERE state='DESTROY_SCHEDULED' AND destroy_at<=?)",
        due,
    )?;
    tx.execute(
        "UPDATE gcp_kms_versions SET state='DESTROYED', destroyed=?1 WHERE state='DESTROY_SCHEDULED' AND destroy_at<=?1",
        due,
    )?;
    for mut key in read_keys(tx, "WHERE k.next_rotation<=? ORDER BY k.seq", &[&due[0]])? {
        rotate(m, host, &mut key, now)?;
    }
    Ok(())
}

/// Makes one new primary version, also when several times have passed while
/// nobody called. A key without room keeps its primary version.
fn rotate(m: &Material<'_>, host: &dyn Host, key: &mut Key, now: i128) -> Result<()> {
    let algorithm = key.algorithm();
    let secret = crypto::generate(&algorithm, host)?;
    let next = key.spec.remove("nextRotationTime");
    let next = next
        .as_ref()
        .and_then(Value::as_str)
        .and_then(moment::parse);
    if let (Some(next), Ok(period)) = (next, message::nanos(text(&key.spec, "rotationPeriod"))) {
        let period = i128::from(period.max(1));
        let next = next + ((now - next) / period + 1) * period;
        key.spec
            .insert("nextRotationTime".into(), moment::stamp(next).into());
    }
    match add_version(m, key, &algorithm, "ENABLED", &secret, now) {
        Ok(version) => key.primary = version.number,
        Err(Fault::Refused(_)) => {}
        Err(failure) => return Err(failure),
    }
    key.save(m.transaction())
}

pub(super) fn ring(tx: &Transaction<'_>, ids: &[String]) -> Result<(i64, i64)> {
    tx.query_row(
        "SELECT seq, created FROM gcp_kms_rings WHERE project=? AND location=? AND id=?",
        params![PROJECT, ids[0], ids[1]],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )
    .optional()?
    .ok_or_else(|| missing(format!("KeyRing {} not found.", name(&ids[..2]))))
}

pub(super) fn read_keys(
    tx: &Transaction<'_>,
    rest: &str,
    values: &[&dyn ToSql],
) -> Result<Vec<Key>> {
    tx.prepare(&format!(
        "SELECT k.seq, k.id, k.spec, k.created, k.primary_number, k.last_number FROM gcp_kms_keys k {rest}"
    ))?
    .query_and_then(values, |r| {
        Ok(Key {
            seq: r.get(0)?,
            id: r.get(1)?,
            spec: serde_json::from_str(&r.get::<_, String>(2)?)?,
            created: r.get(3)?,
            primary: r.get(4)?,
            last: r.get(5)?,
        })
    })?
    .collect()
}

pub(super) fn key(tx: &Transaction<'_>, ids: &[String]) -> Result<Key> {
    let found = "JOIN gcp_kms_rings r ON r.seq=k.ring WHERE r.project=? AND r.location=? AND r.id=? AND k.id=?";
    read_keys(tx, found, &[&PROJECT, &ids[0], &ids[1], &ids[2]])?
        .pop()
        .ok_or_else(|| missing(format!("CryptoKey {} not found.", name(&ids[..3]))))
}

pub(super) fn read_versions(
    tx: &Transaction<'_>,
    key: i64,
    number: Option<i64>,
) -> Result<Vec<Version>> {
    Ok(tx
        .prepare("SELECT seq, number, algorithm, state, created, destroy_at, destroyed FROM gcp_kms_versions WHERE key=?1 AND (?2 IS NULL OR number=?2) ORDER BY number")?
        .query_map(params![key, number], |r| {
            Ok(Version {
                seq: r.get(0)?,
                number: r.get(1)?,
                algorithm: r.get(2)?,
                state: r.get(3)?,
                created: r.get(4)?,
                destroy_at: r.get(5)?,
                destroyed: r.get(6)?,
            })
        })?
        .collect::<rusqlite::Result<_>>()?)
}

/// The version of a key, None when the key does not have it.
pub(super) fn find_version(
    tx: &Transaction<'_>,
    ids: &[String],
    number: &str,
) -> Result<(Key, Option<Version>)> {
    let key = key(tx, ids)?;
    let number = number.parse().map_err(|_| "the number of a version")?;
    let found = read_versions(tx, key.seq, Some(number))?.pop();
    Ok((key, found))
}

pub(super) fn version(
    tx: &Transaction<'_>,
    ids: &[String],
    number: &str,
) -> Result<(Key, Version)> {
    let (key, found) = find_version(tx, ids, number)?;
    let found = found.ok_or_else(|| no_version(ids, number))?;
    Ok((key, found))
}

pub(super) fn version_name(ids: &[String], number: &str) -> String {
    format!("{}/cryptoKeyVersions/{number}", name(&ids[..3]))
}
pub(super) fn no_version(ids: &[String], number: &str) -> Fault {
    let name = version_name(ids, number);
    missing(format!("CryptoKeyVersion {name} not found."))
}

/// Refuses a new version when the versions with material are at their bound.
pub(super) fn room(tx: &Transaction<'_>, key: i64) -> Result<()> {
    let (all, own): (i64, i64) = tx.query_row(
        "SELECT count(*), coalesce(sum(v.key=?), 0) FROM gcp_kms_material m JOIN gcp_kms_versions v ON v.seq=m.version",
        [key],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if all >= MAX_LIVE || own >= MAX_KEY_LIVE {
        return Err(exhausted(format!(
            "The simulator stores at most {MAX_LIVE} versions with key material, and {MAX_KEY_LIVE} of one key. Destroy one first."
        )));
    }
    Ok(())
}

/// Stores the next version of a key with its material.
pub(super) fn add_version(
    m: &Material<'_>,
    key: &mut Key,
    algorithm: &str,
    state: &str,
    secret: &[u8],
    now: i128,
) -> Result<Version> {
    let tx = m.transaction();
    room(tx, key.seq)?;
    key.last += 1;
    let mut version = Version {
        seq: 0,
        number: key.last,
        algorithm: algorithm.into(),
        state: state.into(),
        created: micros(now),
        destroy_at: None,
        destroyed: None,
    };
    version.seq = tx.query_row(
        "INSERT INTO gcp_kms_versions(key, number, algorithm, state, created) VALUES(?,?,?,?,?) RETURNING seq",
        params![key.seq, version.number, algorithm, state, version.created],
        |r| r.get(0),
    )?;
    m.put(Table::Kms, version.seq, secret)?;
    tx.execute(
        "UPDATE gcp_kms_keys SET last_number=? WHERE seq=?",
        [key.last, key.seq],
    )?;
    // The API keeps every version. Here the oldest destroyed ones go, so that
    // a key that rotates for years does not fill the file.
    tx.execute(
        "DELETE FROM gcp_kms_versions WHERE key=? AND state='DESTROYED' AND number<=? AND number<>?",
        [key.seq, key.last - KEPT_NUMBERS, key.primary],
    )?;
    Ok(version)
}
