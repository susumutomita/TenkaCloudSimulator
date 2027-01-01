//! A command receives one typed snapshot after arity and ACL checks.
//! Publish it at most once and only after all arguments succeeded.
use super::{
    access::Matcher,
    command::{NOT_FLOAT, NOT_INTEGER, SYNTAX, arity, float, int, range, size, sum},
    resp::{
        MAX_REPLY,
        Reply::{self, *},
        number,
    },
    store::{self, Tx, Value},
    strings::{err, ok, put},
};
mod scores;
#[cfg(test)]
mod tests;

type Args = [Vec<u8>];
type Outcome = Result<(Reply, bool), Reply>;

pub fn run(t: &mut Tx<'_>, name: &str, a: &Args) -> Reply {
    let kind = match name.as_bytes().first() {
        Some(b'l' | b'r') => "list",
        Some(b'h') => "hash",
        Some(b's') => "set",
        Some(b'z') => "zset",
        _ => return err(SYNTAX),
    };
    let mut v = match t.typed(&a[1], kind) {
        Ok(v) => v,
        Err(e) => return err(e),
    };
    // Go aliases the stored field across duplicate requests. Check the
    // payload before cloning anything. The writer also charges RESP framing.
    if name == "hmget" && oversized(&v, &a[2..]) {
        t.fail(store::Error::Reply);
        return Null;
    }
    match execute(&mut v, name, a, || t.over()) {
        Ok((reply, true)) => put(t, &a[1], &v, reply),
        Ok((reply, false)) | Err(reply) => reply,
    }
}
fn oversized(v: &Value, fields: &Args) -> bool {
    let mut left = MAX_REPLY;
    for key in fields {
        if let Some(bytes) = v.hash.get(key) {
            let Some(next) = left.checked_sub(bytes.len()) else {
                return true;
            };
            left = next;
        }
    }
    false
}

fn execute(v: &mut Value, name: &str, a: &Args, over: impl FnMut() -> bool) -> Outcome {
    match name {
        "hscan" | "sscan" | "zscan" => scan(v, name, a, over),
        _ if name.starts_with('z') => scores::run(v, name, a),
        _ if name.starts_with(['l', 'r']) => list(v, name, a),
        _ => fields(v, name, a),
    }
}
fn pop_count(a: &Args) -> Result<usize, Reply> {
    if a.len() == 2 {
        return Ok(1);
    }
    int(&a[2])
        .filter(|&n| n >= 0 && a.len() == 3)
        .map(size)
        .ok_or_else(|| err("ERR value is out of range, must be positive"))
}

fn list(v: &mut Value, name: &str, a: &Args) -> Outcome {
    let list = &mut v.list;
    let n = list.len();
    let reply = match name {
        "lpush" | "rpush" => {
            if name == "lpush" {
                list.splice(..0, a[2..].iter().rev().cloned());
            } else {
                list.extend_from_slice(&a[2..])
            }
            (Integer(list.len() as i64), true)
        }
        "lpop" | "rpop" => {
            let count = pop_count(a)?.min(n);
            if !v.stored {
                return Ok((if a.len() == 3 { NoneArray } else { Null }, false));
            }
            let mut taken: Vec<_> = if name == "lpop" {
                list.drain(..count).map(Bulk).collect()
            } else {
                list.drain(n - count..).rev().map(Bulk).collect()
            };
            let result = if a.len() == 2 {
                taken.pop().unwrap_or(Null)
            } else {
                Array(taken)
            };
            (result, true)
        }
        "llen" => (Integer(n as i64), false),
        "lrange" | "ltrim" => {
            let part = range(&a[2], &a[3], n)?;
            if name == "lrange" {
                (Array(list.drain(part).map(Bulk).collect()), false)
            } else {
                list.truncate(part.end);
                list.drain(..part.start);
                (ok(), true)
            }
        }
        "lindex" => {
            let mut index = int(&a[2]).ok_or_else(|| err(NOT_INTEGER))?;
            if index < 0 {
                index += n as i64
            }
            let item = usize::try_from(index)
                .ok()
                .and_then(|i| list.get(i))
                .cloned()
                .map_or(Null, Bulk);
            (item, false)
        }
        "lrem" => {
            let count = int(&a[2])
                .filter(|&n| n != i64::MIN)
                .ok_or_else(|| err(NOT_INTEGER))?;
            let mut left = count.unsigned_abs();
            if count < 0 {
                list.reverse()
            }
            list.retain(|item| {
                if item != &a[3] || (count != 0 && left == 0) {
                    return true;
                }
                left = left.saturating_sub(1);
                false
            });
            if count < 0 {
                list.reverse()
            }
            let removed = n - list.len();
            (Integer(removed as i64), removed != 0)
        }
        _ => return Err(err(SYNTAX)),
    };
    Ok(reply)
}

fn fields(v: &mut Value, name: &str, a: &Args) -> Outcome {
    let hash = &mut v.hash;
    let before = hash.len();
    let field = |key: &Vec<u8>| hash.get(key).cloned().map_or(Null, Bulk);
    let reply = match name {
        "hset" | "hmset" => {
            if !a.len().is_multiple_of(2) {
                return Err(arity(a));
            }
            for pair in a[2..].as_chunks::<2>().0 {
                hash.insert(pair[0].clone(), pair[1].clone());
            }
            let result = if name == "hmset" {
                ok()
            } else {
                Integer((hash.len() - before) as i64)
            };
            (result, true)
        }
        "hsetnx" => {
            if hash.contains_key(&a[2]) {
                return Ok((Integer(0), false));
            }
            hash.insert(a[2].clone(), a[3].clone());
            (Integer(1), true)
        }
        "hget" => (field(&a[2]), false),
        "hmget" => (Array(a[2..].iter().map(field).collect()), false),
        "hgetall" => (
            Map(hash
                .iter()
                .flat_map(|(k, val)| [Bulk(k.clone()), Bulk(val.clone())])
                .collect()),
            false,
        ),
        "hkeys" => (Array(hash.keys().cloned().map(Bulk).collect()), false),
        "hvals" => (Array(hash.values().cloned().map(Bulk).collect()), false),
        "hlen" | "scard" => (Integer(before as i64), false),
        "hexists" | "sismember" => (Integer(i64::from(hash.contains_key(&a[2]))), false),
        "srem" | "hdel" => {
            for member in &a[2..] {
                hash.remove(member);
            }
            (Integer((before - hash.len()) as i64), before != hash.len())
        }
        "hincrby" => {
            let by = int(&a[3]).ok_or_else(|| err(NOT_INTEGER))?;
            let value = sum(
                hash.get(&a[2]).map(Vec::as_slice),
                by,
                "ERR hash value is not an integer",
            )?;
            hash.insert(a[2].clone(), value.to_string().into_bytes());
            (Integer(value), true)
        }
        "sadd" => {
            for member in &a[2..] {
                hash.insert(member.clone(), vec![]);
            }
            (Integer((hash.len() - before) as i64), before != hash.len())
        }
        "smembers" => (Set(hash.keys().cloned().map(Bulk).collect()), false),
        _ => return Err(err(SYNTAX)),
    };
    Ok(reply)
}

fn scan(v: &Value, name: &str, a: &Args, mut over: impl FnMut() -> bool) -> Outcome {
    let mut pattern: &[u8] = b"*";
    for pair in a[3..].chunks(2) {
        let [option, value] = pair else {
            return Err(err(SYNTAX));
        };
        match option.to_ascii_lowercase().as_slice() {
            b"match" => pattern = value,
            b"count" => {
                if int(value).ok_or_else(|| err(NOT_INTEGER))? < 1 {
                    return Err(err(SYNTAX));
                }
            }
            _ => return Err(err(SYNTAX)),
        }
    }
    if a[2] != b"0" {
        return Err(err("ERR invalid cursor"));
    }
    let mut matcher = Matcher::new(pattern);
    let mut items = vec![];
    if name == "zscan" {
        for (member, score) in scores::ranked(v, false) {
            if matcher.matches(&member, &mut over) {
                items.push(Bulk(member));
                items.push(Bulk(number(score).into_bytes()));
            }
        }
    } else {
        for (member, value) in &v.hash {
            if matcher.matches(member, &mut over) {
                items.push(Bulk(member.clone()));
                if name == "hscan" {
                    items.push(Bulk(value.clone()))
                }
            }
        }
    }
    Ok((Array(vec![Bulk(b"0".to_vec()), Array(items)]), false))
}
