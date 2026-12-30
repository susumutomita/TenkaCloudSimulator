//! One declaration drives arity, key enumeration, ACLs and COMMAND INFO.
//! Positions count the command name itself as argument zero.
use super::resp::Reply;
use std::ops::Range;

#[cfg(test)]
mod tests;

pub const SYNTAX: &str = "ERR syntax error";
pub const NOT_INTEGER: &str = "ERR value is not an integer or out of range";
pub const NOT_FLOAT: &str = "ERR value is not a valid float";

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Command {
    pub name: &'static str,
    pub arity: i64,
    pub first: i64,
    pub last: i64,
    pub step: i64,
    pub categories: &'static [&'static str],
    pub direct: bool,
    pub open: bool,
    pub outside: &'static str,
}

impl Command {
    const fn direct(mut self, open: bool) -> Self {
        self.direct = true;
        self.open = open;
        self
    }

    const fn outside(mut self, error: &'static str) -> Self {
        self.outside = error;
        self
    }

    pub fn takes(&self, argc: usize) -> bool {
        let fixed = self.arity.unsigned_abs() as usize;
        argc == fixed || self.arity < 0 && argc > fixed
    }

    pub fn keys<'a>(&self, args: &'a [Vec<u8>]) -> Vec<&'a [u8]> {
        if self.first == 0 {
            return Vec::new();
        }
        let last = if self.last < 0 {
            args.len() as i64 + self.last
        } else {
            self.last
        };
        (self.first..=last)
            .step_by(self.step as usize)
            .filter_map(|i| args.get(i as usize).map(Vec::as_slice))
            .collect()
    }
}

const NONE: [i64; 3] = [0, 0, 0];
const ONE: [i64; 3] = [1, 1, 1];
const ALL: [i64; 3] = [1, -1, 1];

const fn cmd(
    name: &'static str,
    arity: i64,
    [first, last, step]: [i64; 3],
    categories: &'static [&'static str],
) -> Command {
    Command {
        name,
        arity,
        first,
        last,
        step,
        categories,
        direct: false,
        open: false,
        outside: "",
    }
}

pub const COMMANDS: &[Command] = &[
    cmd("acl", -2, NONE, &["slow"]),
    cmd("append", 3, ONE, &["write", "string", "fast"]),
    cmd("auth", -2, NONE, &["fast", "connection"]).direct(true),
    cmd("client", -2, NONE, &["slow", "connection"]),
    cmd("cluster", -2, NONE, &["slow"]),
    cmd("command", -1, NONE, &["slow", "connection"]),
    cmd("dbsize", 1, NONE, &["keyspace", "read", "fast"]),
    cmd("decr", 2, ONE, &["write", "string", "fast"]),
    cmd("decrby", 3, ONE, &["write", "string", "fast"]),
    cmd("del", -2, ALL, &["keyspace", "write", "slow"]),
    cmd("discard", 1, NONE, &["fast", "transaction"]).direct(false),
    cmd("echo", 2, NONE, &["fast", "connection"]),
    cmd("exec", 1, NONE, &["slow", "transaction"]).direct(false),
    cmd("exists", -2, ALL, &["keyspace", "read", "fast"]),
    cmd("expire", -3, ONE, &["keyspace", "write", "fast"]),
    cmd("expireat", -3, ONE, &["keyspace", "write", "fast"]),
    cmd(
        "flushall",
        -1,
        NONE,
        &["keyspace", "write", "slow", "dangerous"],
    ),
    cmd(
        "flushdb",
        -1,
        NONE,
        &["keyspace", "write", "slow", "dangerous"],
    ),
    cmd("get", 2, ONE, &["read", "string", "fast"]),
    cmd("getdel", 2, ONE, &["write", "string", "fast"]),
    cmd("getrange", 4, ONE, &["read", "string", "slow"]),
    cmd("getset", 3, ONE, &["write", "string", "fast"]),
    cmd("hdel", -3, ONE, &["write", "hash", "fast"]),
    cmd("hello", -1, NONE, &["fast", "connection"]).direct(true),
    cmd("hexists", 3, ONE, &["read", "hash", "fast"]),
    cmd("hget", 3, ONE, &["read", "hash", "fast"]),
    cmd("hgetall", 2, ONE, &["read", "hash", "slow"]),
    cmd("hincrby", 4, ONE, &["write", "hash", "fast"]),
    cmd("hkeys", 2, ONE, &["read", "hash", "slow"]),
    cmd("hlen", 2, ONE, &["read", "hash", "fast"]),
    cmd("hmget", -3, ONE, &["read", "hash", "fast"]),
    cmd("hmset", -4, ONE, &["write", "hash", "fast"]),
    cmd("hscan", -3, ONE, &["read", "hash", "slow"]),
    cmd("hset", -4, ONE, &["write", "hash", "fast"]),
    cmd("hsetnx", 4, ONE, &["write", "hash", "fast"]),
    cmd("hvals", 2, ONE, &["read", "hash", "slow"]),
    cmd("incr", 2, ONE, &["write", "string", "fast"]),
    cmd("incrby", 3, ONE, &["write", "string", "fast"]),
    cmd("info", -1, NONE, &["slow", "dangerous"]),
    cmd("keys", 2, NONE, &["keyspace", "read", "slow", "dangerous"]),
    cmd("lindex", 3, ONE, &["read", "list", "slow"]),
    cmd("llen", 2, ONE, &["read", "list", "fast"]),
    cmd("lpop", -2, ONE, &["write", "list", "fast"]),
    cmd("lpush", -3, ONE, &["write", "list", "fast"]),
    cmd("lrange", 4, ONE, &["read", "list", "slow"]),
    cmd("lrem", 4, ONE, &["write", "list", "slow"]),
    cmd("ltrim", 4, ONE, &["write", "list", "slow"]),
    cmd("mget", -2, ALL, &["read", "string", "fast"]),
    cmd("mset", -3, [1, -1, 2], &["write", "string", "slow"]),
    cmd("multi", 1, NONE, &["fast", "transaction"]).outside("ERR MULTI calls can not be nested"),
    cmd("persist", 2, ONE, &["keyspace", "write", "fast"]),
    cmd("pexpire", -3, ONE, &["keyspace", "write", "fast"]),
    cmd("pexpireat", -3, ONE, &["keyspace", "write", "fast"]),
    cmd("ping", -1, NONE, &["fast", "connection"]),
    cmd("psetex", 4, ONE, &["write", "string", "slow"]),
    cmd("pttl", 2, ONE, &["keyspace", "read", "fast"]),
    cmd("quit", -1, NONE, &["fast", "connection"]).direct(true),
    cmd("readonly", 1, NONE, &["fast", "connection"]),
    cmd("readwrite", 1, NONE, &["fast", "connection"]),
    cmd("rename", 3, [1, 2, 1], &["keyspace", "write", "slow"]),
    cmd("rpop", -2, ONE, &["write", "list", "fast"]),
    cmd("rpush", -3, ONE, &["write", "list", "fast"]),
    cmd("sadd", -3, ONE, &["write", "set", "fast"]),
    cmd("scan", -2, NONE, &["keyspace", "read", "slow"]),
    cmd("scard", 2, ONE, &["read", "set", "fast"]),
    cmd("select", 2, NONE, &["fast", "connection"]),
    cmd("set", -3, ONE, &["write", "string", "slow"]),
    cmd("setex", 4, ONE, &["write", "string", "slow"]),
    cmd("setnx", 3, ONE, &["write", "string", "fast"]),
    cmd("sismember", 3, ONE, &["read", "set", "fast"]),
    cmd("smembers", 2, ONE, &["read", "set", "slow"]),
    cmd("srem", -3, ONE, &["write", "set", "fast"]),
    cmd("sscan", -3, ONE, &["read", "set", "slow"]),
    cmd("strlen", 2, ONE, &["read", "string", "fast"]),
    cmd("ttl", 2, ONE, &["keyspace", "read", "fast"]),
    cmd("type", 2, ONE, &["keyspace", "read", "fast"]),
    cmd("unlink", -2, ALL, &["keyspace", "write", "fast"]),
    cmd("unwatch", 1, NONE, &["fast", "transaction"]),
    cmd("watch", -2, ALL, &["fast", "transaction"])
        .outside("ERR WATCH inside MULTI is not allowed"),
    cmd("zadd", -4, ONE, &["write", "sortedset", "fast"]),
    cmd("zcard", 2, ONE, &["read", "sortedset", "fast"]),
    cmd("zcount", 4, ONE, &["read", "sortedset", "fast"]),
    cmd("zincrby", 4, ONE, &["write", "sortedset", "fast"]),
    cmd("zpopmax", -2, ONE, &["write", "sortedset", "fast"]),
    cmd("zpopmin", -2, ONE, &["write", "sortedset", "fast"]),
    cmd("zrange", -4, ONE, &["read", "sortedset", "slow"]),
    cmd("zrangebyscore", -4, ONE, &["read", "sortedset", "slow"]),
    cmd("zrank", 3, ONE, &["read", "sortedset", "fast"]),
    cmd("zrem", -3, ONE, &["write", "sortedset", "fast"]),
    cmd("zrevrange", -4, ONE, &["read", "sortedset", "slow"]),
    cmd("zrevrangebyscore", -4, ONE, &["read", "sortedset", "slow"]),
    cmd("zrevrank", 3, ONE, &["read", "sortedset", "fast"]),
    cmd("zscan", -3, ONE, &["read", "sortedset", "slow"]),
    cmd("zscore", 3, ONE, &["read", "sortedset", "fast"]),
];

/// The session folds the command name before dispatch.
pub fn get(name: &str) -> Option<&'static Command> {
    COMMANDS
        .binary_search_by(|c| c.name.cmp(name))
        .ok()
        .map(|i| &COMMANDS[i])
}

fn info(c: &Command) -> Reply {
    let mut flags = Vec::new();
    let mut categories = Vec::new();
    for &category in c.categories {
        categories.push(Reply::Status(format!("@{category}")));
        let flag = match category {
            "read" => "readonly",
            "write" => "write",
            "fast" => "fast",
            _ => continue,
        };
        flags.push(Reply::Status(flag.to_owned()));
    }
    Reply::Array(vec![
        Reply::Bulk(c.name.as_bytes().to_vec()),
        Reply::Integer(c.arity),
        Reply::Set(flags),
        Reply::Integer(c.first),
        Reply::Integer(c.last),
        Reply::Integer(c.step),
        Reply::Set(categories),
        Reply::Set(vec![]),
        Reply::Set(vec![]),
        Reply::Array(vec![]),
    ])
}

pub(super) fn lower(bytes: &[u8]) -> String {
    bytes
        .utf8_chunks()
        .flat_map(|chunk| {
            chunk
                .valid()
                .chars()
                .chain(chunk.invalid().iter().map(|_| char::REPLACEMENT_CHARACTER))
        })
        .map(|c| c.to_lowercase().next().unwrap_or(c))
        .collect()
}

pub fn list(args: &[Vec<u8>]) -> Reply {
    if let Some(sub) = args.get(1) {
        match lower(sub).as_str() {
            "count" if args.len() == 2 => return Reply::Integer(COMMANDS.len() as i64),
            "info" if args.len() > 2 => {
                return Reply::Array(
                    args[2..]
                        .iter()
                        .map(|name| get(&lower(name)).map_or(Reply::NoneArray, info))
                        .collect(),
                );
            }
            "info" => {}
            _ => {
                return Reply::Error(
                    "ERR the simulator serves COMMAND, COMMAND COUNT and COMMAND INFO".into(),
                );
            }
        }
    }
    Reply::Array(COMMANDS.iter().map(info).collect())
}

pub fn arity(args: &[Vec<u8>]) -> Reply {
    let name = args.first().map_or_else(String::new, |v| lower(v));
    Reply::Error(format!(
        "ERR wrong number of arguments for '{name}' command"
    ))
}

pub fn int(text: &[u8]) -> Option<i64> {
    let n = std::str::from_utf8(text).ok()?.parse::<i64>().ok()?;
    (n.to_string().as_bytes() == text).then_some(n)
}

/// Convert a nonnegative count after checking the command's lower bound.
pub fn size(n: i64) -> usize {
    n.clamp(0, i64::from(i32::MAX)) as usize
}

/// Inclusive Redis endpoints count from the end when negative.
pub fn range(start: &[u8], stop: &[u8], n: usize) -> Result<Range<usize>, Reply> {
    let (Some(mut from), Some(mut to)) = (int(start), int(stop)) else {
        return Err(Reply::Error(NOT_INTEGER.into()));
    };
    let len = n as i64;
    if from < 0 {
        from = (from + len).max(0);
    }
    if to < 0 {
        to += len;
    }
    to = to.min(len - 1);
    Ok(if from > to {
        0..0
    } else {
        size(from)..size(to) + 1
    })
}

pub fn sum(text: Option<&[u8]>, by: i64, invalid: &str) -> Result<i64, Reply> {
    let n = match text {
        Some(bytes) => int(bytes).ok_or_else(|| Reply::Error(invalid.into()))?,
        None => 0,
    };
    n.checked_add(by)
        .ok_or_else(|| Reply::Error("ERR increment or decrement would overflow".into()))
}

pub fn float(text: &[u8]) -> Option<f64> {
    match lower(text).as_str() {
        "inf" | "+inf" | "infinity" | "+infinity" => return Some(f64::INFINITY),
        "-inf" | "-infinity" => return Some(f64::NEG_INFINITY),
        _ => {}
    }
    // Rust decimal syntax excludes Go's optional separators and hex floats.
    let f = std::str::from_utf8(text).ok()?.parse::<f64>().ok()?;
    f.is_finite().then_some(f)
}
