use super::{Catalog, Entity, Error, Event, INVALID, Kind, Result, digest, encoded};
use serde_json::{Value, json};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(super) struct Filter<'a>(&'a Value);
const TIMES: [&str; 3] = ["startTimes", "endTimes", "lastUpdatedTimes"];
impl<'a> Filter<'a> {
    pub fn new(input: Option<&'a Value>) -> Result<Self> {
        let Some(input) = input else {
            return Ok(Self(&Value::Null));
        };
        for (key, val) in input.as_object().ok_or(INVALID)? {
            let values = val.as_array().ok_or(INVALID)?;
            if TIMES.contains(&key.as_str()) {
                for range in values {
                    let fields = range.as_object().ok_or(INVALID)?;
                    if fields.is_empty()
                        || fields
                            .iter()
                            .any(|(k, v)| !matches!(k.as_str(), "from" | "to") || !v.is_number())
                    {
                        return Err(INVALID);
                    }
                }
            } else if (key == "tags" && !values.is_empty())
                || !matches!(
                    key.as_str(),
                    "tags"
                        | "actionabilities"
                        | "availabilityZones"
                        | "entityArns"
                        | "entityValues"
                        | "eventArns"
                        | "eventStatusCodes"
                        | "eventTypeCategories"
                        | "eventTypeCodes"
                        | "personas"
                        | "regions"
                        | "services"
                        | "statusCodes"
                )
                || values.iter().any(|v| !v.is_string())
            {
                return Err(INVALID);
            }
        }
        Ok(Self(input))
    }
    fn has(&self, key: &str, value: &str) -> bool {
        self.0
            .get(key)
            .is_none_or(|a| a.as_array().is_some_and(|vs| vs.iter().any(|v| v == value)))
    }
    fn range(&self, key: &str, millis: Option<i64>) -> bool {
        let Some(ranges) = self.0[key].as_array() else {
            return true;
        };
        let Some(ms) = millis else { return false };
        let t = ms as f64 / 1000.;
        ranges.iter().any(|r| {
            r["from"].as_f64().is_none_or(|from| from <= t)
                && r["to"].as_f64().is_none_or(|to| to >= t)
        })
    }
    pub fn kind(&self, k: &Kind) -> bool {
        self.has("services", &k.service)
            && self.has("eventTypeCodes", &k.code)
            && self.has("eventTypeCategories", &k.category)
            && self.has("actionabilities", &k.actionability)
            && (self.0.get("personas").is_none()
                || k.personas.iter().any(|p| self.has("personas", p)))
    }
    fn identifies(&self, e: &Entity) -> bool {
        self.has("entityArns", &e.arn) && self.has("entityValues", &e.entity_value)
    }
    pub fn entity(&self, e: &Entity) -> bool {
        self.identifies(e)
            && self.has("statusCodes", &e.status_code)
            && self.range("lastUpdatedTimes", Some(e.updated))
    }
    pub fn event(&self, e: &Event, k: &Kind, account: &str, now: i64) -> bool {
        self.kind(k)
            && self.has("eventArns", &e.arn)
            && self.has("regions", &e.region)
            && self.has("availabilityZones", &e.availability_zone)
            && self.has("eventStatusCodes", e.status(now))
            && self.range("startTimes", Some(e.start))
            && self.range("endTimes", e.end)
            && self.range("lastUpdatedTimes", Some(e.last(now)))
            && ((self.0.get("entityArns").is_none() && self.0.get("entityValues").is_none())
                || e.affected(account).any(|ent| self.identifies(ent)))
    }
}

// Go's stored form spells time-range boundaries in UTC before fingerprinting.
fn scope(input: &Value) -> Result<String> {
    let mut fields = input.as_object().ok_or(INVALID)?.clone();
    fields.remove("nextToken");
    fields.remove("maxResults");
    if let Some(filter) = fields.get_mut("filter") {
        for key in TIMES {
            if let Some(ranges) = filter.get_mut(key).and_then(Value::as_array_mut) {
                for r in ranges {
                    for value in r.as_object_mut().ok_or(INVALID)?.values_mut() {
                        let nanos = (value.as_f64().ok_or(INVALID)? * 1e9).round() as i128;
                        let utc = OffsetDateTime::from_unix_timestamp_nanos(nanos)
                            .map_err(|_| INVALID)?;
                        *value = json!(utc.format(&Rfc3339).map_err(|_| INVALID)?);
                    }
                }
            }
        }
    }
    Ok(digest(&encoded(&fields)?, 32))
}
pub(super) fn page(
    catalog: &Catalog,
    op: &str,
    input: &Value,
    member: &str,
    items: Vec<Value>,
) -> Result<Value> {
    let limit = match input.get("maxResults") {
        Some(n) => n
            .as_u64()
            .filter(|n| (10..=100).contains(n))
            .ok_or(INVALID)? as usize,
        None if op == "DescribeEventTypes" => 30,
        None => 100,
    };
    let prefix = digest(&format!("{op}\0\0{}{}", scope(input)?, catalog.digest()), 8);
    let start = if let Some(t) = input.get("nextToken") {
        let suffix = t
            .as_str()
            .and_then(|s| s.strip_prefix(&prefix))
            .ok_or(Error::InvalidPaginationToken)?;
        let offset =
            usize::from_str_radix(suffix, 16).map_err(|_| Error::InvalidPaginationToken)?;
        if offset > items.len() || suffix != format!("{offset:016x}") {
            return Err(Error::InvalidPaginationToken);
        }
        offset
    } else {
        0
    };
    let end = (start + limit).min(items.len());
    let mut out = json!({member:&items[start..end]});
    if end < items.len() {
        out["nextToken"] = json!(format!("{prefix}{end:016x}"))
    }
    Ok(out)
}
