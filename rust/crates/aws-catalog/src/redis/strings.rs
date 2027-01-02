//! Byte-oriented Redis string operations. Execution follows arity and ACL checks.
use super::{
    command::{arity, int, sum},
    resp::Reply::{self, *},
    store::{Tx, Value, WRONG_TYPE},
};
use std::collections::BTreeSet;

pub(super) const SYNTAX: &str = "ERR syntax error";
pub(super) const INTEGER: &str = "ERR value is not an integer or out of range";
pub(super) fn ok() -> Reply {
    Status("OK".into())
}
pub(super) fn err(s: &str) -> Reply {
    Error(s.into())
}
pub(super) fn put(t: &mut Tx<'_>, key: &[u8], v: &Value, result: Reply) -> Reply {
    match t.put(key, v) {
        Ok(()) => result,
        Err(e) => err(e),
    }
}
fn text(t: &mut Tx<'_>, key: &[u8]) -> Reply {
    match t.get(key) {
        None => Null,
        Some(v) if v.kind == "string" => Bulk(v.text),
        _ => err(WRONG_TYPE),
    }
}
fn string(data: &[u8]) -> Value {
    Value {
        kind: "string".into(),
        text: data.to_vec(),
        ..Value::default()
    }
}
fn set(t: &mut Tx<'_>, a: &[Vec<u8>]) -> Reply {
    let mut value = string(&a[2]);
    let mut flags = BTreeSet::new();
    let mut iter = a[3..].iter();
    while let Some(opt) = iter.next() {
        let opt = opt.to_ascii_lowercase();
        match opt.as_slice() {
            b"nx" | b"xx" | b"get" | b"keepttl" => {
                flags.insert(opt);
            }
            b"ex" | b"px" | b"exat" | b"pxat" => {
                if value.expires != 0 {
                    return err(SYNTAX);
                }
                let Some(arg) = iter.next() else {
                    return err(SYNTAX);
                };
                let Some(at) = int(arg) else {
                    return err(INTEGER);
                };
                let scale = if opt[0] == b'e' { 1000 } else { 1 };
                if at <= 0 || at > i64::MAX / 2 / scale {
                    return err("ERR invalid expire time in 'set' command");
                }
                value.expires = at * scale;
                if opt.len() == 2 {
                    value.expires = value.expires.wrapping_add(t.now)
                }
            }
            _ => return err(SYNTAX),
        }
    }
    let has = |k: &[u8]| flags.contains(k);
    if has(b"nx") && has(b"xx") || has(b"keepttl") && value.expires != 0 {
        return err(SYNTAX);
    }
    let before = t.get(&a[1]);
    let former = if has(b"get") { text(t, &a[1]) } else { Null };
    if matches!(former, Error(_))
        || has(b"nx") && before.is_some()
        || has(b"xx") && before.is_none()
    {
        return former;
    }
    if has(b"keepttl")
        && let Some(old) = before
    {
        value.expires = old.expires
    }
    let reply = if has(b"get") { former } else { ok() };
    if value.expires != 0 && value.expires <= t.now {
        t.remove(&a[1]);
        return reply;
    }
    put(t, &a[1], &value, reply)
}

fn get_range(text: Vec<u8>, a: &[Vec<u8>]) -> Reply {
    let (Some(mut from), Some(mut to)) = (int(&a[2]), int(&a[3])) else {
        return err(INTEGER);
    };
    let size = text.len() as i64;
    if from < 0 && to < 0 && from > to {
        return Bulk(vec![]);
    }
    if from < 0 {
        from = (from + size).max(0)
    }
    // Unlike LRANGE, 0 -100 can select the first byte.
    if to < 0 {
        to = (to + size).max(0)
    }
    to = to.min(size - 1);
    if from > to {
        return Bulk(vec![]);
    }
    Bulk(text[from as usize..=to as usize].to_vec())
}

pub fn run(t: &mut Tx<'_>, name: &str, a: &[Vec<u8>]) -> Reply {
    let key = &a[1];
    match name {
        "get" => text(t, key),
        "mget" => Array(
            a[1..]
                .iter()
                .map(|k| match text(t, k) {
                    Error(_) => Null,
                    reply => reply,
                })
                .collect(),
        ),
        "set" => set(t, a),
        "setnx" => {
            if t.look(&t.key(key)).is_some() {
                Integer(0)
            } else {
                put(t, key, &string(&a[2]), Integer(1))
            }
        }
        "setex" | "psetex" => set(
            t,
            &[
                a[0].clone(),
                key.clone(),
                a[3].clone(),
                if name == "setex" {
                    b"ex".to_vec()
                } else {
                    b"px".to_vec()
                },
                a[2].clone(),
            ],
        ),
        "getset" => set(
            t,
            &[a[0].clone(), key.clone(), a[2].clone(), b"get".to_vec()],
        ),
        "getdel" => {
            let reply = text(t, key);
            if !matches!(reply, Error(_)) {
                t.remove(key);
            }
            reply
        }
        "mset" => {
            if a.len().is_multiple_of(2) {
                return arity(a);
            }
            for pair in a[1..].as_chunks::<2>().0 {
                if let Err(e) = t.put(&pair[0], &string(&pair[1])) {
                    return err(e);
                }
            }
            ok()
        }
        "append" | "strlen" | "getrange" => {
            let mut v = match t.typed(key, "string") {
                Ok(v) => v,
                Err(e) => return err(e),
            };
            if name == "getrange" {
                return get_range(v.text, a);
            }
            if name == "strlen" {
                return Integer(v.text.len() as i64);
            }
            v.text.extend_from_slice(&a[2]);
            put(t, key, &v, Integer(v.text.len() as i64))
        }
        "incr" | "decr" | "incrby" | "decrby" => {
            let by = if a.len() == 3 {
                let Some(by) = int(&a[2]) else {
                    return err(INTEGER);
                };
                by
            } else {
                1
            };
            let by = if name.starts_with("decr") {
                let Some(n) = by.checked_neg() else {
                    return err("ERR decrement would overflow");
                };
                n
            } else {
                by
            };
            let mut v = match t.typed(key, "string") {
                Ok(v) => v,
                Err(e) => return err(e),
            };
            let result = match sum(v.stored.then_some(v.text.as_slice()), by, INTEGER) {
                Ok(n) => n,
                Err(e) => return e,
            };
            v.text = result.to_string().into_bytes();
            put(t, key, &v, Integer(result))
        }
        _ => err("ERR unknown command"),
    }
}
