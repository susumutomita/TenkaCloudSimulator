//! CloudWatch Logs JSON validation in gateway order. Walk every value before
//! checking field types, including fields the selected operation will refuse.
use super::{Error, Result};
use crate::parameters::wire::{Fields, normalize};
use serde::{
    Deserialize,
    de::{self, DeserializeSeed, MapAccess, SeqAccess, Visitor},
};
use serde_json::value::RawValue;
use std::{collections::BTreeSet, fmt};
use tenka_sim_rules::logs::{valid_group, valid_stream};

#[derive(Debug, Default)]
pub(super) struct Input {
    pub log_group_name: String,
    pub log_group_name_prefix: String,
    pub log_group_class: String,
    pub log_stream_name: String,
    pub log_stream_name_prefix: String,
    pub log_events: Vec<InputEvent>,
    pub sequence_token: String,
    pub next_token: String,
    pub limit: Option<i64>,
    pub start_time: Option<i64>,
    pub end_time: Option<i64>,
    pub start_from_head: bool,
    pub descending: bool,
    pub order_by: String,
    pub unmask: bool,
    pub retention_in_days: Option<i64>,
}

#[derive(Debug, Default)]
pub(super) struct InputEvent {
    pub timestamp: i64,
    pub message: String,
}

pub(super) fn fields(op: &str) -> Option<&'static [&'static str]> {
    Some(match op {
        "CreateLogGroup" => &["logGroupName", "logGroupClass"],
        "DescribeLogGroups" => &["logGroupNamePrefix", "logGroupClass", "nextToken", "limit"],
        "DeleteLogGroup" | "DeleteRetentionPolicy" => &["logGroupName"],
        "PutRetentionPolicy" => &["logGroupName", "retentionInDays"],
        "CreateLogStream" | "DeleteLogStream" => &["logGroupName", "logStreamName"],
        "DescribeLogStreams" => &[
            "logGroupName",
            "logStreamNamePrefix",
            "orderBy",
            "descending",
            "nextToken",
            "limit",
        ],
        "PutLogEvents" => &[
            "logGroupName",
            "logStreamName",
            "logEvents",
            "sequenceToken",
        ],
        "GetLogEvents" => &[
            "logGroupName",
            "logStreamName",
            "startTime",
            "endTime",
            "startFromHead",
            "nextToken",
            "limit",
            "unmask",
        ],
        _ => return None,
    })
}

struct Unique(u8);
type Parsed<T, E> = std::result::Result<T, E>;
impl<'de> DeserializeSeed<'de> for Unique {
    type Value = ();
    fn deserialize<D: de::Deserializer<'de>>(self, decoder: D) -> Parsed<(), D::Error> {
        if self.0 > 32 {
            return Err(de::Error::custom("nesting"));
        }
        decoder.deserialize_any(self)
    }
}

impl<'de> Visitor<'de> for Unique {
    type Value = ();
    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("a non-null JSON value")
    }
    fn visit_str<E>(self, _: &str) -> Parsed<(), E> {
        Ok(())
    }
    fn visit_bool<E>(self, _: bool) -> Parsed<(), E> {
        Ok(())
    }
    fn visit_i64<E>(self, _: i64) -> Parsed<(), E> {
        Ok(())
    }
    fn visit_u64<E>(self, _: u64) -> Parsed<(), E> {
        Ok(())
    }
    fn visit_f64<E>(self, _: f64) -> Parsed<(), E> {
        Ok(())
    }
    fn visit_seq<S: SeqAccess<'de>>(self, mut seq: S) -> Parsed<(), S::Error> {
        while seq.next_element_seed(Unique(self.0 + 1))?.is_some() {}
        Ok(())
    }
    fn visit_map<M: MapAccess<'de>>(self, mut map: M) -> Parsed<(), M::Error> {
        let mut names = BTreeSet::new();
        while let Some(name) = map.next_key::<String>()? {
            if !names.insert(name) {
                return Err(de::Error::custom("duplicate field"));
            }
            map.next_value_seed(Unique(self.0 + 1))?;
        }
        Ok(())
    }
}

const TYPE: &str = "Invalid request object or field type.";
fn typed<'a, T: Deserialize<'a>>(value: &'a RawValue) -> Result<T> {
    serde_json::from_str(value.get()).map_err(|_| Error::invalid(TYPE))
}

fn integer(value: &RawValue) -> Result<i64> {
    // Parse the original JSON token. Go accepts -0 but not 0.0 or 0e0.
    value.get().parse().map_err(|_| Error::invalid(TYPE))
}

// encoding/json folds struct field names for type checks. The subsequent
// operation allowlist and event member check both use exact spellings.
fn folded(name: &str) -> String {
    name.replace('ſ', "s")
        .replace('K', "k")
        .to_ascii_lowercase()
}

fn events(raw: &RawValue, input: &mut Input) -> Result<bool> {
    let mut exact = true;
    for Fields(row) in typed::<Vec<Fields<'_>>>(raw)? {
        let mut event = InputEvent::default();
        exact &= row.len() == 2;
        for (name, v) in row {
            exact &= matches!(name.as_str(), "timestamp" | "message");
            match folded(&name).as_str() {
                "timestamp" => event.timestamp = integer(v)?,
                "message" => event.message = typed(v)?,
                _ => {}
            }
        }
        input.log_events.push(event);
    }
    Ok(exact)
}

pub(super) fn decode(op: &str, bytes: &[u8]) -> Result<Input> {
    let allowed = fields(op).ok_or_else(|| {
        Error(
            "UnknownOperationException",
            "This CloudWatch Logs operation is not implemented.".into(),
        )
    })?;
    if bytes.len() > tenka_sim_rules::logs::LIMIT {
        return Err(Error::invalid(
            "Request JSON exceeds the 8 MiB simulator transport limit.",
        ));
    }
    if std::str::from_utf8(bytes).is_err() {
        return Err(Error::invalid("Request JSON must be UTF-8."));
    }
    let data = normalize(bytes);
    let mut decoder = serde_json::Deserializer::from_slice(&data);
    Unique(0)
        .deserialize(&mut decoder)
        .map_err(|_| Error::invalid("Expected one non-null JSON object with unique fields."))?;
    decoder
        .end()
        .map_err(|_| Error::invalid("Expected exactly one JSON object."))?;
    let Fields(raw) = serde_json::from_slice(&data).map_err(|_| Error::invalid(TYPE))?;
    let mut input = Input::default();
    let mut exact_events = None;
    for (name, v) in &raw {
        match folded(name).as_str() {
            "loggroupname" => input.log_group_name = typed(v)?,
            "loggroupnameprefix" => input.log_group_name_prefix = typed(v)?,
            "loggroupclass" => input.log_group_class = typed(v)?,
            "logstreamname" => input.log_stream_name = typed(v)?,
            "logstreamnameprefix" => input.log_stream_name_prefix = typed(v)?,
            "logevents" => exact_events = Some(events(v, &mut input)?),
            "sequencetoken" => input.sequence_token = typed(v)?,
            "nexttoken" => input.next_token = typed(v)?,
            "limit" => input.limit = Some(integer(v)?),
            "starttime" => input.start_time = Some(integer(v)?),
            "endtime" => input.end_time = Some(integer(v)?),
            "startfromhead" => input.start_from_head = typed(v)?,
            "descending" => input.descending = typed(v)?,
            "orderby" => input.order_by = typed(v)?,
            "unmask" => input.unmask = typed(v)?,
            "retentionindays" => input.retention_in_days = Some(integer(v)?),
            _ => {}
        }
    }
    for (name, _) in &raw {
        if !allowed.contains(&name.as_str()) {
            return Err(Error::invalid(format!("Unsupported request field: {name}")));
        }
    }
    if op != "DescribeLogGroups" && !valid_group(&input.log_group_name) {
        return Err(Error::invalid("Invalid or missing logGroupName."));
    }
    if allowed.contains(&"logStreamName") && !valid_stream(&input.log_stream_name) {
        return Err(Error::invalid("Invalid or missing logStreamName."));
    }
    if !matches!(input.log_group_class.as_str(), "" | "STANDARD") {
        return Err(Error::invalid("Only STANDARD log groups are implemented."));
    }
    if input.log_group_class.is_empty() && raw.iter().any(|(k, _)| k == "logGroupClass") {
        return Err(Error::invalid(
            "logGroupClass must be STANDARD when supplied.",
        ));
    }
    if !input.log_group_name_prefix.is_empty() && !valid_group(&input.log_group_name_prefix)
        || !input.log_stream_name_prefix.is_empty() && !valid_stream(&input.log_stream_name_prefix)
    {
        return Err(Error::invalid("Invalid log group or stream prefix."));
    }
    if input.unmask {
        return Err(Error::invalid(
            "Data protection and unmask are not implemented.",
        ));
    }
    if op == "PutRetentionPolicy" && input.retention_in_days.is_none() {
        return Err(Error::invalid("retentionInDays is required."));
    }
    if op == "PutLogEvents" {
        match exact_events {
            None => return Err(Error::invalid("logEvents is required.")),
            Some(false) => {
                return Err(Error::invalid(
                    "Each log event requires exactly timestamp and message.",
                ));
            }
            Some(true) => {}
        }
    }
    Ok(input)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn token_walk_before_types_and_exact_names() {
        let parse = |data: &[u8]| decode("DescribeLogGroups", data);
        let message = |data: &[u8]| parse(data).unwrap_err().1;
        let unique = "Expected one non-null JSON object with unique fields.";
        for raw in [
            r#"{"limit":"bad","other":{"k":1,"\u006b":2}}"#,
            r#"{"other":[null]}"#,
            r#"{"limit":1e999}"#,
            r#"{"limit":1,}"#,
            "null",
        ] {
            assert_eq!(message(raw.as_bytes()), unique);
        }
        let nested = |n| format!("{}1{}", "[".repeat(n), "]".repeat(n));
        assert_eq!(message(nested(32).as_bytes()), TYPE);
        assert_eq!(message(nested(33).as_bytes()), unique);
        assert_eq!(message(b"{}null"), "Expected exactly one JSON object.");
        assert_eq!(message(&[255]), "Request JSON must be UTF-8.");
        assert_eq!(
            message(&vec![255; tenka_sim_rules::logs::LIMIT + 1]),
            "Request JSON exceeds the 8 MiB simulator transport limit."
        );
        assert_eq!(message(br#"{"LIMIT":"1"}"#), TYPE);
        assert_eq!(
            message(br#"{"LIMIT":1}"#),
            "Unsupported request field: LIMIT"
        );
        assert_eq!(message(br#"{"limit":0e0}"#), TYPE);
        assert_eq!(message(br#"{"limit":9223372036854775808}"#), TYPE);
        assert_eq!(parse(br#"{"limit":-0}"#).unwrap().limit, Some(0));
        assert_eq!(
            message(br#"{"logGroupClass":""}"#),
            "logGroupClass must be STANDARD when supplied."
        );
    }

    #[test]
    fn events_are_checked_after_group_and_stream() {
        let parse = |raw: &str| decode("PutLogEvents", raw.as_bytes());
        let put = |events: &str| {
            parse(&format!(
                r#"{{"logGroupName":"g","logStreamName":"s","logEvents":{events}}}"#
            ))
        };
        assert_eq!(
            parse(r#"{"logGroupName":"g","logEvents":[{}]}"#)
                .unwrap_err()
                .1,
            "Invalid or missing logStreamName."
        );
        assert_eq!(
            parse(r#"{"logGroupName":"g","logStreamName":"s"}"#)
                .unwrap_err()
                .1,
            "logEvents is required."
        );
        assert_eq!(put(r#"[{"Message":42}]"#).unwrap_err().1, TYPE);
        for raw in [
            r#"[{"Message":"text","timestamp":0}]"#,
            r#"[{"message":"text","timestamp":0,"extra":1}]"#,
        ] {
            assert_eq!(
                put(raw).unwrap_err().1,
                "Each log event requires exactly timestamp and message."
            );
        }
        let input = put(r#"[{"timestamp":-9223372036854775808,"message":"\ud800"}]"#).unwrap();
        assert_eq!(input.log_events[0].timestamp, i64::MIN);
        assert_eq!(input.log_events[0].message, "�");
        assert!(put("[]").unwrap().log_events.is_empty());
    }
}
