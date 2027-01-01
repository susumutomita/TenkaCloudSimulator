//! Score order uses byte order to break ties, including signed zero.
use super::*;

pub(super) fn ranked(v: &Value, reverse: bool) -> Vec<(Vec<u8>, f64)> {
    let mut items: Vec<_> = v.scores.iter().map(|(m, &s)| (m.clone(), s)).collect();
    // The BTreeMap already visits members in byte order. Keep ties stable.
    items.sort_by(|a, b| {
        a.1.partial_cmp(&b.1)
            .unwrap_or_else(|| b.1.is_nan().cmp(&a.1.is_nan()))
    });
    if reverse {
        items.reverse()
    }
    items
}
pub(super) fn run(v: &mut Value, name: &str, a: &Args) -> Outcome {
    let reply = match name {
        "zadd" | "zincrby" => return add(v, a, name == "zincrby"),
        "zrem" => {
            let n = v.scores.len();
            for member in &a[2..] {
                v.scores.remove(member);
            }
            let removed = n - v.scores.len();
            (Integer(removed as i64), removed != 0)
        }
        "zcard" => (Integer(v.scores.len() as i64), false),
        "zscore" => (v.scores.get(&a[2]).copied().map_or(Null, Float), false),
        "zrank" | "zrevrank" => {
            let order = ranked(v, name == "zrevrank");
            let index = order.iter().position(|(member, _)| member == &a[2]);
            (index.map_or(Null, |i| Integer(i as i64)), false)
        }
        "zcount" => {
            let within = between(&a[2], &a[3])?;
            (
                Integer(v.scores.values().filter(|&&s| within(s)).count() as i64),
                false,
            )
        }
        "zrange" | "zrangebyscore" | "zrevrange" | "zrevrangebyscore" => {
            return score_range(v, name, a);
        }
        "zpopmin" | "zpopmax" => {
            let count = pop_count(a)?;
            let mut taken = ranked(v, name == "zpopmax");
            taken.truncate(count);
            if taken.is_empty() {
                return Ok((Array(vec![]), false));
            }
            for (member, _) in &taken {
                v.scores.remove(member);
            }
            if a.len() == 2 {
                let (member, score) = taken.pop().expect("nonempty pop");
                (Array(vec![Bulk(member), Float(score)]), true)
            } else {
                (Scores(taken), true)
            }
        }
        _ => return Err(err(SYNTAX)),
    };
    Ok(reply)
}

fn between(low: &[u8], high: &[u8]) -> Result<impl Fn(f64) -> bool, Reply> {
    fn bound(text: &[u8]) -> Result<(f64, bool), Reply> {
        let open = text.strip_prefix(b"(");
        let score =
            float(open.unwrap_or(text)).ok_or_else(|| err("ERR min or max is not a float"))?;
        Ok((score, open.is_some()))
    }
    let (lo, lo_open) = bound(low)?;
    let (hi, hi_open) = bound(high)?;
    Ok(move |score| {
        (score > lo || score == lo && !lo_open) && (score < hi || score == hi && !hi_open)
    })
}

fn score_range(v: &Value, name: &str, a: &Args) -> Outcome {
    let modern = name == "zrange";
    let mut by_score = name.ends_with("byscore");
    let mut reverse = name.starts_with("zrev");
    let mut scores = false;
    let (mut offset, mut count) = (0, -1);
    let mut opts = a[4..].iter();
    while let Some(opt) = opts.next() {
        match opt.to_ascii_lowercase().as_slice() {
            b"withscores" => scores = true,
            b"byscore" if modern => by_score = true,
            b"rev" if modern => reverse = true,
            b"limit" if opts.len() >= 2 => {
                offset = int(opts.next().unwrap()).ok_or_else(|| err(NOT_INTEGER))?;
                count = int(opts.next().unwrap()).ok_or_else(|| err(NOT_INTEGER))?;
            }
            _ => return Err(err(SYNTAX)),
        }
    }
    if count != -1 && !by_score {
        return Err(err(
            "ERR syntax error, LIMIT is only supported in combination with either BYSCORE or BYLEX",
        ));
    }
    let mut order = ranked(v, reverse);
    if by_score {
        let within = if reverse {
            between(&a[3], &a[2])?
        } else {
            between(&a[2], &a[3])?
        };
        order.retain(|(_, s)| within(*s));
        let start = if offset < 0 {
            order.len()
        } else {
            size(offset).min(order.len())
        };
        order.drain(..start);
        if count >= 0 {
            order.truncate(size(count))
        }
    } else {
        let part = range(&a[2], &a[3], order.len())?;
        order.truncate(part.end);
        order.drain(..part.start);
    }
    let result = if scores {
        Scores(order)
    } else {
        Array(order.into_iter().map(|(m, _)| Bulk(m)).collect())
    };
    Ok((result, false))
}

#[derive(Default)]
struct Options {
    nx: bool,
    xx: bool,
    gt: bool,
    lt: bool,
    ch: bool,
    incr: bool,
}
fn add(v: &mut Value, a: &Args, increment: bool) -> Outcome {
    let mut flags = Options {
        incr: increment,
        ..Default::default()
    };
    let mut pairs = &a[2..];
    while let Some(option) = pairs.first() {
        match option.to_ascii_lowercase().as_slice() {
            b"nx" => flags.nx = true,
            b"xx" => flags.xx = true,
            b"gt" => flags.gt = true,
            b"lt" => flags.lt = true,
            b"ch" => flags.ch = true,
            b"incr" => flags.incr = true,
            _ => break,
        }
        pairs = &pairs[1..];
    }
    if pairs.is_empty() || !pairs.len().is_multiple_of(2) {
        return Err(err(SYNTAX));
    }
    if flags.nx && (flags.xx || flags.gt || flags.lt) || flags.gt && flags.lt {
        return Err(err(
            "ERR GT, LT, and/or NX options at the same time are not compatible",
        ));
    }
    if flags.incr && pairs.len() > 2 {
        return Err(err(
            "ERR INCR option supports a single increment-element pair",
        ));
    }
    let (mut added, mut changed, mut result) = (0, 0, Null);
    for pair in pairs.as_chunks::<2>().0 {
        let mut score = float(&pair[0]).ok_or_else(|| err(NOT_FLOAT))?;
        let member = &pair[1];
        let before = v.scores.get(member).copied();
        if flags.incr {
            score += before.unwrap_or(0.);
            if score.is_nan() {
                return Err(err("ERR resulting score is not a number (NaN)"));
            }
        }
        if let Some(old) = before {
            if flags.nx || flags.gt && score <= old || flags.lt && score >= old {
                continue;
            }
        } else if flags.xx {
            continue;
        }
        result = Float(score);
        v.scores.insert(member.clone(), score);
        added += i64::from(before.is_none());
        changed += i64::from(before != Some(score));
    }
    let result = if flags.incr {
        result
    } else if flags.ch {
        Integer(changed)
    } else {
        Integer(added)
    };
    Ok((result, changed > 0))
}
