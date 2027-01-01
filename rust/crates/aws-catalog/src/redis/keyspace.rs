//! Keyspace operations run under the same transaction as string writes.
use super::{
    access::Matcher,
    command::{NOT_INTEGER as INTEGER, SYNTAX, int},
    resp::Reply::{self, *},
    store::{STORED_KEYS, Tx},
    strings::{err, ok, put},
};
use std::collections::BTreeSet;

pub fn run(t: &mut Tx<'_>, name: &str, a: &[Vec<u8>]) -> Reply {
    match name {
        "del" | "unlink" => Integer(a[1..].iter().filter(|key| t.remove(key)).count() as i64),
        "exists" => Integer(
            a[1..]
                .iter()
                .filter(|key| t.look(&t.key(key)).is_some())
                .count() as i64,
        ),
        "type" => Status(
            t.look(&t.key(&a[1]))
                .map_or_else(|| "none".into(), |v| v.kind),
        ),
        "rename" => {
            let Some(v) = t.get(&a[1]) else {
                return err("ERR no such key");
            };
            if a[1] == a[2] {
                return ok();
            }
            t.remove(&a[1]);
            put(t, &a[2], &v, ok())
        }
        "dbsize" => {
            let mut n = 0;
            t.scan(0, -1, |_, _, _, _| n += 1);
            Integer(n)
        }
        "keys" => {
            let mut found = vec![];
            let mut matcher = Matcher::new(&a[1]);
            t.scan(0, -1, |tx, _, key, _| {
                if matcher.matches(key, || tx.over()) {
                    found.push(Bulk(key.to_vec()))
                }
            });
            Array(found)
        }
        "scan" => scan(t, a),
        "flushdb" | "flushall" => {
            if a.len() > 2
                || a.len() == 2
                    && !matches!(a[1].to_ascii_lowercase().as_slice(), b"sync" | b"async")
            {
                return err(SYNTAX);
            }
            t.flush(name == "flushall");
            ok()
        }
        "persist" => {
            let Some(mut v) = t.get(&a[1]) else {
                return Integer(0);
            };
            if v.expires == 0 {
                return Integer(0);
            }
            v.expires = 0;
            put(t, &a[1], &v, Integer(1))
        }
        "ttl" | "pttl" => {
            let Some(v) = t.look(&t.key(&a[1])) else {
                return Integer(-2);
            };
            if v.expires == 0 {
                return Integer(-1);
            }
            let scale = if name == "ttl" { 1000 } else { 1 };
            Integer(v.expires.wrapping_sub(t.now).wrapping_add(scale / 2) / scale)
        }
        "expire" | "expireat" | "pexpire" | "pexpireat" => expire(t, name, a),
        _ => err("ERR unknown command"),
    }
}
fn expire(t: &mut Tx<'_>, name: &str, a: &[Vec<u8>]) -> Reply {
    let mut options = BTreeSet::new();
    for raw in &a[3..] {
        let opt = raw.to_ascii_lowercase();
        if !matches!(opt.as_slice(), b"nx" | b"xx" | b"gt" | b"lt") {
            return super::resp::argument_error("ERR Unsupported option ", raw, "");
        }
        options.insert(opt);
    }
    let has = |key: &[u8]| options.contains(key);
    if has(b"nx") && options.len() > 1 {
        return err("ERR NX and XX, GT or LT options at the same time are not compatible");
    }
    if has(b"gt") && has(b"lt") {
        return err("ERR GT and LT options at the same time are not compatible");
    }
    let Some(at) = int(&a[2]) else {
        return err(INTEGER);
    };
    let scale = if name.starts_with('p') { 1 } else { 1000 };
    if at > i64::MAX / 2 / scale || at < i64::MIN / 2 / scale {
        return Error(format!("ERR invalid expire time in '{name}' command"));
    }
    let at = (at * scale).wrapping_add(if name.ends_with("at") { 0 } else { t.now });
    let Some(mut v) = t.get(&a[1]) else {
        return Integer(0);
    };
    if has(b"nx") && v.expires != 0
        || has(b"xx") && v.expires == 0
        || has(b"gt") && (v.expires == 0 || at <= v.expires)
        || has(b"lt") && v.expires != 0 && at >= v.expires
    {
        return Integer(0);
    }
    if at <= t.now {
        t.remove(&a[1]);
        return Integer(1);
    }
    v.expires = at;
    put(t, &a[1], &v, Integer(1))
}

fn scan(t: &mut Tx<'_>, a: &[Vec<u8>]) -> Reply {
    let Some(after) = std::str::from_utf8(&a[1])
        .ok()
        .and_then(|s| s.parse::<i64>().ok())
        .filter(|n| *n >= 0)
    else {
        return err("ERR invalid cursor");
    };
    let mut pattern = b"*".as_slice();
    let mut kind = vec![];
    let mut count = 10;
    for pair in a[2..].chunks(2) {
        if pair.len() != 2 {
            return err(SYNTAX);
        }
        match pair[0].to_ascii_lowercase().as_slice() {
            b"match" => pattern = &pair[1],
            b"type" => kind = pair[1].to_ascii_lowercase(),
            b"count" => {
                let Some(n) = int(&pair[1]) else {
                    return err(INTEGER);
                };
                if n < 1 {
                    return err(SYNTAX);
                }
                count = n.min(STORED_KEYS)
            }
            _ => return err(SYNTAX),
        }
    }
    let (mut seen, mut next, mut found) = (0, 0, vec![]);
    let mut matcher = Matcher::new(pattern);
    t.scan(after, count, |tx, id, key, holds| {
        seen += 1;
        next = id;
        if (kind.is_empty() || kind == holds.as_bytes()) && matcher.matches(key, || tx.over()) {
            found.push(Bulk(key.to_vec()))
        }
    });
    if seen < count {
        next = 0
    }
    Array(vec![Bulk(next.to_string().into_bytes()), Array(found)])
}
