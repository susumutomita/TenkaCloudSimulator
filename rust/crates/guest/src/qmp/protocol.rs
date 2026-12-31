//! Exact field names, non-null required fields and unique keys at every level.
use super::{Error, Result, Status};
use serde::de::{Deserializer, MapAccess, Visitor};
use serde_json::value::RawValue;
use std::{borrow::Cow, collections::BTreeMap, fmt};

type Fields<'a> = BTreeMap<String, &'a RawValue>;

struct Unique;

impl<'de> Visitor<'de> for Unique {
    type Value = Fields<'de>;

    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("an object with unique keys")
    }

    fn visit_map<A: MapAccess<'de>>(
        self,
        mut map: A,
    ) -> std::result::Result<Self::Value, A::Error> {
        let mut out = BTreeMap::new();
        while let Some((key, value)) = map.next_entry::<String, &RawValue>()? {
            if out.insert(key, value).is_some() {
                return Err(serde::de::Error::custom("duplicate QMP field"));
            }
        }
        Ok(out)
    }
}

// Keep number tokens raw. Unused event data may exceed the precision of f64,
// while IDs and timestamps must be integer literals in their exact ranges.
fn walk(raw: &RawValue, depth: usize) -> Result<()> {
    if depth > 32 {
        return Err(Error::Limit);
    }
    let value = raw.get();
    match value.as_bytes()[0] {
        b'{' => {
            let mut parser = serde_json::Deserializer::from_str(value);
            for field in parser.deserialize_map(Unique)?.values() {
                walk(field, depth + 1)?;
            }
        }
        b'[' => {
            for item in serde_json::from_str::<Vec<&RawValue>>(value)? {
                walk(item, depth + 1)?;
            }
        }
        b'"' => {
            serde_json::from_str::<String>(value)?;
        }
        _ => {}
    }
    Ok(())
}

pub(super) fn validate(frame: &mut [u8]) -> Result<()> {
    if let Cow::Owned(normalized) =
        tenka_sim_wire::local::local_unicode(frame).ok_or(Error::Protocol)?
    {
        frame.copy_from_slice(&normalized);
    }
    walk(serde_json::from_slice(frame)?, 0)
}

fn object<'a>(raw: &'a [u8], allowed: &[&str]) -> Result<Fields<'a>> {
    let fields: Fields<'_> = serde_json::from_slice(raw)?;
    if fields.keys().any(|k| !allowed.contains(&k.as_str())) {
        return Err(Error::Protocol);
    }
    Ok(fields)
}

fn required<'a>(fields: &Fields<'a>, key: &str) -> Result<&'a str> {
    fields
        .get(key)
        .map(|v| v.get())
        .filter(|s| *s != "null")
        .ok_or(Error::Protocol)
}

fn nested<'a>(fields: &Fields<'a>, key: &str, allowed: &[&str]) -> Result<Fields<'a>> {
    object(required(fields, key)?.as_bytes(), allowed)
}

fn string(fields: &Fields<'_>, key: &str) -> Result<String> {
    Ok(serde_json::from_str(required(fields, key)?)?)
}

fn natural(fields: &Fields<'_>, key: &str) -> Result<i64> {
    required(fields, key)?
        .parse::<i64>()
        .ok()
        .filter(|n| *n >= 0)
        .ok_or(Error::Protocol)
}

pub(super) fn valid_uuid(s: &str) -> bool {
    s.len() == 36
        && s != "00000000-0000-0000-0000-000000000000"
        && s.bytes().enumerate().all(|(i, byte)| match i {
            8 | 13 | 18 | 23 => byte == b'-',
            _ => byte.is_ascii_hexdigit(),
        })
}

pub(super) fn greeting(raw: &[u8]) -> Result<()> {
    let root = object(raw, &["QMP"])?;
    let qmp = nested(&root, "QMP", &["version", "capabilities"])?;
    // encoding/json accepts null entries in []string but not a null list here.
    serde_json::from_str::<Vec<Option<String>>>(required(&qmp, "capabilities")?)?;
    let version = nested(&qmp, "version", &["qemu", "package"])?;
    string(&version, "package")?;
    let parts = ["major", "minor", "micro"];
    let qemu = nested(&version, "qemu", &parts)?;
    for key in parts {
        natural(&qemu, key)?;
    }
    Ok(())
}

pub(super) fn empty(raw: &[u8]) -> Result<()> {
    object(raw, &[]).map(|_| ())
}

pub(super) fn identity(raw: &[u8], expected: &str) -> Result<()> {
    let uuid = string(&object(raw, &["UUID"])?, "UUID")?;
    if !valid_uuid(&uuid) || !uuid.eq_ignore_ascii_case(expected) {
        return Err(Error::Identity);
    }
    Ok(())
}

pub(super) fn status(raw: &[u8]) -> Result<Status> {
    let fields = object(raw, &["running", "singlestep", "status"])?;
    let running: bool = serde_json::from_str(required(&fields, "running")?)?;
    let state = string(&fields, "status")?;
    if fields.contains_key("singlestep") {
        serde_json::from_str::<bool>(required(&fields, "singlestep")?)?;
    }
    if !matches!(
        state.as_str(),
        "debug"
            | "finish-migrate"
            | "inmigrate"
            | "internal-error"
            | "io-error"
            | "paused"
            | "postmigrate"
            | "prelaunch"
            | "restore-vm"
            | "running"
            | "save-vm"
            | "shutdown"
            | "suspended"
            | "watchdog"
            | "guest-panicked"
            | "colo"
    ) || running != (state == "running")
    {
        return Err(Error::Protocol);
    }
    Ok(Status { running, state })
}

fn event(fields: &Fields<'_>) -> Result<()> {
    if fields
        .keys()
        .any(|k| !matches!(k.as_str(), "event" | "data" | "timestamp"))
        || string(fields, "event")?.is_empty()
    {
        return Err(Error::Protocol);
    }
    if let Some(data) = fields.get("data") {
        serde_json::from_str::<Fields<'_>>(data.get())?;
    }
    if fields.contains_key("timestamp") {
        let ts = nested(fields, "timestamp", &["seconds", "microseconds"])?;
        natural(&ts, "seconds")?;
        if natural(&ts, "microseconds")? >= 1_000_000 {
            return Err(Error::Protocol);
        }
    }
    Ok(())
}

/// Only validated asynchronous events yield None.
pub(super) fn response(frame: &[u8], id: u64) -> Result<Option<&[u8]>> {
    let fields = object(
        frame,
        &["return", "error", "id", "event", "data", "timestamp"],
    )?;
    if fields.contains_key("event") {
        event(&fields)?;
        return Ok(None);
    }
    if fields.len() != 2 || required(&fields, "id")?.parse::<u64>() != Ok(id) {
        return Err(Error::Protocol);
    }
    if fields.contains_key("return") {
        return Ok(Some(required(&fields, "return")?.as_bytes()));
    }
    let remote = nested(&fields, "error", &["class", "desc"])?;
    let class = string(&remote, "class")?;
    if class.is_empty() {
        return Err(Error::Protocol);
    }
    Err(Error::Remote {
        class,
        description: string(&remote, "desc")?,
    })
}
