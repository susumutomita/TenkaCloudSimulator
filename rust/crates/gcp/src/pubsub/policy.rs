//! Subscription delivery settings. Durations retain nanosecond precision until
//! the scheduler adds the backoff to a millisecond timestamp.
use super::*;
use Shape::*;
use tenka_sim_rules::gcp::rest::mask::{Field, Message, merge};

pub(super) const FIELDS: &[(&str, Shape<'static>)] = &[
    ("name", Text),
    ("topic", Text),
    ("ackDeadlineSeconds", Integer),
    ("retainAckedMessages", Boolean),
    ("messageRetentionDuration", Text),
    ("pushConfig", Object(&[])),
    ("filter", Text),
    ("enableMessageOrdering", Boolean),
    ("enableExactlyOnceDelivery", Boolean),
    (
        "retryPolicy",
        Object(&[("minimumBackoff", Text), ("maximumBackoff", Text)]),
    ),
    (
        "deadLetterPolicy",
        Object(&[("deadLetterTopic", Text), ("maxDeliveryAttempts", Integer)]),
    ),
];
const SECOND: i64 = 1_000_000_000;
fn nanos(v: &Value, default: i64) -> Result<i64> {
    if v.is_null() {
        return Ok(default * SECOND);
    }
    let raw = v
        .as_str()
        .and_then(|s| s.strip_suffix('s'))
        .ok_or(INVALID)?;
    let text = raw.strip_prefix('-').unwrap_or(raw);
    let (whole, frac) = text.split_once('.').unwrap_or((text, "0"));
    if !(1..=12).contains(&whole.len())
        || !(1..=9).contains(&frac.len())
        || !whole
            .bytes()
            .chain(frac.bytes())
            .all(|b| b.is_ascii_digit())
    {
        return Err(INVALID);
    }
    let seconds = whole.parse::<i64>().map_err(|_| INVALID)?;
    if seconds > 600 {
        return Err(INVALID);
    }
    let n = seconds * SECOND
        + frac.parse::<i64>().map_err(|_| INVALID)? * 10i64.pow(9 - frac.len() as u32);
    if n > 600 * SECOND || raw.starts_with('-') && n != 0 {
        return Err(INVALID);
    }
    Ok(n)
}
fn format_duration(n: i64) -> String {
    let mut s = format!("{}.{:09}", n / SECOND, n % SECOND);
    while s.ends_with("000") {
        s.truncate(s.len() - 3);
    }
    format!("{}s", s.trim_end_matches('.'))
}
pub(super) struct Policy {
    retry: Option<(i64, i64)>,
    pub dead: Option<(String, i64)>,
    pub exact: bool,
}
impl Policy {
    pub fn parse(v: &Value) -> Result<Self> {
        let exact = v["enableExactlyOnceDelivery"] == true;
        if exact && v["enableMessageOrdering"] == true {
            return Err(INVALID);
        }
        let r = &v["retryPolicy"];
        let retry = if r.is_null() {
            None
        } else {
            let min = nanos(&r["minimumBackoff"], 10)?;
            let max = nanos(&r["maximumBackoff"], 600)?;
            if min > max {
                return Err(INVALID);
            }
            Some((min, max))
        };
        let d = &v["deadLetterPolicy"];
        let dead = if d.is_null() {
            None
        } else {
            let name = d["deadLetterTopic"]
                .as_str()
                .and_then(|v| v.strip_prefix(&resource("topics", "")))
                .filter(|v| valid_id("topics", v))
                .ok_or(INVALID)?;
            let limit = match d["maxDeliveryAttempts"].as_i64().unwrap_or(0) {
                0 => 5,
                n @ 5..=100 => n,
                _ => return Err(INVALID),
            };
            Some((name.to_owned(), limit))
        };
        Ok(Self { exact, retry, dead })
    }
    pub fn check(&self, tx: &Transaction<'_>, source: i64, previous: Option<&Self>) -> Result<()> {
        if let Some((id, _)) = &self.dead
            && previous
                .and_then(|p| p.dead.as_ref())
                .is_none_or(|(old, _)| old != id)
            && topic(tx, id)? == source
        {
            return Err(INVALID);
        }
        Ok(())
    }
    pub fn deadline(&self, v: &Value) -> Result<i64> {
        let seconds = v["ackDeadlineSeconds"].as_i64().unwrap_or(0);
        if seconds == 0 && self.exact {
            return Ok(60);
        }
        deadline(seconds).ok_or(Error(
            400,
            "INVALID_ARGUMENT",
            "Subscription.ackDeadlineSeconds must be from 10 to 600.",
        ))
    }
    pub fn delay(&self, failures: i64) -> i64 {
        let Some((min, max)) = self.retry else {
            return 0;
        };
        // Even 1 ns exceeds the largest allowed backoff after 40 doublings.
        let ns = (i128::from(min) << (failures - 1).clamp(0, 40)).min(i128::from(max));
        (ns / 1_000_000) as i64
    }
    pub fn write(&self, v: &mut Value) {
        if self.exact {
            v["enableExactlyOnceDelivery"] = json!(true)
        }
        if let Some((min, max)) = self.retry {
            v["retryPolicy"] =
                json!({"minimumBackoff":format_duration(min),"maximumBackoff":format_duration(max)})
        }
        if let Some((id, limit)) = &self.dead {
            v["deadLetterPolicy"] =
                json!({"deadLetterTopic":resource("topics",id),"maxDeliveryAttempts":limit})
        }
    }
}

fn fields(v: &Value) -> Message<Value> {
    v.as_object()
        .into_iter()
        .flatten()
        .filter(|(_, v)| !v.is_null())
        .map(|(key, v)| {
            let field = match v.as_object() {
                Some(map) => {
                    Field::Message(map.iter().map(|(k, v)| (k.clone(), v.clone())).collect())
                }
                None => Field::Value(v.clone()),
            };
            (key.clone(), field)
        })
        .collect()
}
pub(super) fn patch(tx: &Transaction<'_>, q: &Checked<'_>, id: &str, now: i64) -> Result<Value> {
    let body = object(q, &[("subscription", Object(FIELDS)), ("updateMask", Text)])?;
    let given = &body["subscription"];
    let s = subscription(tx, id)?;
    if given["name"]
        .as_str()
        .is_some_and(|n| !n.is_empty() && n != resource("subscriptions", id))
    {
        return Err(SUBSCRIPTION_NAME);
    }
    let mut stored = json!({"ackDeadlineSeconds":s.deadline,"enableMessageOrdering":s.ordered});
    s.policy.write(&mut stored);
    let merged = merge(
        body["updateMask"].as_str().ok_or(INVALID)?,
        &[
            ("ackDeadlineSeconds", &[]),
            ("enableExactlyOnceDelivery", &[]),
            ("retryPolicy", &["minimumBackoff", "maximumBackoff"]),
            (
                "deadLetterPolicy",
                &["deadLetterTopic", "maxDeliveryAttempts"],
            ),
        ],
        &fields(&stored),
        &fields(given),
    )
    .map_err(|_| INVALID)?;
    let mut v = json!({});
    for (key, field) in merged {
        v[key] = match field {
            Field::Value(x) => x,
            Field::Message(map) => json!(map),
        };
    }
    let policy = Policy::parse(&v)?;
    policy.check(tx, s.topic, Some(&s.policy))?;
    let doc = spec(
        policy.deadline(&v)?,
        s.retention,
        s.retain,
        &s.filter,
        s.ordered,
        &policy,
    );
    one(tx.execute(
        "UPDATE gcp_pubsub_subscriptions SET spec=?, expires=? WHERE seq=?",
        params![doc.to_string(), now + EXPIRY_MS, s.seq],
    )?)?;
    describe(tx, "subscriptions", id)
}
