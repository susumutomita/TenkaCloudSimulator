//! The messages of the two APIs in protobuf JSON.
use super::pattern::{self, Pattern};
use crate::front::{Fault, Result};
use crate::message::{Fields, Kind, Members, bytes, decode, quoted};
use base64::{Engine, engine::general_purpose::STANDARD};
use serde::de::DeserializeOwned;
use serde_json::{Map, Value, value::RawValue};
use tenka_sim_rules::gcp::bigtable::{
    filter::Filter as AnyFilter,
    micros,
    row::{Cell, Ends, Modify, ModifyRule, Mutation, TimeRange},
    table::GcRule,
};

pub type Filter = AnyFilter<Pattern>;
pub type Message = Map<String, Value>;
type Read<T = Value> = std::result::Result<T, String>;

/// Completes the refusal of a member.
const UNREAD: &str = "the simulator reads only the members in its Bigtable API reference.";

// Bigtable allows a filter of 20,480 serialized bytes and 20 levels. Each level
// is two objects.
const MAX_FILTER: usize = 32 << 10;
const MAX_DEPTH: usize = 20;
const MAX_RULE: usize = 4 << 10;

pub const INSTANCE: Fields = &[
    ("name", Kind::Text),
    ("displayName", Kind::Text),
    ("state", Kind::Text),
    ("type", Kind::Text),
    ("edition", Kind::Text),
    ("labels", Kind::Own(labels)),
    ("createTime", Kind::Text),
];
pub const CREATE_INSTANCE: Fields = &[
    ("parent", Kind::Text),
    ("instanceId", Kind::Text),
    ("instance", Kind::Object(INSTANCE)),
    ("clusters", Kind::Own(clusters)),
];
pub const CLUSTER: Fields = &[
    ("name", Kind::Text),
    ("location", Kind::Text),
    ("state", Kind::Text),
    ("serveNodes", Kind::Int32),
    ("nodeScalingFactor", Kind::Text),
    (
        "clusterConfig",
        Kind::Object(&[("clusterAutoscalingConfig", Kind::Object(AUTOSCALING))]),
    ),
    ("defaultStorageType", Kind::Text),
];
const AUTOSCALING: Fields = &[
    (
        "autoscalingLimits",
        Kind::Object(&[
            ("minServeNodes", Kind::Int32),
            ("maxServeNodes", Kind::Int32),
        ]),
    ),
    (
        "autoscalingTargets",
        Kind::Object(&[
            ("cpuUtilizationPercent", Kind::Int32),
            ("storageUtilizationGibPerNode", Kind::Int32),
        ]),
    ),
];
pub const APP_PROFILE: Fields = &[
    ("name", Kind::Text),
    ("etag", Kind::Text),
    ("description", Kind::Text),
    (
        "singleClusterRouting",
        Kind::Object(&[
            ("clusterId", Kind::Text),
            ("allowTransactionalWrites", Kind::Flag),
        ]),
    ),
    (
        "multiClusterRoutingUseAny",
        Kind::Object(&[("clusterIds", Kind::List(&Kind::Text))]),
    ),
    (
        "standardIsolation",
        Kind::Object(&[("priority", Kind::Text)]),
    ),
];
pub const TABLE: Fields = &[
    ("name", Kind::Text),
    ("columnFamilies", Kind::Own(families)),
    ("granularity", Kind::Text),
    ("deletionProtection", Kind::Flag),
];
pub const CREATE_TABLE: Fields = &[
    ("parent", Kind::Text),
    ("tableId", Kind::Text),
    ("table", Kind::Object(TABLE)),
];
const FAMILY: Fields = &[("gcRule", Kind::Own(optional_gc_rule))];
pub const MODIFY_FAMILIES: Fields = &[
    ("name", Kind::Text),
    // There are no safety checks to ignore.
    ("ignoreWarnings", Kind::Flag),
    (
        "modifications",
        Kind::List(&Kind::Object(&[
            ("id", Kind::Text),
            ("updateMask", Kind::Text),
            ("create", Kind::Object(FAMILY)),
            ("update", Kind::Object(FAMILY)),
            ("drop", Kind::Flag),
        ])),
    ),
];
const GC_RULES: Kind = Kind::Object(&[("rules", Kind::List(&Kind::Own(gc_rule)))]);
const GC_RULE: Fields = &[
    ("maxNumVersions", Kind::Int32),
    ("maxAge", Kind::Own(age)),
    ("intersection", GC_RULES),
    ("union", GC_RULES),
];
pub const DROP_ROW_RANGE: Fields = &[
    ("name", Kind::Text),
    ("rowKeyPrefix", Kind::Own(optional_blob)),
    ("deleteAllDataFromTable", Kind::Flag),
];

const TIME_RANGE: Kind = Kind::Object(&[
    ("startTimestampMicros", Kind::Int64),
    ("endTimestampMicros", Kind::Int64),
]);
const MUTATIONS: Kind = Kind::List(&Kind::Object(&[
    (
        "setCell",
        Kind::Object(&[
            ("familyName", Kind::Text),
            ("columnQualifier", Kind::Own(blob)),
            ("timestampMicros", Kind::Int64),
            ("value", Kind::Own(blob)),
        ]),
    ),
    (
        "deleteFromColumn",
        Kind::Object(&[
            ("familyName", Kind::Text),
            ("columnQualifier", Kind::Own(blob)),
            ("timeRange", TIME_RANGE),
        ]),
    ),
    (
        "deleteFromFamily",
        Kind::Object(&[("familyName", Kind::Text)]),
    ),
    ("deleteFromRow", Kind::Object(&[])),
]));
pub const MUTATE_ROW: Fields = &[
    ("tableName", Kind::Text),
    ("appProfileId", Kind::Text),
    ("rowKey", Kind::Own(blob)),
    ("mutations", MUTATIONS),
];
pub const MUTATE_ROWS: Fields = &[
    ("tableName", Kind::Text),
    ("appProfileId", Kind::Text),
    (
        "entries",
        Kind::List(&Kind::Object(&[
            ("rowKey", Kind::Own(blob)),
            ("mutations", MUTATIONS),
        ])),
    ),
];
pub const CHECK_AND_MUTATE: Fields = &[
    ("tableName", Kind::Text),
    ("appProfileId", Kind::Text),
    ("rowKey", Kind::Own(blob)),
    ("predicateFilter", Kind::Own(optional_filter)),
    ("trueMutations", MUTATIONS),
    ("falseMutations", MUTATIONS),
];
pub const READ_MODIFY_WRITE: Fields = &[
    ("tableName", Kind::Text),
    ("appProfileId", Kind::Text),
    ("rowKey", Kind::Own(blob)),
    (
        "rules",
        Kind::List(&Kind::Object(&[
            ("familyName", Kind::Text),
            ("columnQualifier", Kind::Own(blob)),
            ("appendValue", Kind::Own(optional_blob)),
            ("incrementAmount", Kind::Int64),
        ])),
    ),
];
pub const READ_ROWS: Fields = &[
    ("tableName", Kind::Text),
    ("appProfileId", Kind::Text),
    (
        "rows",
        Kind::Object(&[
            ("rowKeys", Kind::List(&Kind::Own(blob))),
            (
                "rowRanges",
                Kind::List(&Kind::Nullable(&Kind::Object(&[
                    ("startKeyClosed", Kind::Own(optional_blob)),
                    ("startKeyOpen", Kind::Own(optional_blob)),
                    ("endKeyClosed", Kind::Own(optional_blob)),
                    ("endKeyOpen", Kind::Own(optional_blob)),
                ]))),
            ),
        ]),
    ),
    ("filter", Kind::Own(optional_filter)),
    ("rowsLimit", Kind::Int64),
    ("requestStatsView", Kind::Text),
];

const FILTERS: Kind = Kind::Object(&[("filters", Kind::List(&Kind::Own(filter)))]);
const FILTER: Fields = &[
    ("chain", FILTERS),
    ("interleave", FILTERS),
    (
        "condition",
        Kind::Object(&[
            ("predicateFilter", Kind::Own(optional_filter)),
            ("trueFilter", Kind::Own(optional_filter)),
            ("falseFilter", Kind::Own(optional_filter)),
        ]),
    ),
    ("passAllFilter", Kind::Flag),
    ("blockAllFilter", Kind::Flag),
    ("stripValueTransformer", Kind::Flag),
    ("rowKeyRegexFilter", Kind::Own(expression)),
    ("familyNameRegexFilter", Kind::Own(family_expression)),
    ("columnQualifierRegexFilter", Kind::Own(expression)),
    ("valueRegexFilter", Kind::Own(expression)),
    ("columnRangeFilter", Kind::Own(column_range)),
    ("valueRangeFilter", Kind::Own(value_range)),
    ("timestampRangeFilter", TIME_RANGE),
    ("cellsPerRowOffsetFilter", Kind::Int32),
    ("cellsPerRowLimitFilter", Kind::Int32),
    ("cellsPerColumnLimitFilter", Kind::Int32),
];
const COLUMN_RANGE: Fields = &[
    ("familyName", Kind::Text),
    ("startQualifierClosed", Kind::Own(optional_blob)),
    ("startQualifierOpen", Kind::Own(optional_blob)),
    ("endQualifierClosed", Kind::Own(optional_blob)),
    ("endQualifierOpen", Kind::Own(optional_blob)),
];
const VALUE_RANGE: Fields = &[
    ("startValueClosed", Kind::Own(optional_blob)),
    ("startValueOpen", Kind::Own(optional_blob)),
    ("endValueClosed", Kind::Own(optional_blob)),
    ("endValueOpen", Kind::Own(optional_blob)),
];

/// The members of a request.
pub fn request(body: &[u8], fields: Fields) -> Result<Message> {
    Ok(decode(body, "request", UNREAD, fields)?)
}

pub fn typed<T: DeserializeOwned>(message: Message) -> Result<T> {
    Ok(serde_json::from_value(Value::Object(message))?)
}

/// The members of a message inside a request.
fn part(raw: &str, name: &str, fields: Fields) -> Read<Message> {
    decode(raw.as_bytes(), name, UNREAD, fields).map_err(|refusal| refusal.message)
}

/// Reads null as an absent value.
fn optional(raw: &str, read: fn(&str) -> Read) -> Read {
    if raw == "null" {
        return Ok(Value::Null);
    }
    read(raw)
}

/// A map of values, each one checked like the request itself.
fn by_id(raw: &str, read: impl Fn(&str, &str) -> Read) -> Read {
    if raw == "null" {
        return Ok(Value::Null);
    }
    if !raw.starts_with('{') {
        return Err("clusters, columnFamilies and labels must be JSON objects.".into());
    }
    let Members(pairs) = serde_json::from_str(raw).map_err(|e| e.to_string())?;
    let mut out = Message::new();
    for (id, one) in pairs {
        let one: &RawValue = one;
        if out.contains_key(&id) || one.get() == "null" {
            return Err(format!(
                "{} appears twice or is null.",
                quoted(&id, usize::MAX)
            ));
        }
        let value = read(&id, one.get())?;
        out.insert(id, value);
    }
    Ok(Value::Object(out))
}

fn labels(raw: &str) -> Read {
    by_id(raw, |id, raw| {
        let text = serde_json::from_str::<String>(raw);
        text.map(Value::from)
            .map_err(|_| format!("{id} has the wrong JSON type."))
    })
}

fn clusters(raw: &str) -> Read {
    by_id(raw, |id, raw| part(raw, id, CLUSTER).map(Value::Object))
}

fn families(raw: &str) -> Read {
    by_id(raw, |id, raw| part(raw, id, FAMILY).map(Value::Object))
}

fn optional_gc_rule(raw: &str) -> Read {
    optional(raw, gc_rule)
}

fn gc_rule(raw: &str) -> Read {
    if raw.len() > MAX_RULE || raw == "null" {
        return Err(format!(
            "A gcRule must be an object of at most {} KiB.",
            MAX_RULE >> 10
        ));
    }
    let rule = Value::Object(part(raw, "gcRule", GC_RULE)?);
    let typed: GcRule = serde_json::from_value(rule.clone()).map_err(|e| e.to_string())?;
    typed.check()?;
    Ok(rule)
}

fn age(raw: &str) -> Read {
    if raw == "null" {
        return Ok(Value::Null);
    }
    // A text that is written with escapes is no duration.
    let text = raw.strip_prefix('"').and_then(|t| t.strip_suffix('"'));
    let text = text.unwrap_or_default();
    micros(text)?;
    Ok(text.into())
}

fn optional_blob(raw: &str) -> Read {
    optional(raw, blob)
}

/// Bytes in either alphabet of base64, with or without padding.
fn blob(raw: &str) -> Read {
    let Ok(text) = serde_json::from_str::<String>(raw) else {
        return Err("Row keys, qualifiers and values must be base64 strings.".into());
    };
    let found = bytes(&text).filter(|_| !text.contains(['\r', '\n']));
    found.map(|found| STANDARD.encode(found).into()).ok_or_else(|| {
        format!(
            "{} is not base64. Row keys, qualifiers and values are bytes and must be base64 strings.",
            quoted(&text, 32)
        )
    })
}

fn expression(raw: &str) -> Read {
    if raw == "null" {
        return Ok(Value::Null);
    }
    let text = blob(raw)?;
    pattern::check(&decoded(&text))?;
    Ok(text)
}

/// Column families are text.
fn family_expression(raw: &str) -> Read {
    if raw == "null" {
        return Ok(Value::Null);
    }
    let text: String = serde_json::from_str(raw)
        .map_err(|_| "filter.familyNameRegexFilter has the wrong JSON type.")?;
    if text.contains(':') {
        return Err("familyNameRegexFilter must not contain a colon.".into());
    }
    pattern::check(text.as_bytes())?;
    Ok(text.into())
}

fn column_range(raw: &str) -> Read {
    if raw == "null" {
        return Ok(Value::Null);
    }
    let range = part(raw, "columnRangeFilter", COLUMN_RANGE)?;
    ends(&range, "Qualifier").span("qualifier").map_err(text)?;
    Ok(range.into())
}

fn value_range(raw: &str) -> Read {
    if raw == "null" {
        return Ok(Value::Null);
    }
    let range = part(raw, "valueRangeFilter", VALUE_RANGE)?;
    ends(&range, "Value").span("value").map_err(text)?;
    Ok(range.into())
}

fn text(refusal: tenka_sim_rules::gcp::rest::Refusal<'_>) -> String {
    refusal.message
}

/// The number of nested objects of a JSON value.
fn depth(raw: &str) -> usize {
    let (mut open, mut most, mut quoted, mut escaped) = (0usize, 0, false, false);
    for byte in raw.bytes() {
        match byte {
            _ if escaped => escaped = false,
            b'\\' => escaped = true,
            b'"' => quoted = !quoted,
            b'{' if !quoted => {
                open += 1;
                most = most.max(open);
            }
            b'}' if !quoted => open = open.saturating_sub(1),
            _ => {}
        }
    }
    most
}

fn optional_filter(raw: &str) -> Read {
    optional(raw, filter)
}

/// Checks a filter with those inside it.
fn filter(raw: &str) -> Read {
    if raw.len() > MAX_FILTER || depth(raw) > 2 * MAX_DEPTH {
        return Err(format!(
            "A filter must have at most {} KiB and {MAX_DEPTH} levels.",
            MAX_FILTER >> 10
        ));
    }
    if raw == "null" {
        return Err("A list of filters must not hold null.".into());
    }
    let message = part(raw, "filter", FILTER)?;
    if message.len() > 1 {
        return Err(
            "A filter must have one kind. Put several filters into a chain or an interleave."
                .into(),
        );
    }
    let Some((kind, value)) = message.iter().next() else {
        return Ok(message.into());
    };
    let refused = match (kind.as_str(), value) {
        ("chain" | "interleave", list) => (items(list, "filters").len() < 2)
            .then_some("A chain or an interleave must have at least two filters."),
        (_, Value::Bool(false)) => {
            Some("passAllFilter, blockAllFilter and stripValueTransformer must be true.")
        }
        (_, Value::Number(count)) => count
            .as_i64()
            .is_none_or(|n| n < 0)
            .then_some("The number of cells in a filter must not be negative."),
        ("condition", value) => value
            .get("predicateFilter")
            .is_none()
            .then_some("condition.predicateFilter is required."),
        ("timestampRangeFilter", range) => {
            times(range).check().map_err(text)?;
            None
        }
        _ => None,
    };
    match refused {
        Some(why) => Err(why.into()),
        None => Ok(message.into()),
    }
}

// Typed values of checked messages.

/// The bytes of a checked base64 text.
fn decoded(text: &Value) -> Vec<u8> {
    STANDARD
        .decode(text.as_str().unwrap_or_default())
        .unwrap_or_default()
}

pub fn string<'a>(message: &'a Message, member: &str) -> &'a str {
    message
        .get(member)
        .and_then(Value::as_str)
        .unwrap_or_default()
}

pub fn blob_of(message: &Message, member: &str) -> Vec<u8> {
    message.get(member).map(decoded).unwrap_or_default()
}

pub fn list<'a>(message: &'a Message, member: &str) -> &'a [Value] {
    message
        .get(member)
        .and_then(Value::as_array)
        .map_or(&[], Vec::as_slice)
}

fn items<'a>(value: &'a Value, member: &str) -> &'a [Value] {
    value
        .as_object()
        .map_or(&[], |message| list(message, member))
}

fn object(value: &Value) -> std::borrow::Cow<'_, Message> {
    match value {
        Value::Object(message) => std::borrow::Cow::Borrowed(message),
        _ => std::borrow::Cow::Owned(Message::new()),
    }
}

/// The ends of a range of what, such as Key in startKeyClosed.
fn ends(range: &Message, what: &str) -> Ends {
    let end = |side: &str, kind: &str| range.get(&format!("{side}{what}{kind}")).map(decoded);
    Ends {
        start_closed: end("start", "Closed"),
        start_open: end("start", "Open"),
        end_closed: end("end", "Closed"),
        end_open: end("end", "Open"),
    }
}

/// The row keys and the ranges of a set of rows.
pub fn rows(message: &Message) -> (Vec<Vec<u8>>, Vec<Option<Ends>>) {
    let rows = message.get("rows").unwrap_or(&Value::Null);
    let keys = items(rows, "rowKeys").iter().map(decoded).collect();
    let ranges = items(rows, "rowRanges").iter();
    let ranges = ranges.map(|range| range.as_object().map(|range| ends(range, "Key")));
    (keys, ranges.collect())
}

fn times(range: &Value) -> TimeRange {
    let time = |member: &str| range[member].as_i64().unwrap_or(0);
    TimeRange {
        start: time("startTimestampMicros"),
        end: time("endTimestampMicros"),
    }
}

pub fn mutations(list: &[Value]) -> Vec<Mutation> {
    let one = |value: &Value| {
        let message = object(value);
        let mut kinds = message.iter();
        let (Some((kind, value)), None) = (kinds.next(), kinds.next()) else {
            return Mutation::Unclear;
        };
        let about = object(value);
        let family = string(&about, "familyName");
        let qualifier = blob_of(&about, "columnQualifier");
        match kind.as_str() {
            "setCell" => Mutation::SetCell(Cell {
                family: family.into(),
                qualifier: qualifier.into(),
                stamp: value["timestampMicros"].as_i64().unwrap_or(0),
                value: blob_of(&about, "value").into(),
            }),
            "deleteFromColumn" => Mutation::DeleteFromColumn {
                family: family.into(),
                qualifier,
                times: times(&value["timeRange"]),
            },
            "deleteFromFamily" => Mutation::DeleteFromFamily(family.into()),
            _ => Mutation::DeleteFromRow,
        }
    };
    list.iter().map(one).collect()
}

pub fn modify_rules(list: &[Value]) -> Vec<ModifyRule> {
    let one = |value: &Value| {
        let rule = object(value);
        let increment = rule.get("incrementAmount").and_then(Value::as_i64);
        ModifyRule {
            family: string(&rule, "familyName").into(),
            qualifier: blob_of(&rule, "columnQualifier"),
            modify: match (rule.get("appendValue"), increment) {
                (Some(more), None) => Modify::Append(decoded(more)),
                (None, Some(amount)) => Modify::Increment(amount),
                _ => Modify::Unclear,
            },
        }
    };
    list.iter().map(one).collect()
}

/// A checked filter, None when the request has none.
pub fn filter_of(given: Option<&Value>) -> Result<Option<Filter>> {
    given.map(typed_filter).transpose()
}

fn typed_filter(given: &Value) -> Result<Filter> {
    let message = object(given);
    let Some((kind, value)) = message.iter().next() else {
        return Ok(Filter::PassAll);
    };
    let all = || {
        let filters = items(value, "filters").iter();
        filters.map(typed_filter).collect::<Result<Vec<_>>>()
    };
    let branch = |member: &str| -> Result<Option<Box<Filter>>> {
        Ok(filter_of(value.get(member))?.map(Box::new))
    };
    let pattern = || Pattern::new(&decoded(value)).map_err(Fault::from);
    let count = || usize::try_from(value.as_i64().unwrap_or(0)).unwrap_or(0);
    Ok(match kind.as_str() {
        "chain" => Filter::Chain(all()?),
        "interleave" => Filter::Interleave(all()?),
        "condition" => Filter::Condition {
            predicate: branch("predicateFilter")?.ok_or("a checked condition has a predicate")?,
            matched: branch("trueFilter")?,
            unmatched: branch("falseFilter")?,
        },
        "passAllFilter" => Filter::PassAll,
        "blockAllFilter" => Filter::BlockAll,
        "stripValueTransformer" => Filter::StripValue,
        "rowKeyRegexFilter" => Filter::RowKey(pattern()?),
        "familyNameRegexFilter" => {
            let text = value.as_str().unwrap_or_default();
            Filter::Family(Pattern::new(text.as_bytes())?)
        }
        "columnQualifierRegexFilter" => Filter::Qualifier(pattern()?),
        "valueRegexFilter" => Filter::Value(pattern()?),
        "columnRangeFilter" => {
            let range = object(value);
            let span = ends(&range, "Qualifier").span("qualifier")?;
            Filter::ColumnRange(string(&range, "familyName").into(), span)
        }
        "valueRangeFilter" => Filter::ValueRange(ends(&object(value), "Value").span("value")?),
        "timestampRangeFilter" => Filter::TimestampRange(times(value)),
        "cellsPerRowOffsetFilter" => Filter::RowOffset(count()),
        "cellsPerRowLimitFilter" => Filter::RowLimit(count()),
        "cellsPerColumnLimitFilter" => Filter::ColumnLimit(count()),
        other => return Err(format!("the filter {other} is not read").into()),
    })
}
