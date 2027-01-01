//! Messages of the Google APIs in protobuf JSON. A service names the members
//! that it reads; every other one is refused by its path, so that no setting is
//! dropped without a word. Numbers may be texts and may have an exponent.
use crate::moment;
use base64::{Engine, engine::general_purpose::STANDARD_NO_PAD};
use serde::de::{Deserialize, Deserializer, MapAccess, Visitor};
use serde_json::{Map, Value, value::RawValue};
use std::fmt;
pub use tenka_sim_rules::gcp::rest::quoted;
use tenka_sim_rules::gcp::rest::{Refusal, invalid};

/// What a member holds.
#[derive(Clone, Copy)]
pub enum Kind {
    /// Read and checked by the service itself.
    Any,
    /// The JSON text of a value that the service reads itself, null too. The
    /// function tells what is wrong with it.
    Raw(fn(&str) -> Result<(), String>),
    Text,
    Flag,
    Int32,
    /// 64 bits too, but a list in its place is of the wrong type.
    Int,
    Int64,
    Decimal,
    /// A google.protobuf.Duration that is not negative.
    Duration,
    /// A google.protobuf.Timestamp.
    Time,
    /// Base64 in either alphabet. It is kept in the standard one.
    Bytes,
    Texts,
    Labels,
    /// A map of texts that the service checks itself. A value that is null is
    /// an empty text, and the last one of a repeated key counts.
    Pairs,
    /// A map of 64-bit integers, which protobuf JSON writes as texts.
    Counts,
    /// A name of the list or its number: the member in a refusal and the list
    /// as enumeration takes it.
    Enum(&'static str, &'static [&'static str]),
    /// The same for an enum with gaps between its numbers: the names with their
    /// numbers and the whole refusal. An unspecified value is left out.
    Named(&'static [(&'static str, u32)], &'static str),
    Object(Fields),
    List(&'static Kind),
    /// Read by the service from its JSON text, also when that is null. An error
    /// is the refusal, a result of null is left out.
    Own(fn(&str) -> Result<Value, String>),
    /// An element of a list that stays null when it is null.
    Nullable(&'static Kind),
}
pub type Fields = &'static [(&'static str, Kind)];

const MOST_ELEMENTS: usize = 10_000;

impl Kind {
    /// Whether a list of it is bounded and read before any value. The reading
    /// of its value checks every other kind.
    fn has_shape(self) -> bool {
        match self {
            Self::Object(_) | Self::Int32 | Self::Int | Self::Int64 | Self::Decimal => true,
            Self::List(child) | Self::Nullable(child) => child.has_shape(),
            _ => false,
        }
    }
}

const MOST_TEXTS: usize = 1000;
const MOST_LABELS: usize = 64;

pub struct Members<'a>(pub Vec<(String, &'a RawValue)>);

impl<'de> Deserialize<'de> for Members<'de> {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        struct Object;
        impl<'de> Visitor<'de> for Object {
            type Value = Members<'de>;
            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("an object")
            }
            fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<Self::Value, A::Error> {
                let mut pairs = Vec::new();
                while let Some(entry) = map.next_entry()? {
                    pairs.push(entry);
                }
                Ok(Members(pairs))
            }
        }
        d.deserialize_map(Object)
    }
}

/// Where a value is. Its text is needed only for a refusal.
#[derive(Clone, Copy)]
enum Place<'a> {
    Root(&'a str),
    Member(&'a Place<'a>, &'a str),
    Element(&'a Place<'a>, usize),
}

impl fmt::Display for Place<'_> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Root(name) => f.write_str(name),
            Self::Member(parent, name) => write!(f, "{parent}.{name}"),
            Self::Element(parent, index) => write!(f, "{parent}[{index}]"),
        }
    }
}

impl Place<'_> {
    /// The path without the numbers of elements.
    fn fields(&self) -> String {
        match self {
            Self::Root(name) => (*name).to_owned(),
            Self::Member(parent, name) => format!("{}.{name}", parent.fields()),
            Self::Element(parent, _) => parent.fields(),
        }
    }
}

/// Reads body, one message that the caller knows as name. why completes the
/// refusal of a member that the service does not read. Members that are null
/// are left out. An empty body is an empty message.
pub fn decode(
    body: &[u8],
    name: &str,
    why: &str,
    fields: Fields,
) -> Result<Map<String, Value>, Refusal<'static>> {
    let body = if body.is_empty() { b"{}" } else { body };
    read(body, name, why, fields).map_err(invalid)
}

fn read(body: &[u8], name: &str, why: &str, fields: Fields) -> Result<Map<String, Value>, String> {
    if std::str::from_utf8(body).is_err() || !tenka_sim_wire::local::valid_unicode_escapes(body) {
        return Err(format!("The {name} must be valid UTF-8 JSON."));
    }
    let broken = || format!("The request body must be one JSON object, the {name}.");
    let raw = serde_json::from_slice::<&RawValue>(body).map_err(|_| broken())?;
    let root = Place::Root(name);
    let reader = Reader { why };
    reader.check(raw, Kind::Object(fields), root)?;
    let mut wrong = None;
    let value = value(raw, Kind::Object(fields), root, &mut wrong)?;
    if let Some(path) = wrong {
        return Err(format!("{path} has the wrong JSON type."));
    }
    match value {
        Some(Value::Object(members)) => Ok(members),
        _ => Ok(Map::new()),
    }
}

struct Reader<'a> {
    why: &'a str,
}

impl Reader<'_> {
    /// Refuses what the message does not have, before any value is read.
    fn check(&self, raw: &RawValue, kind: Kind, at: Place<'_>) -> Result<(), String> {
        let text = raw.get();
        if !kind.has_shape() {
            return Ok(());
        }
        let (number, integer) = match kind {
            Kind::Nullable(child) => return self.check(raw, *child, at),
            Kind::Int32 | Kind::Int | Kind::Int64 => (true, true),
            Kind::Decimal => (true, false),
            _ => (false, false),
        };
        if text.starts_with('[') {
            if matches!(at, Place::Element(..)) {
                return Err(format!("{at} must not be a list."));
            }
            let child = match kind {
                Kind::List(child) => *child,
                other => other,
            };
            let items: Vec<&RawValue> = serde_json::from_str(text).map_err(|e| e.to_string())?;
            for (index, item) in items.into_iter().enumerate() {
                if index == MOST_ELEMENTS {
                    return Err(format!("{at} has more than {MOST_ELEMENTS} elements."));
                }
                self.check(item, child, Place::Element(&at, index))?;
            }
            return Ok(());
        }
        if let Kind::List(child) = kind {
            return self.check(raw, *child, at);
        }
        if text.starts_with('{') {
            let Kind::Object(fields) = kind else {
                return Err(format!("{at} must be a number."));
            };
            let Members(pairs) = serde_json::from_str(text).map_err(|e| e.to_string())?;
            let mut seen: Vec<&str> = Vec::new();
            for (key, item) in &pairs {
                let Some((name, child)) = fields.iter().find(|(name, _)| name == key) else {
                    let key: String = key.chars().take(64).collect();
                    return Err(format!("{at}.{key} is not supported: {}", self.why));
                };
                if seen.contains(name) {
                    return Err(format!("{at}.{name} appears twice."));
                }
                seen.push(name);
                self.check(item, *child, Place::Member(&at, name))?;
            }
            return Ok(());
        }
        if number && text != "null" && plain(text, integer).is_none() {
            let what = if integer {
                "a 64-bit integer"
            } else {
                "a number"
            };
            return Err(format!("{at} must be {what}."));
        }
        Ok(())
    }
}

/// The number in a JSON number, or in a JSON text without escapes.
fn plain(raw: &str, integer: bool) -> Option<Value> {
    let text = match raw.strip_prefix('"') {
        Some(rest) => rest.strip_suffix('"')?,
        None => raw,
    };
    if !matches!(text.as_bytes().first(), Some(b'-' | b'0'..=b'9')) {
        return None;
    }
    serde_json::from_str::<serde_json::Number>(text).ok()?;
    if integer {
        if let Ok(n) = text.parse::<i64>() {
            return Some(n.into());
        }
        let n: f64 = text.parse().ok()?;
        // Up to here an f64 holds every integer.
        return (n.fract() == 0.0 && n.abs() <= 9_007_199_254_740_992.0).then(|| (n as i64).into());
    }
    serde_json::Number::from_f64(text.parse().ok()?).map(Value::Number)
}

/// What a missing element of a list is.
fn zero(kind: Kind) -> Value {
    match kind {
        Kind::Object(_) | Kind::Texts | Kind::Labels | Kind::Pairs | Kind::Counts => {
            Value::Object(Map::new())
        }
        Kind::List(_) => Value::Array(Vec::new()),
        Kind::Enum(_, names) => names[0].into(),
        Kind::Text | Kind::Bytes => "".into(),
        Kind::Duration => "0s".into(),
        Kind::Flag => false.into(),
        Kind::Int32 | Kind::Int | Kind::Int64 | Kind::Decimal => 0.into(),
        Kind::Any | Kind::Raw(_) | Kind::Time | Kind::Named(..) => Value::Null,
        Kind::Own(_) | Kind::Nullable(_) => Value::Null,
    }
}

/// The checked value, None for null. The first member of another type is kept
/// in wrong, because a refusal of a later value goes before it. Messages nest,
/// so this function holds little on the stack.
fn value(
    raw: &RawValue,
    kind: Kind,
    at: Place<'_>,
    wrong: &mut Option<String>,
) -> Result<Option<Value>, String> {
    let text = raw.get();
    match kind {
        Kind::Own(read) => Ok(Some(read(text)?).filter(|v| !v.is_null())),
        Kind::Nullable(child) => value(raw, *child, at, wrong),
        Kind::Raw(check) => check(text).map(|()| Some(text.into())),
        _ if text == "null" => Ok(None),
        Kind::Object(fields) if text.starts_with('{') => object(text, fields, at, wrong).map(Some),
        Kind::List(child) if text.starts_with('[') => list(text, *child, at, wrong).map(Some),
        Kind::Pairs if text.starts_with('{') => pairs(text, at, wrong).map(Some),
        _ => {
            let found = scalar(text, kind)?;
            if found.is_none() {
                wrong.get_or_insert_with(|| at.fields());
            }
            Ok(found)
        }
    }
}

fn object(
    text: &str,
    fields: Fields,
    at: Place<'_>,
    wrong: &mut Option<String>,
) -> Result<Value, String> {
    let Members(pairs) = serde_json::from_str(text).map_err(|e| e.to_string())?;
    let mut out = Map::new();
    for (key, item) in &pairs {
        let Some((name, child)) = fields.iter().find(|(name, _)| name == key) else {
            continue;
        };
        if let Some(v) = value(item, *child, Place::Member(&at, name), wrong)? {
            out.insert((*name).into(), v);
        }
    }
    Ok(Value::Object(out))
}

fn list(
    text: &str,
    child: Kind,
    at: Place<'_>,
    wrong: &mut Option<String>,
) -> Result<Value, String> {
    let items: Vec<&RawValue> = serde_json::from_str(text).map_err(|e| e.to_string())?;
    let mut out = Vec::with_capacity(items.len());
    for (index, item) in items.into_iter().enumerate() {
        let found = value(item, child, Place::Element(&at, index), wrong)?;
        out.push(found.unwrap_or_else(|| zero(child)));
    }
    Ok(Value::Array(out))
}

fn pairs(text: &str, at: Place<'_>, wrong: &mut Option<String>) -> Result<Value, String> {
    let Members(pairs) = serde_json::from_str(text).map_err(|e| e.to_string())?;
    let mut out = Map::new();
    for (key, item) in pairs {
        // A refusal names the map, not its key.
        let found = value(item, Kind::Text, at, wrong)?;
        out.insert(key, found.unwrap_or_else(|| "".into()));
    }
    Ok(Value::Object(out))
}

/// A value without members of its own, None if the text has another type.
fn scalar(text: &str, kind: Kind) -> Result<Option<Value>, String> {
    let is_text = text.starts_with('"');
    let string = || serde_json::from_str::<String>(text).unwrap_or_default();
    Ok(Some(match kind {
        Kind::Any => serde_json::from_str(text).map_err(|e| e.to_string())?,
        Kind::Text if is_text => string().into(),
        Kind::Flag if matches!(text, "true" | "false") => (text == "true").into(),
        Kind::Int64 if text.starts_with('[') => {
            return Err(format!("{} is not a 64-bit integer.", quoted(text, 32)));
        }
        Kind::Int32 | Kind::Int | Kind::Int64 | Kind::Decimal => {
            let found = plain(text, !matches!(kind, Kind::Decimal));
            return Ok(found.filter(|n| {
                !matches!(kind, Kind::Int32) || n.as_i64().is_some_and(|n| i32::try_from(n).is_ok())
            }));
        }
        Kind::Duration => duration(text)?.into(),
        Kind::Time => {
            if text.len() > 64 || !is_text {
                return Err("A time must be an RFC 3339 text.".into());
            }
            let nanos = moment::parse(&string())
                .filter(|n| moment::in_years(*n))
                .ok_or("A time must be an RFC 3339 text such as \"2026-01-02T03:04:05Z\".")?;
            moment::shortest(nanos).into()
        }
        Kind::Bytes => {
            let bad = "Bytes must be a base64 text.";
            if !is_text {
                return Err(bad.into());
            }
            let data = bytes(&string()).ok_or(bad)?;
            base64::engine::general_purpose::STANDARD
                .encode(data)
                .into()
        }
        Kind::Texts => Value::Object(texts(text)?),
        Kind::Labels => Value::Object(labels(text)?),
        Kind::Counts if text.starts_with('{') => Value::Object(counts(text)?),
        Kind::Enum(member, names) => {
            let given: Value = serde_json::from_str(text).map_err(|e| e.to_string())?;
            enumeration(Some(&given), member, names)
                .map_err(|refusal| refusal.message)?
                .into()
        }
        Kind::Named(names, refusal) => {
            let same = |(name, number): &&(&str, u32)| {
                text == format!("\"{name}\"") || text == number.to_string()
            };
            match names.iter().find(same) {
                Some((name, _)) => (*name).into(),
                None if text == "0" || text.len() < 64 && text.ends_with("_UNSPECIFIED\"") => {
                    return Ok(None);
                }
                None => return Err((*refusal).into()),
            }
        }
        _ => return Ok(None),
    }))
}

pub fn bytes(text: &str) -> Option<Vec<u8>> {
    let text: String = text
        .trim_end_matches('=')
        .chars()
        .filter(|c| !matches!(c, '\r' | '\n'))
        .map(|c| match c {
            '-' => '+',
            '_' => '/',
            other => other,
        })
        .collect();
    // Go accepts bits behind the last byte, which are lost.
    base64::engine::GeneralPurpose::new(
        &base64::alphabet::STANDARD,
        base64::engine::general_purpose::NO_PAD.with_decode_allow_trailing_bits(true),
    )
    .decode(text)
    .ok()
}

/// The seconds that Go's time.Duration can hold.
const HELD: i64 = i64::MAX / 1_000_000_000 - 1;

fn duration(raw: &str) -> Result<String, String> {
    if raw.len() > 64 || !raw.starts_with('"') {
        return Err("A duration must be a text such as \"10s\" or \"0.5s\".".into());
    }
    let text: String = serde_json::from_str(raw).unwrap_or_default();
    nanos(&text).map(seconds_text)
}

/// The nanoseconds of a duration in protobuf JSON.
pub fn nanos(text: &str) -> Result<i64, String> {
    let wrong = "A duration must be a number of seconds with at most nine decimals and an s, such as \"10s\" or \"0.5s\".";
    let body = text.strip_suffix('s').ok_or(wrong)?;
    let (negative, body) = match body.strip_prefix('-') {
        Some(rest) => (true, rest),
        None => (false, body),
    };
    let (whole, part) = match body.split_once('.') {
        Some((whole, part)) => (whole, Some(part)),
        None => (body, None),
    };
    let digits = |text: &str, most: usize| {
        (1..=most).contains(&text.len()) && text.bytes().all(|b| b.is_ascii_digit())
    };
    if !digits(whole, 12) || part.is_some_and(|p| !digits(p, 9)) {
        return Err(wrong.into());
    }
    let seconds: i64 = whole.parse().map_err(|_| wrong)?;
    let part: i64 = format!("{:0<9}", part.unwrap_or(""))
        .parse()
        .map_err(|_| wrong)?;
    if seconds > 315_576_000_000 || seconds == 315_576_000_000 && part > 0 {
        return Err("A duration must be from -315576000000s to 315576000000s.".into());
    }
    if negative && (seconds > 0 || part > 0) {
        return Err("The duration must not be negative.".into());
    }
    if seconds > HELD {
        return Err(format!(
            "The duration is longer than {HELD} seconds, about 292 years, the most that the simulator holds."
        ));
    }
    Ok(seconds * 1_000_000_000 + part)
}

/// A duration as protobuf JSON writes it.
pub fn seconds_text(nanos: i64) -> String {
    let (seconds, part) = (nanos / 1_000_000_000, nanos % 1_000_000_000);
    if part == 0 {
        return format!("{seconds}s");
    }
    let mut digits = format!("{part:09}");
    while digits.ends_with("000") {
        digits.truncate(digits.len() - 3);
    }
    format!("{seconds}.{digits}s")
}

fn texts(raw: &str) -> Result<Map<String, Value>, String> {
    if !raw.starts_with('{') {
        return Err("A map must be an object of texts.".into());
    }
    let Members(pairs) = serde_json::from_str(raw).map_err(|e| e.to_string())?;
    let mut out = Map::new();
    for (key, item) in pairs {
        if out.len() == MOST_TEXTS {
            return Err(format!("A map must have at most {MOST_TEXTS} entries."));
        }
        let text = serde_json::from_str::<String>(item.get());
        match text {
            Ok(text) if !out.contains_key(&key) => out.insert(key, text.into()),
            _ => {
                return Err("A map must be an object of texts without repeated keys.".into());
            }
        };
    }
    Ok(out)
}

fn counts(raw: &str) -> Result<Map<String, Value>, String> {
    let Members(pairs) = serde_json::from_str(raw).map_err(|e| e.to_string())?;
    let mut out = Map::new();
    for (key, item) in pairs {
        let text = item.get();
        let bare = text.strip_prefix('"').and_then(|t| t.strip_suffix('"'));
        let bare = bare.unwrap_or(text);
        // Go's ParseInt takes a plus sign too.
        let n = match text {
            "null" => 0,
            _ => bare
                .parse::<i64>()
                .map_err(|_| format!("{} is not a 64-bit integer.", quoted(bare, 32)))?,
        };
        out.insert(key, n.to_string().into());
    }
    Ok(out)
}

fn labels(raw: &str) -> Result<Map<String, Value>, String> {
    let given = texts(raw)?;
    if given.len() > MOST_LABELS {
        return Err("A resource has at most 64 labels.".into());
    }
    let letter = regex::Regex::new(r"^[\p{Ll}\p{Lo}]").map_err(|e| e.to_string())?;
    let inside = regex::Regex::new(r"^[\p{Ll}\p{Lo}\p{N}_-]*$").map_err(|e| e.to_string())?;
    for (key, value) in &given {
        let value = value.as_str().unwrap_or_default();
        if key.len() > 252
            || value.len() > 252
            || key.chars().count() > 63
            || value.chars().count() > 63
            || !letter.is_match(key)
            || !inside.is_match(key)
            || !inside.is_match(value)
        {
            return Err("A label has at most 63 characters in its key and in its value. They hold lowercase letters, digits, underscores and dashes, and a key begins with a letter.".into());
        }
    }
    Ok(given)
}

/// An enum value as its name or its number. names begins with the value 0, the
/// unspecified one. A number without a name has an empty text in it.
pub fn enumeration(
    given: Option<&Value>,
    member: &str,
    names: &[&'static str],
) -> Result<&'static str, Refusal<'static>> {
    let found = match given {
        None | Some(Value::Null) => return Ok(names[0]),
        Some(Value::Number(n)) => n
            .as_u64()
            .and_then(|n| names.get(usize::try_from(n).ok()?))
            .filter(|name| !name.is_empty() || n.as_u64() == Some(0)),
        Some(Value::String(text)) => names
            .iter()
            .find(|name| *name == text && (!name.is_empty() || names[0].is_empty())),
        _ => None,
    };
    found.copied().ok_or_else(|| {
        let named: Vec<&str> = names.iter().copied().filter(|n| !n.is_empty()).collect();
        invalid(format!("{member} must be one of {}.", named.join(", ")))
    })
}

/// The message without its empty and unspecified members, which Go's types of
/// the Google APIs leave out.
pub fn trimmed(mut message: Map<String, Value>, fields: Fields) -> Map<String, Value> {
    message.retain(|name, v| match v {
        Value::String(text) => {
            let unspecified = fields.iter().any(|(field, kind)| {
                field == name && matches!(kind, Kind::Enum(_, names) if names[0] == text)
            });
            !text.is_empty() && !unspecified
        }
        Value::Object(members) => !members.is_empty(),
        Value::Array(items) => !items.is_empty(),
        Value::Bool(flag) => *flag,
        other => !other.is_null(),
    });
    message
}

const MOST_PATHS: usize = 32;

/// The message stored with the fields of given that mask names. changeable are
/// the ones that can change, in lowerCamelCase.
pub fn merge(
    mask: &str,
    changeable: &[&str],
    fields: Fields,
    stored: &Map<String, Value>,
    given: &Map<String, Value>,
) -> Result<Map<String, Value>, Refusal<'static>> {
    let paths: Vec<&str> = mask.split(',').collect();
    if mask.is_empty() || paths.len() > MOST_PATHS {
        return Err(invalid(format!(
            "updateMask must name the fields to change, at most {MOST_PATHS}."
        )));
    }
    let mut out = stored.clone();
    for path in paths {
        if path.len() > 128 {
            return Err(invalid("updateMask holds a path that is too long."));
        }
        let short = || path.chars().take(64).collect::<String>();
        let name = camel(path.trim());
        let (top, inner) = match name.split_once('.') {
            Some((top, inner)) => (top, Some(inner)),
            None => (name.as_str(), None),
        };
        if !changeable.contains(&top) {
            return Err(invalid(format!(
                "updateMask: {} cannot be changed. The fields that can are {}.",
                short(),
                changeable.join(", ")
            )));
        }
        let Some(inner) = inner else {
            moved(given, &mut out, top);
            continue;
        };
        // One level down is enough for the messages of these APIs.
        let known = fields.iter().any(|(name, kind)| {
            let kind = match kind {
                Kind::List(child) => child,
                other => other,
            };
            *name == top
                && matches!(kind, Kind::Object(fields) if fields.iter().any(|(f, _)| *f == inner))
        });
        if !known {
            return Err(invalid(format!(
                "updateMask: {} does not name a field.",
                short()
            )));
        }
        let empty = Map::new();
        let source = given.get(top).and_then(Value::as_object).unwrap_or(&empty);
        if !source.contains_key(inner) && !out.contains_key(top) {
            continue; // Clearing a field makes no empty message around it.
        }
        let sink = out.entry(top).or_insert_with(|| Value::Object(Map::new()));
        if let Value::Object(sink) = sink {
            moved(source, sink, inner);
        }
    }
    Ok(out)
}

fn moved(from: &Map<String, Value>, to: &mut Map<String, Value>, name: &str) {
    match from.get(name) {
        Some(value) => to.insert(name.into(), value.clone()),
        None => to.remove(name),
    };
}

/// The snake_case path of a field mask in lowerCamelCase.
fn camel(path: &str) -> String {
    let mut parts = path.split('_');
    let mut out = parts.next().unwrap_or_default().to_owned();
    for part in parts {
        let mut chars = part.chars();
        if let Some(first) = chars.next() {
            out.extend(first.to_uppercase());
            out.push_str(chars.as_str());
        }
    }
    out
}

/// A random UUID of version 4, as the Google APIs name their resources.
pub fn uuid(host: &dyn tenka_sim_core::Host) -> Result<String, String> {
    let mut b = [0u8; 16];
    host.random(&mut b)?;
    b[6] = b[6] & 0x0f | 0x40;
    b[8] = b[8] & 0x3f | 0x80;
    let hex: String = b.iter().map(|b| format!("{b:02x}")).collect();
    Ok(format!(
        "{}-{}-{}-{}-{}",
        &hex[..8],
        &hex[8..12],
        &hex[12..16],
        &hex[16..20],
        &hex[20..]
    ))
}

/// The Castagnoli checksum, which the Google APIs send beside their bytes.
pub fn crc32c(data: &[u8]) -> u32 {
    !data.iter().fold(!0, |crc, byte| {
        (0..8).fold(crc ^ u32::from(*byte), |crc, _| {
            (crc >> 1) ^ if crc & 1 == 1 { 0x82f6_3b78 } else { 0 }
        })
    })
}

/// Base64 of stored bytes.
pub fn encoded(data: &[u8]) -> String {
    STANDARD_NO_PAD.encode(data)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    const INNER: Fields = &[
        ("size", Kind::Int64),
        ("rate", Kind::Decimal),
        ("many", Kind::List(&Kind::Int32)),
        ("text", Kind::Text),
        ("wait", Kind::Duration),
    ];
    const OUTER: Fields = &[
        ("inner", Kind::Object(INNER)),
        ("list", Kind::List(&Kind::Object(INNER))),
        ("labels", Kind::Labels),
    ];

    #[test]
    fn numbers_may_be_texts_and_refusals_name_their_path() {
        let read = |body: &str| {
            decode(body.as_bytes(), "m", "why.", OUTER).map_err(|refusal| refusal.message)
        };
        assert_eq!(
            Value::Object(
                read(r#"{"inner":{"size":"10","rate":"2.5e1","many":[1,"2",3e0],"text":"7","wait":"1.50s"},"list":[{"size":1.0},null]}"#)
                    .unwrap()
            ),
            json!({"inner":{"size":10,"rate":25.0,"many":[1,2,3],"text":"7","wait":"1.500s"},"list":[{"size":1},{}]})
        );
        for (body, reason) in [
            (
                r#"{"list":[{},{"size":""}]}"#,
                "m.list[1].size must be a 64-bit integer.",
            ),
            (
                r#"{"list":[{},{"size":{}}]}"#,
                "m.list[1].size must be a number.",
            ),
            (
                r#"{"list":[{},{"rate":"NaN"}]}"#,
                "m.list[1].rate must be a number.",
            ),
            (
                r#"{"list":[{},{"many":[1,"x"]}]}"#,
                "m.list[1].many[1] must be a 64-bit integer.",
            ),
            (
                r#"{"list":[{},{"many":[[1]]}]}"#,
                "m.list[1].many[0] must not be a list.",
            ),
            (
                r#"{"list":[{},{"many":[4294967296]}]}"#,
                "m.list.many has the wrong JSON type.",
            ),
            (
                r#"{"list":[{},{"text":7}]}"#,
                "m.list.text has the wrong JSON type.",
            ),
            (
                r#"{"list":[{},{"size":1,"size":2}]}"#,
                "m.list[1].size appears twice.",
            ),
            (
                r#"{"list":[{},{"Size":1}]}"#,
                "m.list[1].Size is not supported: why.",
            ),
            (r#"{"inner":[]}"#, "m.inner has the wrong JSON type."),
            (r#"[]"#, "m has the wrong JSON type."),
            (r#"{"#, "The request body must be one JSON object, the m."),
            (
                r#"{"inner":{"wait":"-1s"}}"#,
                "The duration must not be negative.",
            ),
            (
                r#"{"labels":{"A":""}}"#,
                "A label has at most 63 characters in its key and in its value. They hold lowercase letters, digits, underscores and dashes, and a key begins with a letter.",
            ),
        ] {
            assert_eq!(read(body).unwrap_err(), reason, "{body}");
        }
    }

    #[test]
    fn a_mask_changes_only_what_it_names() {
        let object = |v: Value| match v {
            Value::Object(m) => m,
            _ => unreachable!(),
        };
        let stored = object(json!({"inner":{"size":1,"text":"a"},"labels":{"a":"b"}}));
        let given = object(json!({"inner":{"text":"b"}}));
        let merged = merge(
            "inner.text,inner.size,labels",
            &["inner", "labels"],
            OUTER,
            &stored,
            &given,
        );
        assert_eq!(
            Value::Object(merged.unwrap()),
            json!({"inner":{"text":"b"}})
        );
        for (mask, reason) in [
            ("", "updateMask must name the fields to change, at most 32."),
            (
                "list",
                "updateMask: list cannot be changed. The fields that can are inner.",
            ),
            (
                "inner.none",
                "updateMask: inner.none does not name a field.",
            ),
        ] {
            let refused = merge(mask, &["inner"], OUTER, &stored, &given).unwrap_err();
            assert_eq!(refused.message, reason);
        }
    }
}
