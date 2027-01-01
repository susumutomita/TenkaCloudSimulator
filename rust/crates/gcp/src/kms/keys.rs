//! Key rings, keys and their versions.
use super::store::{self, Key, Version, name};
use super::*;
use crate::front::{self, exhausted, exists, precondition, wrong};
use crate::message::{Fields, Kind};

const MAX_RINGS: i64 = 100;
const MAX_KEYS: i64 = 1000;
const HOUR: i64 = 3600 * 1_000_000_000;
const ROTATION: std::ops::RangeInclusive<i64> = 24 * HOUR..=876_000 * HOUR;
const DESTROY_DELAY: std::ops::RangeInclusive<i64> = 24 * HOUR..=120 * 24 * HOUR;
const USUAL_DESTROY_DELAY: &str = "2592000s";
const SOFTWARE_KEYS: &str = "The simulator has only keys that it makes itself, in software.";

const PROTECTION: Kind = Kind::Named(
    &[(SOFTWARE, 1)],
    "The simulator has keys of the protection level SOFTWARE only: it has no hardware and reaches no external key manager.",
);
pub(super) const SOFTWARE: &str = "SOFTWARE";
const ALGORITHM: Kind = Kind::Named(
    &crypto::NUMBERS,
    "The simulator does not have this algorithm. It has GOOGLE_SYMMETRIC_ENCRYPTION, AES_128_GCM, AES_256_GCM, EC_SIGN_P256_SHA256, EC_SIGN_P384_SHA384, EC_SIGN_ED25519, HMAC and the RSA algorithms.",
);
/// The messages have the output-only members too: a client may send a resource
/// back as it got it. They are not used.
const VERSION: Fields = &[
    ("name", Kind::Text),
    (
        "state",
        Kind::Named(
            &[
                ("ENABLED", 1),
                ("DISABLED", 2),
                ("DESTROYED", 3),
                ("DESTROY_SCHEDULED", 4),
                ("PENDING_GENERATION", 5),
            ],
            "The state of a version is not one that the simulator knows.",
        ),
    ),
    ("protectionLevel", PROTECTION),
    ("algorithm", ALGORITHM),
    ("createTime", Kind::Time),
    ("generateTime", Kind::Time),
    ("destroyTime", Kind::Time),
    ("destroyEventTime", Kind::Time),
];
const KEY: Fields = &[
    ("name", Kind::Text),
    ("primary", Kind::Object(VERSION)),
    (
        "purpose",
        Kind::Named(
            &[
                ("ENCRYPT_DECRYPT", 1),
                ("ASYMMETRIC_SIGN", 5),
                ("ASYMMETRIC_DECRYPT", 6),
                ("RAW_ENCRYPT_DECRYPT", 7),
                ("MAC", 9),
            ],
            "The simulator does not have this purpose of a key. It has ENCRYPT_DECRYPT, ASYMMETRIC_SIGN, ASYMMETRIC_DECRYPT, RAW_ENCRYPT_DECRYPT and MAC.",
        ),
    ),
    ("createTime", Kind::Time),
    ("nextRotationTime", Kind::Time),
    ("rotationPeriod", Kind::Duration),
    (
        "versionTemplate",
        Kind::Object(&[("protectionLevel", PROTECTION), ("algorithm", ALGORITHM)]),
    ),
    ("labels", Kind::Labels),
    ("destroyScheduledDuration", Kind::Duration),
];
const CHANGEABLE: &[&str] = &[
    "labels",
    "nextRotationTime",
    "rotationPeriod",
    "versionTemplate",
];

fn version_reply(ids: &[String], v: &Version) -> Value {
    let mut reply = json!({
        "name": store::version_name(ids, &v.number.to_string()), "state": v.state,
        "protectionLevel": SOFTWARE, "algorithm": v.algorithm,
        "createTime": at(v.created), "generateTime": at(v.created),
    });
    match v.state.as_str() {
        "DESTROY_SCHEDULED" => reply["destroyTime"] = at(v.destroy_at.unwrap_or(0)),
        "DESTROYED" => reply["destroyEventTime"] = at(v.destroyed.unwrap_or(0)),
        _ => {}
    }
    reply
}

fn key_reply(tx: &Transaction<'_>, ids: &[String], key: &Key) -> Result<Value> {
    let ids = [ids[0].clone(), ids[1].clone(), key.id.clone()];
    let mut reply = key.spec.clone();
    reply.insert("name".into(), name(&ids).into());
    reply.insert("createTime".into(), at(key.created));
    if key.primary != 0 {
        let (_, v) = store::version(tx, &ids, &key.primary.to_string())?;
        reply.insert("primary".into(), version_reply(&ids, &v));
    }
    Ok(reply.into())
}

fn ring_reply(ids: &[String], created: i64) -> Value {
    json!({"name": name(ids), "createTime": at(created)})
}

/// The ID that a create method takes in its query.
fn new_id(c: &Call<'_>, parameter: &str) -> Result<String> {
    let id = c.query(parameter);
    if !is_id(id) {
        return Err(wrong(format!(
            "{parameter} must have 1 to 63 letters, digits, underscores and dashes."
        )));
    }
    Ok(id.to_owned())
}

pub(super) fn create_ring(c: &Call<'_>) -> Result<Value> {
    let id = new_id(c, "keyRingId")?;
    let fields: Fields = &[("name", Kind::Text), ("createTime", Kind::Time)];
    c.decode("KeyRing", NO_MEMBER, fields)?;
    let (ids, created) = ([c.call.ids[0].clone(), id], c.micros());
    c.transact(|m| {
        let tx = m.transaction();
        let (stored, taken): (i64, i64) = tx.query_row(
            "SELECT count(*), coalesce(sum(location=? AND id=?), 0) FROM gcp_kms_rings WHERE project=?",
            params![ids[0], ids[1], PROJECT],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        if taken > 0 {
            return Err(exists(format!("KeyRing {} already exists.", name(&ids))));
        }
        if stored >= MAX_RINGS {
            return Err(exhausted(format!(
                "The simulator stores at most {MAX_RINGS} key rings."
            )));
        }
        tx.execute(
            "INSERT INTO gcp_kms_rings(project, location, id, created) VALUES(?,?,?,?)",
            params![PROJECT, ids[0], ids[1], created],
        )?;
        Ok(ring_reply(&ids, created))
    })
}

pub(super) fn get_ring(c: &Call<'_>) -> Result<Value> {
    let ids = &c.call.ids;
    c.transact(|m| Ok(ring_reply(ids, store::ring(m.transaction(), ids)?.1)))
}

/// A list with the number of all items.
fn listed<T>(
    c: &Call<'_>,
    member: &str,
    all: Vec<T>,
    key: impl Fn(&T) -> String,
    reply: impl Fn(&T) -> Value,
) -> Result<Value> {
    let total = all.len();
    let mut answer = front::list(&c.call.query, member, MAX_PAGE, all, key, reply)?;
    answer["totalSize"] = total.into();
    Ok(answer)
}

pub(super) fn list_rings(c: &Call<'_>) -> Result<Value> {
    let location = &c.call.ids[0];
    let rings: Vec<(String, i64)> = c.transact(|m| {
        Ok(m.transaction()
            .prepare(
                "SELECT id, created FROM gcp_kms_rings WHERE project=? AND location=? ORDER BY id",
            )?
            .query_map(params![PROJECT, location], |r| Ok((r.get(0)?, r.get(1)?)))?
            .collect::<rusqlite::Result<_>>()?)
    })?;
    let reply = |ring: &(String, i64)| ring_reply(&[location.clone(), ring.0.clone()], ring.1);
    listed(c, "keyRings", rings, |ring| ring.0.clone(), reply)
}

/// Completes the template of a key, and refuses a key that Cloud KMS would not
/// keep.
fn check(spec: &mut Map<String, Value>, now: i128) -> Result<()> {
    let purpose = text(spec, "purpose").to_owned();
    if purpose.is_empty() {
        return Err(wrong("The purpose of a key is required."));
    }
    spec.retain(|_, value| value.as_object().is_none_or(|map| !map.is_empty()));
    let template = spec.entry("versionTemplate").or_insert_with(|| json!({}));
    template["protectionLevel"] = SOFTWARE.into();
    if template.get("algorithm").is_none() && purpose == "ENCRYPT_DECRYPT" {
        template["algorithm"] = "GOOGLE_SYMMETRIC_ENCRYPTION".into();
    }
    let given = template["algorithm"].as_str().unwrap_or("");
    if crypto::algorithm(given).is_none_or(|a| a.purpose != purpose) {
        return Err(wrong(format!(
            "versionTemplate.algorithm must be an algorithm for the purpose {purpose}."
        )));
    }
    let next = moment::parse(text(spec, "nextRotationTime"));
    let period = spec.get("rotationPeriod").and_then(Value::as_str);
    if period.is_none() && next.is_none() {
        return Ok(());
    }
    if purpose != "ENCRYPT_DECRYPT" {
        return Err(wrong(
            "Only a key with the purpose ENCRYPT_DECRYPT rotates automatically.",
        ));
    }
    let next = next.ok_or_else(|| wrong("nextRotationTime must be set if rotationPeriod is."))?;
    if next <= now {
        return Err(wrong("nextRotationTime must be in the future."));
    }
    if let Some(period) = period
        && !ROTATION.contains(&message::nanos(period)?)
    {
        return Err(wrong(
            "rotationPeriod must be from 24 hours to 876,000 hours.",
        ));
    }
    spec.insert("nextRotationTime".into(), moment::stamp(next).into());
    Ok(())
}

pub(super) fn create_key(c: &Call<'_>) -> Result<Value> {
    let id = new_id(c, "cryptoKeyId")?;
    let is_empty = match c.query("skipInitialVersionCreation") {
        "" | "false" => false,
        "true" => true,
        _ => {
            return Err(wrong("skipInitialVersionCreation must be true or false."));
        }
    };
    let mut spec = c.decode("CryptoKey", SOFTWARE_KEYS, KEY)?;
    for output in ["name", "primary", "createTime"] {
        spec.remove(output);
    }
    check(&mut spec, c.now)?;
    let delay = spec
        .entry("destroyScheduledDuration")
        .or_insert_with(|| USUAL_DESTROY_DELAY.into());
    if !DESTROY_DELAY.contains(&message::nanos(delay.as_str().unwrap_or(""))?) {
        return Err(wrong(
            "destroyScheduledDuration must be from 24 hours to 120 days.",
        ));
    }
    let mut key = Key {
        seq: 0,
        id: id.clone(),
        spec,
        created: c.micros(),
        primary: 0,
        last: 0,
    };
    let (ids, algorithm) = (&c.call.ids, key.algorithm());
    let free = |tx: &Transaction<'_>| {
        let (ring, _) = store::ring(tx, ids)?;
        let (stored, taken): (i64, i64) = tx.query_row(
            "SELECT count(*), coalesce(sum(ring=? AND id=?), 0) FROM gcp_kms_keys",
            params![ring, id],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        if taken > 0 {
            let ids = [ids[0].clone(), ids[1].clone(), id.clone()];
            return Err(exists(format!("CryptoKey {} already exists.", name(&ids))));
        }
        if stored >= MAX_KEYS {
            return Err(exhausted(format!(
                "The simulator stores at most {MAX_KEYS} keys."
            )));
        }
        if !is_empty {
            store::room(tx, 0)?;
        }
        Ok(ring)
    };
    let secret = match is_empty {
        true => None,
        false => Some(generate(c, |tx| free(tx).map(|_| algorithm.clone()))?.1),
    };
    c.transact(|m| {
        let tx = m.transaction();
        let ring = free(tx)?;
        key.seq = tx.query_row(
            "INSERT INTO gcp_kms_keys(ring, id, spec, created) VALUES(?,?,'{}',?) RETURNING seq",
            params![ring, key.id, key.created],
            |r| r.get(0),
        )?;
        if let Some(secret) = secret {
            store::add_version(m, &mut key, &algorithm, "ENABLED", &secret, c.now)?;
            if key.purpose() == "ENCRYPT_DECRYPT" {
                key.primary = 1;
            }
        }
        key.save(tx)?;
        key_reply(tx, ids, &key)
    })
}

/// Makes key material outside of any transaction, because all services share one
/// connection and an RSA key takes long. plan says in a transaction before that
/// for which algorithm, and refuses material that has no room.
fn generate(
    c: &Call<'_>,
    plan: impl FnOnce(&Transaction<'_>) -> Result<String>,
) -> Result<(String, Vec<u8>)> {
    let algorithm = c.transact(|m| plan(m.transaction()))?;
    let make = || crypto::generate(&algorithm, c.host);
    let secret = if crypto::algorithm(&algorithm).is_some_and(|a| a.is_rsa()) {
        LINE.wait(make)?
    } else {
        make()?
    };
    Ok((algorithm, secret))
}

pub(super) fn get_key(c: &Call<'_>) -> Result<Value> {
    let ids = &c.call.ids;
    c.transact(|m| key_reply(m.transaction(), ids, &store::key(m.transaction(), ids)?))
}

pub(super) fn list_keys(c: &Call<'_>) -> Result<Value> {
    let ids = &c.call.ids;
    c.transact(|m| {
        let tx = m.transaction();
        let (ring, _) = store::ring(tx, ids)?;
        let all = store::read_keys(tx, "WHERE k.ring=? ORDER BY k.id", &[&ring])?;
        let failed = std::cell::RefCell::new(None);
        let reply = |key: &Key| {
            key_reply(tx, ids, key).unwrap_or_else(|fault| {
                *failed.borrow_mut() = Some(fault);
                Value::Null
            })
        };
        let list = listed(c, "cryptoKeys", all, |key| key.id.clone(), reply)?;
        failed.into_inner().map_or(Ok(list), Err)
    })
}

pub(super) fn patch_key(c: &Call<'_>) -> Result<Value> {
    let given = c.decode("CryptoKey", SOFTWARE_KEYS, KEY)?;
    let ids = &c.call.ids;
    c.transact(|m| {
        let tx = m.transaction();
        let mut key = store::key(tx, ids)?;
        key.spec = message::merge(c.query("updateMask"), CHANGEABLE, KEY, &key.spec, &given)?;
        check(&mut key.spec, c.now)?;
        key.save(tx)?;
        key_reply(tx, ids, &key)
    })
}

pub(super) fn update_primary(c: &Call<'_>) -> Result<Value> {
    let fields: Fields = &[("cryptoKeyVersionId", Kind::Text)];
    let given = c.decode("UpdateCryptoKeyPrimaryVersionRequest", NO_MEMBER, fields)?;
    let number = text(&given, "cryptoKeyVersionId");
    if !is_number(number) {
        return Err(wrong(
            "cryptoKeyVersionId must be the number of a version of the key.",
        ));
    }
    let ids = &c.call.ids;
    c.transact(|m| {
        let tx = m.transaction();
        let (mut key, version) = store::version(tx, ids, number)?;
        if key.purpose() != "ENCRYPT_DECRYPT" {
            return Err(precondition(
                "Only a key with the purpose ENCRYPT_DECRYPT has a primary version.",
            ));
        }
        // The version need not be enabled:
        // https://docs.cloud.google.com/kms/docs/key-states#symmetric_encryption
        key.primary = version.number;
        key.save(tx)?;
        key_reply(tx, ids, &key)
    })
}

pub(super) fn create_version(c: &Call<'_>) -> Result<Value> {
    let given = c.decode("CryptoKeyVersion", SOFTWARE_KEYS, VERSION)?;
    let state = match text(&given, "state") {
        "" => "ENABLED",
        state @ ("ENABLED" | "DISABLED") => state,
        _ => return Err(wrong("A new version is ENABLED or DISABLED.")),
    };
    let ids = &c.call.ids;
    let (algorithm, secret) = generate(c, |tx| {
        let key = store::key(tx, ids)?;
        store::room(tx, key.seq)?;
        Ok(key.algorithm())
    })?;
    c.transact(|m| {
        let mut key = store::key(m.transaction(), ids)?;
        let version = store::add_version(m, &mut key, &algorithm, state, &secret, c.now)?;
        Ok(version_reply(ids, &version))
    })
}

pub(super) fn get_version(c: &Call<'_>) -> Result<Value> {
    change_version(c, |_, _| Ok(()))
}

pub(super) fn list_versions(c: &Call<'_>) -> Result<Value> {
    let ids = &c.call.ids;
    let all = c.transact(|m| {
        let tx = m.transaction();
        store::read_versions(tx, store::key(tx, ids)?.seq, None)
    })?;
    let key = |v: &Version| format!("{:09}", v.number);
    listed(c, "cryptoKeyVersions", all, key, |v| version_reply(ids, v))
}

/// Stores the state and the time of destruction that change sets.
fn change_version(
    c: &Call<'_>,
    change: impl FnOnce(&Key, &mut Version) -> Result<()>,
) -> Result<Value> {
    let ids = &c.call.ids;
    c.transact(|m| {
        let tx = m.transaction();
        let (key, before) = store::version(tx, ids, &ids[3])?;
        let mut version = before.clone();
        change(&key, &mut version)?;
        if version != before {
            tx.execute(
                "UPDATE gcp_kms_versions SET state=?, destroy_at=? WHERE seq=?",
                params![version.state, version.destroy_at, version.seq],
            )?;
        }
        Ok(version_reply(ids, &version))
    })
}

fn is_usable(version: &Version) -> bool {
    matches!(version.state.as_str(), "ENABLED" | "DISABLED")
}

pub(super) fn patch_version(c: &Call<'_>) -> Result<Value> {
    let given = c.decode("CryptoKeyVersion", NO_MEMBER, VERSION)?;
    if c.query("updateMask") != "state" {
        return Err(wrong(
            "updateMask must be state: nothing else of a version can be changed.",
        ));
    }
    let state = text(&given, "state");
    if !matches!(state, "ENABLED" | "DISABLED") {
        return Err(wrong(
            "This method changes the state to ENABLED or DISABLED.",
        ));
    }
    change_version(c, |_, version| {
        if !is_usable(version) {
            return Err(precondition(format!(
                "The state of a version that is {} cannot be changed with this method.",
                version.state
            )));
        }
        version.state = state.into();
        Ok(())
    })
}

pub(super) fn destroy_version(c: &Call<'_>) -> Result<Value> {
    c.decode("DestroyCryptoKeyVersionRequest", NO_MEMBER, &[])?;
    change_version(c, |key, version| {
        if !is_usable(version) {
            return Err(precondition(format!(
                "A version that is {} cannot be scheduled for destruction.",
                version.state
            )));
        }
        let delay = message::nanos(text(&key.spec, "destroyScheduledDuration"))?;
        version.state = "DESTROY_SCHEDULED".into();
        version.destroy_at = Some(micros(c.now + i128::from(delay)));
        Ok(())
    })
}

pub(super) fn restore_version(c: &Call<'_>) -> Result<Value> {
    c.decode("RestoreCryptoKeyVersionRequest", NO_MEMBER, &[])?;
    change_version(c, |_, version| {
        if version.state != "DESTROY_SCHEDULED" {
            return Err(precondition(format!(
                "Only a version that is DESTROY_SCHEDULED can be restored. This one is {}.",
                version.state
            )));
        }
        version.state = "DISABLED".into();
        version.destroy_at = None;
        Ok(())
    })
}
