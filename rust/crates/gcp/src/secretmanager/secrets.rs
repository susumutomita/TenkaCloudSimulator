//! Secrets and their versions. Every method exists for the global secrets and
//! for those of a region.
use super::*;
use crate::front::{empty, missing, one, wrong};
use crate::message::{Fields, Kind};
use std::collections::BTreeSet;

const MAX_VALUE: usize = 64 << 10;
const MAX_VALUE_BODY: usize = 128 << 10; // MAX_VALUE in base64
const MAX_ALIASES: usize = 50;
const MAX_ANNOTATIONS: usize = 16 << 10;
const DAY: i64 = 86_400 * 1_000_000_000;
/// The numbers behind the newest version of a secret in which its destroyed
/// versions stay listed.
const KEPT_NUMBERS: i64 = 1000;
const VALUES: Owner = Owner {
    values: "gcp_secret_values",
    versions: "gcp_secret_versions",
    parent: "secret",
};

macro_rules! methods {
    ($(($verb:literal, $path:literal, $id:literal, $permission:literal, $query:expr, $body:expr)),* $(,)?) => {
        &[$(
            (concat!($verb, " ", $path), concat!("projects.", $id), concat!("secretmanager.", $permission), $query, $body),
            (concat!($verb, " locations/*/", $path), concat!("projects.locations.", $id), concat!("secretmanager.", $permission), $query, $body),
        )*]
    };
}

const PAGE: &[&str] = &["pageSize", "pageToken"];
pub(super) const METHODS: &[Method] = methods![
    (
        "POST",
        "secrets",
        "secrets.create",
        "secrets.create",
        &["secretId"],
        MAX_METADATA
    ),
    ("GET", "secrets/*", "secrets.get", "secrets.get", &[], 0),
    ("GET", "secrets", "secrets.list", "secrets.list", PAGE, 0),
    (
        "PATCH",
        "secrets/*",
        "secrets.patch",
        "secrets.update",
        &["updateMask"],
        MAX_METADATA
    ),
    (
        "DELETE",
        "secrets/*",
        "secrets.delete",
        "secrets.delete",
        &["etag"],
        0
    ),
    (
        "POST",
        "secrets/*:addVersion",
        "secrets.addVersion",
        "versions.add",
        &[],
        MAX_VALUE_BODY
    ),
    (
        "GET",
        "secrets/*/versions/*:access",
        "secrets.versions.access",
        "versions.access",
        &[],
        0
    ),
    (
        "GET",
        "secrets/*/versions/*",
        "secrets.versions.get",
        "versions.get",
        &[],
        0
    ),
    (
        "GET",
        "secrets/*/versions",
        "secrets.versions.list",
        "versions.list",
        PAGE,
        0
    ),
    (
        "POST",
        "secrets/*/versions/*:enable",
        "secrets.versions.enable",
        "versions.enable",
        &[],
        MAX_METADATA
    ),
    (
        "POST",
        "secrets/*/versions/*:disable",
        "secrets.versions.disable",
        "versions.disable",
        &[],
        MAX_METADATA
    ),
    (
        "POST",
        "secrets/*/versions/*:destroy",
        "secrets.versions.destroy",
        "versions.destroy",
        &[],
        MAX_METADATA
    ),
];

const ROTATION: &str = "The simulator does not serve managed rotation: it changes the password of a Cloud SQL user, which the simulator does not run.";
pub(super) const UNSERVED: &[(&str, &str)] = &[
    ("POST secrets/*:enableManagedRotation", ROTATION),
    ("POST secrets/*:rotateSecret", ROTATION),
    ("POST locations/*/secrets/*:enableManagedRotation", ROTATION),
    ("POST locations/*/secrets/*:rotateSecret", ROTATION),
];

const MEMBERS: &str = "The simulator does not have topics, the rotation that needs them, customer-managed encryption, types of secrets or tags.";
const REPLICATION: Fields = &[
    ("automatic", Kind::Object(&[])),
    (
        "userManaged",
        Kind::Object(&[(
            "replicas",
            Kind::List(&Kind::Object(&[("location", Kind::Text)])),
        )]),
    ),
];
/// The output-only members are here because a client may send a secret back as
/// it got it. They are not used.
const SECRET: Fields = &[
    ("name", Kind::Text),
    ("replication", Kind::Object(REPLICATION)),
    ("createTime", Kind::Time),
    ("labels", Kind::Labels),
    ("expireTime", Kind::Time),
    ("ttl", Kind::Duration),
    ("etag", Kind::Text),
    ("versionAliases", Kind::Counts),
    ("annotations", Kind::Texts),
    ("versionDestroyTtl", Kind::Duration),
];
const CHANGEABLE: &[&str] = &[
    "labels",
    "annotations",
    "versionAliases",
    "expireTime",
    "versionDestroyTtl",
];

fn is_word(text: &str) -> bool {
    text.bytes()
        .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b'-')
}
fn is_secret_id(id: &str) -> bool {
    (1..=255).contains(&id.len()) && is_word(id)
}
fn is_alias(id: &str) -> bool {
    id.len() <= 63 && id.starts_with(|c: char| c.is_ascii_alphabetic()) && is_word(id)
}
fn is_number(id: &str) -> bool {
    (1..=9).contains(&id.len()) && !id.starts_with('0') && id.bytes().all(|b| b.is_ascii_digit())
}
pub(super) fn valid_id(collection: &str, id: &str) -> bool {
    if collection == "versions" {
        is_number(id) || is_alias(id)
    } else {
        is_secret_id(id)
    }
}

/// A stored secret. Its message has only the members that a caller sets, with
/// the time of the expiry in place of a TTL.
struct Secret {
    seq: i64,
    name: String,
    spec: Map<String, Value>,
    created: i64,
    etag: String,
    last: i64,
}

impl Secret {
    fn reply(&self) -> Value {
        let mut reply = self.spec.clone();
        reply.insert("name".into(), full(&self.name).into());
        reply.insert("createTime".into(), at(self.created));
        reply.insert("etag".into(), self.etag.as_str().into());
        reply.into()
    }

    /// Writes what can change of a secret, with a new etag.
    fn save(&mut self, tx: &Transaction<'_>, host: &dyn Host) -> Result<()> {
        let expires = moment::parse(text(&self.spec, "expireTime")).map(micros);
        self.etag = new_etag(host)?;
        one(tx.execute(
            "UPDATE gcp_secrets SET spec=?, expires=?, etag=? WHERE seq=?",
            params![
                serde_json::to_string(&self.spec)?,
                expires,
                self.etag,
                self.seq
            ],
        )?)
    }

    /// Refuses an alias of a version that the secret does not have.
    fn check_aliases(&self, tx: &Transaction<'_>) -> Result<()> {
        let stored = versions(tx, self.seq)?;
        let aliases = self.spec.get("versionAliases").and_then(Value::as_object);
        for number in aliases.into_iter().flat_map(Map::values) {
            let number = number.as_str().unwrap_or("");
            if !stored.iter().any(|v| v.number.to_string() == number) {
                return Err(wrong(format!(
                    "versionAliases names version {number}, which the secret does not have."
                )));
            }
        }
        Ok(())
    }
}

fn read_secrets(tx: &Transaction<'_>, rest: &str, values: &[&dyn ToSql]) -> Result<Vec<Secret>> {
    let mut all: Vec<&dyn ToSql> = vec![&PROJECT];
    all.extend(values);
    tx.prepare(&format!(
        "SELECT seq, name, spec, created, etag, last_number FROM gcp_secrets WHERE project=? {rest}"
    ))?
    .query_and_then(all.as_slice(), |r| {
        Ok(Secret {
            seq: r.get(0)?,
            name: r.get(1)?,
            spec: serde_json::from_str(r.get_ref(2)?.as_str().map_err(rusqlite::Error::from)?)?,
            created: r.get(3)?,
            etag: r.get(4)?,
            last: r.get(5)?,
        })
    })?
    .collect()
}

fn secret(tx: &Transaction<'_>, name: &str) -> Result<Secret> {
    read_secrets(tx, "AND name=?", &[&name])?
        .pop()
        .ok_or_else(|| missing(format!("Secret [{}] not found.", full(name))))
}

struct Version {
    seq: i64,
    number: i64,
    state: String,
    created: i64,
    destroy_at: Option<i64>,
    destroyed: Option<i64>,
    checked: bool,
    etag: String,
}

impl Version {
    fn name(&self, secret: &Secret) -> String {
        format!("{}/versions/{}", full(&secret.name), self.number)
    }
    fn reply(&self, secret: &Secret) -> Value {
        let mut reply = json!({
            "name": self.name(secret), "createTime": at(self.created), "state": self.state,
            "etag": self.etag, "clientSpecifiedPayloadChecksum": self.checked,
        });
        // The status has the members of the policy, and more only with the
        // encryption that the simulator refuses.
        if let Some(policy) = secret.spec.get("replication") {
            reply["replicationStatus"] = policy.clone();
        }
        if let Some(time) = self.destroyed {
            reply["destroyTime"] = at(time);
        }
        if let Some(time) = self.destroy_at {
            reply["scheduledDestroyTime"] = at(time);
        }
        reply
    }
}

const VERSION: &str = "SELECT seq, number, state, created, destroy_at, destroyed, checked, etag FROM gcp_secret_versions WHERE secret=?";
fn version_row(r: &rusqlite::Row<'_>) -> rusqlite::Result<Version> {
    Ok(Version {
        seq: r.get(0)?,
        number: r.get(1)?,
        state: r.get(2)?,
        created: r.get(3)?,
        destroy_at: r.get(4)?,
        destroyed: r.get(5)?,
        checked: r.get(6)?,
        etag: r.get(7)?,
    })
}

/// The versions of a secret, the newest first.
fn versions(tx: &Transaction<'_>, secret: i64) -> Result<Vec<Version>> {
    Ok(tx
        .prepare(&format!("{VERSION} ORDER BY seq DESC"))?
        .query_map([secret], version_row)?
        .collect::<rusqlite::Result<_>>()?)
}

/// A version by its number, as the latest one or, where it may be, by an alias.
fn version(tx: &Transaction<'_>, name: &str, id: &str, aliased: bool) -> Result<(Secret, Version)> {
    let secret = secret(tx, name)?;
    let number = match id.parse::<i64>() {
        Ok(number) => number,
        Err(_) if id == LATEST => secret.last,
        Err(_) if aliased => secret
            .spec
            .get("versionAliases")
            .and_then(|aliases| aliases.get(id)?.as_str()?.parse().ok())
            .unwrap_or(0),
        Err(_) => 0,
    };
    let found = tx
        .query_row(
            &format!("{VERSION} AND number=?"),
            [secret.seq, number],
            version_row,
        )
        .optional()?;
    match found {
        Some(version) => Ok((secret, version)),
        None => Err(missing(format!(
            "Secret Version [{}/versions/{id}] not found.",
            full(name)
        ))),
    }
}

/// The name and the value of an enabled version.
pub(super) fn value(m: &Material<'_>, name: &str, id: &str) -> Result<(String, Vec<u8>)> {
    let (secret, version) = version(m.transaction(), name, id, true)?;
    let name = version.name(&secret);
    if version.state != "ENABLED" {
        return Err(precondition(format!(
            "Secret Version [{name}] is in {} state.",
            version.state
        )));
    }
    Ok((name, m.get(Table::Secret, version.seq)?))
}

/// Turns a TTL into the time of the expiry, and checks the members that a caller
/// can change. What is empty has no member.
fn settle_spec(spec: &mut Map<String, Value>, now: i128) -> Result<()> {
    spec.retain(|_, value| value.as_object().is_none_or(|map| !map.is_empty()));
    let nanos = |text: &str| message::nanos(text).map_err(wrong);
    let mut expiry = moment::parse(text(spec, "expireTime"));
    if let Some(ttl) = spec.remove("ttl") {
        if expiry.is_some() {
            return Err(wrong("Only one of expireTime and ttl can be set."));
        }
        expiry = Some(now + i128::from(nanos(ttl.as_str().unwrap_or(""))?));
    }
    if let Some(expiry) = expiry {
        if expiry < now + 60 * moment::SECOND || expiry > moment::years_later(now, 100) {
            return Err(wrong(
                "The expiration of a secret must be from 60 seconds to 100 years away.",
            ));
        }
        spec.insert("expireTime".into(), moment::stamp(expiry).into());
    }
    if let Some(delay) = spec.get("versionDestroyTtl").and_then(Value::as_str) {
        let delay = nanos(delay)?;
        if delay == 0 {
            spec.remove("versionDestroyTtl");
        } else if !(DAY..=1000 * DAY).contains(&delay) {
            return Err(wrong("versionDestroyTtl must be from 1 day to 1000 days."));
        }
    }
    if let Some(Value::Object(aliases)) = spec.get("versionAliases") {
        if aliases.len() > MAX_ALIASES {
            return Err(wrong(format!(
                "A secret has at most {MAX_ALIASES} aliases."
            )));
        }
        let taken = |a: &str| a.eq_ignore_ascii_case(LATEST) || a.eq_ignore_ascii_case("new");
        if aliases.keys().any(|a| !is_alias(a) || taken(a)) {
            return Err(wrong(
                "An alias has 1 to 63 letters, digits, dashes and underscores, begins with a letter and is not latest or new.",
            ));
        }
    }
    if let Some(Value::Object(annotations)) = spec.get("annotations") {
        let size: usize = annotations
            .iter()
            .map(|(key, value)| key.len() + value.as_str().unwrap_or("").len())
            .sum();
        if size >= MAX_ANNOTATIONS || annotations.keys().any(|key| !is_annotation(key)) {
            return Err(wrong(format!(
                "The key of an annotation has 1 to 63 letters, digits, dashes, underscores and dots between letters or digits. All annotations have less than {MAX_ANNOTATIONS} bytes."
            )));
        }
    }
    Ok(())
}

fn is_annotation(key: &str) -> bool {
    (1..=63).contains(&key.len())
        && is_word(&key.replace('.', ""))
        && key.starts_with(|c: char| c.is_ascii_alphanumeric())
        && key.ends_with(|c: char| c.is_ascii_alphanumeric())
}

fn check_replication(is_regional: bool, policy: Option<&Value>) -> Result<()> {
    if is_regional {
        return match policy {
            Some(_) => Err(wrong("A secret of a region has no replication.")),
            None => Ok(()),
        };
    }
    let managed = match (
        policy.and_then(|p| p.get("automatic")),
        policy.and_then(|p| p.get("userManaged")),
    ) {
        (Some(_), None) => return Ok(()),
        (None, Some(managed)) => managed,
        _ => return Err(wrong("replication must be automatic or userManaged.")),
    };
    let regions = service(SECRETS).locations;
    let mut seen = BTreeSet::new();
    for replica in managed["replicas"].as_array().into_iter().flatten() {
        let location = replica["location"].as_str().unwrap_or("");
        if !regions.contains(&location) || !seen.insert(location) {
            return Err(wrong(format!(
                "The location of every replica must be a different one of {}.",
                regions.join(", ")
            )));
        }
    }
    if seen.is_empty() {
        return Err(wrong("replication.userManaged must have replicas."));
    }
    Ok(())
}

pub(super) fn answer(c: &Call<'_>) -> Result<Value> {
    let (verb, path) = c.call.key().split_once(' ').unwrap_or_default();
    let (prefix, ids) = match path.strip_prefix("locations/*/") {
        Some(_) => (
            format!("locations/{}/secrets/", c.call.ids[0]),
            &c.call.ids[1..],
        ),
        None => ("secrets/".to_owned(), &c.call.ids[..]),
    };
    let path = path.strip_prefix("locations/*/").unwrap_or(path);
    let is_regional = prefix != "secrets/";
    let name = format!("{prefix}{}", ids.first().map_or("", String::as_str));
    let id = ids.get(1).map_or("", String::as_str);
    match (verb, path) {
        ("POST", "secrets") => create(c, &prefix, is_regional),
        ("GET", "secrets") => {
            let end = format!("{prefix}~");
            let all = c.transact(|m| {
                let within = "AND name>? AND name<? ORDER BY seq DESC";
                read_secrets(m.transaction(), within, &[&prefix, &end])
            })?;
            listed(c, "secrets", all, |s| s.seq, Secret::reply)
        }
        ("GET", "secrets/*") => c.transact(|m| Ok(secret(m.transaction(), &name)?.reply())),
        ("PATCH", "secrets/*") => patch(c, &name),
        ("DELETE", "secrets/*") => {
            let etag = c.query("etag").to_owned();
            c.transact(|m| {
                let s = secret(m.transaction(), &name)?;
                check_etag(&etag, &s.etag)?;
                // Its versions and their values go with it.
                one(m
                    .transaction()
                    .execute("DELETE FROM gcp_secrets WHERE seq=?", [s.seq])?)?;
                Ok(empty())
            })
        }
        ("POST", "secrets/*:addVersion") => add_version(c, &name),
        ("GET", "secrets/*/versions") => {
            let (s, all) = c.transact(|m| {
                let s = secret(m.transaction(), &name)?;
                let all = versions(m.transaction(), s.seq)?;
                Ok((s, all))
            })?;
            listed(c, "versions", all, |v| v.seq, |v| v.reply(&s))
        }
        ("GET", "secrets/*/versions/*") => c.transact(|m| {
            let (s, v) = version(m.transaction(), &name, id, true)?;
            Ok(v.reply(&s))
        }),
        ("GET", "secrets/*/versions/*:access") => c.transact(|m| {
            let (name, data) = value(m, &name, id)?;
            Ok(json!({"name": name, "payload": payload(&data)}))
        }),
        (_, "secrets/*/versions/*:enable") => {
            change_version(c, &name, id, "EnableSecretVersionRequest", |_, v, _| {
                // This and a disabling also cancel a destruction that waits.
                v.state = "ENABLED".into();
                v.destroy_at = None;
            })
        }
        (_, "secrets/*/versions/*:disable") => {
            change_version(c, &name, id, "DisableSecretVersionRequest", |_, v, _| {
                v.state = "DISABLED".into();
                v.destroy_at = None;
            })
        }
        (_, "secrets/*/versions/*:destroy") => {
            change_version(c, &name, id, "DestroySecretVersionRequest", |s, v, now| {
                match message::nanos(text(&s.spec, "versionDestroyTtl")) {
                    Ok(delay) => {
                        v.state = "DISABLED".into();
                        v.destroy_at = Some(micros(now + i128::from(delay)));
                    }
                    Err(_) => {
                        v.state = "DESTROYED".into();
                        v.destroyed = Some(micros(now));
                        v.destroy_at = None;
                    }
                }
            })
        }
        _ => Err("a method without an answer".into()),
    }
}

/// A list with the newest first and the number of all items.
fn listed<T>(
    c: &Call<'_>,
    member: &str,
    all: Vec<T>,
    seq: impl Fn(&T) -> i64,
    reply: impl Fn(&T) -> Value,
) -> Result<Value> {
    let total = all.len();
    let key = |item: &T| format!("{:016x}", !(seq(item) as u64));
    let mut answer = front::list(&c.call.query, member, MAX_PAGE, all, key, reply)?;
    answer["totalSize"] = total.into();
    Ok(answer)
}

fn create(c: &Call<'_>, prefix: &str, is_regional: bool) -> Result<Value> {
    let id = c.query("secretId");
    if !is_secret_id(id) {
        return Err(wrong(
            "secretId must have 1 to 255 letters, digits, dashes and underscores.",
        ));
    }
    let name = format!("{prefix}{id}");
    let mut spec = c.decode("Secret", MEMBERS, SECRET)?;
    for output in ["name", "createTime", "etag"] {
        spec.remove(output);
    }
    check_replication(is_regional, spec.get("replication"))?;
    settle_spec(&mut spec, c.now)?;
    let (host, created) = (c.host, c.micros());
    c.transact(|m| {
        let tx = m.transaction();
        let columns = "created, etag";
        let seq = insert_named(tx, "gcp_secrets", "Secret", &name, columns, [&created, &""])?;
        let mut s = Secret {
            seq,
            name,
            spec,
            created,
            etag: String::new(),
            last: 0,
        };
        s.check_aliases(tx)?;
        s.save(tx, host)?;
        Ok(s.reply())
    })
}

fn patch(c: &Call<'_>, name: &str) -> Result<Value> {
    let mut given = c.decode("Secret", MEMBERS, SECRET)?;
    // Both members are one expiry, of which only the time is stored. A caller
    // who changes something else may send back a time that is now too near.
    let paths: Vec<&str> = c.query("updateMask").split(',').collect();
    let names = |members: &[&str]| paths.iter().any(|path| members.contains(&path.trim()));
    if !names(&["ttl", "expireTime", "expire_time"]) {
        given.remove("ttl");
        given.remove("expireTime");
    }
    let aliases = names(&["versionAliases", "version_aliases"]);
    let mask: Vec<&str> = paths
        .iter()
        .map(|path| match path.trim() {
            "ttl" => "expireTime",
            _ => path,
        })
        .collect();
    let mask = mask.join(",");
    settle_spec(&mut given, c.now)?;
    let host = c.host;
    c.transact(|m| {
        let tx = m.transaction();
        let mut s = secret(tx, name)?;
        check_etag(text(&given, "etag"), &s.etag)?;
        s.spec = message::merge(&mask, CHANGEABLE, SECRET, &s.spec, &given)?;
        // The version of an old alias may be gone since.
        if aliases {
            s.check_aliases(tx)?;
        }
        s.save(tx, host)?;
        Ok(s.reply())
    })
}

fn add_version(c: &Call<'_>, name: &str) -> Result<Value> {
    const REQUEST: Fields = &[(
        "payload",
        Kind::Object(&[("data", Kind::Bytes), ("dataCrc32c", Kind::Int64)]),
    )];
    let given = c.decode("AddSecretVersionRequest", NO_MEMBER, REQUEST)?;
    let none = Map::new();
    let given = given
        .get("payload")
        .and_then(Value::as_object)
        .unwrap_or(&none);
    let (data, sum) = (bytes(given, "data"), given.get("dataCrc32c"));
    if !(1..=MAX_VALUE).contains(&data.len()) {
        return Err(wrong(format!(
            "The payload of a secret must have 1 to {MAX_VALUE} bytes."
        )));
    }
    if !is_sum(sum, &data) {
        return Err(wrong(WRONG_SUM));
    }
    let (created, etag) = (c.micros(), new_etag(c.host)?);
    c.transact(|m| {
        let tx = m.transaction();
        let s = secret(tx, name)?;
        VALUES.room(tx, s.seq, data.len())?;
        let mut v = Version {
            seq: 0,
            number: s.last + 1,
            state: "ENABLED".into(),
            created,
            destroy_at: None,
            destroyed: None,
            checked: sum.is_some(),
            etag,
        };
        v.seq = tx.query_row(
            "INSERT INTO gcp_secret_versions(secret, number, state, created, checked, etag) VALUES(?,?,?,?,?,?) RETURNING seq",
            params![s.seq, v.number, v.state, v.created, v.checked, v.etag],
            |r| r.get(0),
        )?;
        m.put(Table::Secret, v.seq, &data)?;
        one(tx.execute(
            "UPDATE gcp_secrets SET last_number=? WHERE seq=?",
            [v.number, s.seq],
        )?)?;
        // The API keeps every version. Here the oldest destroyed ones go, so
        // that a secret that changes for years does not fill the file.
        tx.execute(
            "DELETE FROM gcp_secret_versions WHERE secret=? AND state='DESTROYED' AND number<=?",
            [s.seq, v.number - KEPT_NUMBERS],
        )?;
        Ok(v.reply(&s))
    })
}

/// Stores what change sets of a version that is not destroyed. It gets a new
/// etag also when nothing else changes, as the API documents.
fn change_version(
    c: &Call<'_>,
    name: &str,
    id: &str,
    request: &str,
    change: impl FnOnce(&Secret, &mut Version, i128),
) -> Result<Value> {
    let given = c.decode(request, NO_MEMBER, &[("etag", Kind::Text)])?;
    let (host, now) = (c.host, c.now);
    c.transact(|m| {
        let (s, mut v) = version(m.transaction(), name, id, false)?;
        check_etag(text(&given, "etag"), &v.etag)?;
        if v.state == "DESTROYED" {
            return Err(precondition(format!(
                "Secret Version [{}] is in DESTROYED state.",
                v.name(&s)
            )));
        }
        change(&s, &mut v, now);
        v.etag = new_etag(host)?;
        if v.state == "DESTROYED" {
            m.erase(Table::Secret, v.seq)?;
        }
        one(m.transaction().execute(
            "UPDATE gcp_secret_versions SET state=?, destroy_at=?, destroyed=?, etag=? WHERE seq=?",
            params![v.state, v.destroy_at, v.destroyed, v.etag, v.seq],
        )?)?;
        Ok(v.reply(&s))
    })
}
