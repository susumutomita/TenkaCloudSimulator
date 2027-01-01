//! The interactions of an import: the fields that the schema of the dataset
//! gives, and the rows of the CSV object that follow it. Every reason here is
//! the failure reason of the job.
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{csv, handover::quote, personalize::member, raw::Raw};

/// The most interactions that a dataset holds here. Not a limit of AWS.
pub const MAX_ROWS: usize = 100_000;
const LONGEST_ID: usize = 256;
/// The last second of the year 9999.
const LAST_SECOND: i64 = 253_402_300_799;

type Reason<T> = Result<T, String>;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Kind {
    String,
    Int,
    Long,
    Float,
    Double,
    Boolean,
}
impl Kind {
    fn named(name: &str) -> Option<Self> {
        Some(match name {
            "string" => Self::String,
            "int" => Self::Int,
            "long" => Self::Long,
            "float" => Self::Float,
            "double" => Self::Double,
            "boolean" => Self::Boolean,
            _ => return None,
        })
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Field {
    kind: Kind,
    nullable: bool,
}

/// A primitive type, or a union of null and one primitive type.
fn field(kind: Option<&Raw>) -> Option<Field> {
    match kind? {
        Raw::String(name) => Some(Field {
            kind: Kind::named(name)?,
            nullable: false,
        }),
        Raw::Array(union) => {
            let [Raw::String(first), Raw::String(second)] = union.as_slice() else {
                return None;
            };
            let name = match (first.as_str(), second.as_str()) {
                ("null", name) | (name, "null") => name,
                _ => return None,
            };
            Some(Field {
                kind: Kind::named(name)?,
                nullable: true,
            })
        }
        _ => None,
    }
}

/// The fields of a stored Avro record that the import can read.
pub fn fields(schema: &str) -> Reason<BTreeMap<String, Field>> {
    let Some(Raw::Array(declared)) = tenka_sim_aws_catalog::raw::json_object(schema.as_bytes())
        .ok()
        .and_then(|record| member(&record, "fields").cloned())
    else {
        return Err("The dataset schema is not a valid Avro record.".into());
    };
    let mut fields = BTreeMap::new();
    for item in &declared {
        let Raw::Object(item) = item else {
            return Err("The dataset schema is not a valid Avro record.".into());
        };
        let name = match member(item, "name") {
            Some(Raw::String(name)) => name.as_str(),
            _ => "",
        };
        let Some(field) = field(member(item, "type")) else {
            return Err(format!(
                "The schema field {name} has a type the simulator cannot import; use a primitive type or a union of null and one primitive."
            ));
        };
        fields.insert(name.to_owned(), field);
    }
    for (name, kind, shown) in [
        ("USER_ID", Kind::String, "string"),
        ("ITEM_ID", Kind::String, "string"),
        ("TIMESTAMP", Kind::Long, "long"),
    ] {
        let needed = Field {
            kind,
            nullable: false,
        };
        if fields.get(name) != Some(&needed) {
            return Err(format!(
                "An Interactions schema needs the field {name} of type {shown}."
            ));
        }
    }
    if fields
        .get("EVENT_TYPE")
        .is_some_and(|field| field.kind != Kind::String)
    {
        return Err("The EVENT_TYPE field must be of type string.".into());
    }
    Ok(fields)
}

/// What the count needs of an interaction.
#[derive(Debug, PartialEq, Eq)]
pub struct Event {
    pub user: String,
    pub item: String,
    pub kind: Option<String>,
    pub seconds: i64,
}

/// The rows of an object, at most `limit`. Its first row names the columns,
/// and every value has the type of its field.
pub fn parse(data: &[u8], fields: &BTreeMap<String, Field>, limit: usize) -> Reason<Vec<Event>> {
    let Ok(text) = std::str::from_utf8(data.strip_prefix(b"\xef\xbb\xbf").unwrap_or(data)) else {
        return Err("The CSV file is not valid UTF-8.".into());
    };
    if text.contains('\0') {
        return Err("The CSV file contains a NUL character.".into());
    }
    if text.split('\n').next().unwrap_or_default().contains('"') {
        return Err("The CSV header must not enclose column names in quotation marks.".into());
    }
    let mut records = csv::Reader::new(text, ',');
    let Some(Ok(header)) = records.next() else {
        return Err("The CSV file has no header row.".into());
    };
    let mut columns = Vec::new();
    for (at, name) in header.iter().enumerate() {
        let Some(field) = fields.get(name) else {
            return Err(format!(
                "The CSV column {} is not a field of the dataset schema.",
                quote(name)
            ));
        };
        if header[..at].contains(name) {
            return Err(format!(
                "The CSV header repeats the column {}.",
                quote(name)
            ));
        }
        columns.push((name.as_str(), field));
    }
    for (name, field) in fields {
        if !field.nullable && !header.contains(name) {
            return Err(format!(
                "The CSV file has no column for the required schema field {name}."
            ));
        }
    }
    let mut events = Vec::new();
    for (line, record) in (2..).zip(records) {
        let Ok(record) = record else {
            return Err(format!("The CSV file is malformed near line {line}."));
        };
        if events.len() >= limit {
            return Err(format!(
                "The dataset would hold more than {MAX_ROWS} interactions, the simulator's limit."
            ));
        }
        let mut event = Event {
            user: String::new(),
            item: String::new(),
            kind: None,
            seconds: 0,
        };
        for (&(name, field), value) in columns.iter().zip(record) {
            check(field, name, &value).map_err(|reason| format!("Line {line}: {reason}"))?;
            match name {
                "USER_ID" => event.user = value,
                "ITEM_ID" => event.item = value,
                "EVENT_TYPE" => event.kind = Some(value).filter(|kind| !kind.is_empty()),
                "TIMESTAMP" => event.seconds = value.parse().unwrap_or_default(),
                _ => {}
            }
        }
        events.push(event);
    }
    Ok(events)
}

/// One value against the field of its column.
fn check(field: &Field, name: &str, value: &str) -> Reason<()> {
    let id = matches!(name, "USER_ID" | "ITEM_ID");
    if value.is_empty() {
        if field.nullable || field.kind == Kind::String && !id {
            return Ok(());
        }
        return Err(format!("{name} is empty."));
    }
    if value.chars().any(char::is_control) {
        return Err(format!("{name} contains a control character."));
    }
    match field.kind {
        Kind::String if id && value.chars().count() > LONGEST_ID => {
            Err(format!("{name} is longer than {LONGEST_ID} characters."))
        }
        Kind::String => Ok(()),
        Kind::Int | Kind::Long => {
            let number = value
                .parse::<i64>()
                .ok()
                .filter(|&number| field.kind == Kind::Long || i32::try_from(number).is_ok());
            match number {
                None if field.kind == Kind::Int => Err(format!("{name} is not an int.")),
                None => Err(format!("{name} is not an long.")),
                Some(number) if name == "TIMESTAMP" && !(0..=LAST_SECOND).contains(&number) => Err(
                    format!("TIMESTAMP must be Unix epoch seconds between 0 and {LAST_SECOND}."),
                ),
                Some(_) => Ok(()),
            }
        }
        Kind::Float | Kind::Double => {
            if finite(value) {
                Ok(())
            } else {
                Err(format!("{name} is not a finite number."))
            }
        }
        Kind::Boolean => {
            if matches!(value, "True" | "False" | "true" | "false" | "1" | "0") {
                Ok(())
            } else {
                Err(format!("{name} is not a boolean (True, False, 1 or 0)."))
            }
        }
    }
}

/// Whether a text is a finite number in decimal or hexadecimal digits, which
/// single underscores may part.
fn finite(text: &str) -> bool {
    let unsigned = text.strip_prefix(['+', '-']).unwrap_or(text);
    let hex = unsigned
        .strip_prefix("0x")
        .or_else(|| unsigned.strip_prefix("0X"));
    let digits = hex.unwrap_or(unsigned);
    let parted = digits.contains('_');
    if parted {
        let digit = |b: &u8| match hex {
            Some(_) => b.is_ascii_hexdigit(),
            None => b.is_ascii_digit(),
        };
        let bytes = digits.as_bytes();
        let fits = bytes.iter().enumerate().all(|(at, &byte)| {
            byte != b'_'
                || (at
                    .checked_sub(1)
                    .map_or(hex.is_some(), |at| digit(&bytes[at]))
                    && bytes.get(at + 1).is_some_and(digit))
        });
        if !fits {
            return false;
        }
    }
    let digits = digits.replace('_', "");
    match hex {
        Some(_) => hexadecimal(&digits),
        None => digits.parse::<f64>().is_ok_and(f64::is_finite) && !digits.starts_with(['+', '-']),
    }
}

/// Hexadecimal digits with a point and the binary exponent that they need.
fn hexadecimal(text: &str) -> bool {
    let Some((mantissa, exponent)) = text.split_once(['p', 'P']) else {
        return false;
    };
    let (whole, part) = mantissa.split_once('.').unwrap_or((mantissa, ""));
    let digits = format!("{whole}{part}");
    let power = exponent.strip_prefix(['+', '-']).unwrap_or(exponent);
    if digits.is_empty()
        || !digits.bytes().all(|b| b.is_ascii_hexdigit())
        || power.is_empty()
        || !power.bytes().all(|b| b.is_ascii_digit())
    {
        return false;
    }
    let significant = digits.trim_start_matches('0');
    if significant.is_empty() {
        return true;
    }
    // The highest bit must stay below 2^1024, also when the 53 bits that a
    // number keeps are rounded up.
    let top = significant.chars().chain(std::iter::repeat('0')).take(16);
    let top = u64::from_str_radix(&top.collect::<String>(), 16).unwrap_or(u64::MAX);
    let zeros = top.leading_zeros();
    let power = exponent
        .parse::<i64>()
        .unwrap_or(if exponent.starts_with('-') {
            i64::MIN / 2
        } else {
            i64::MAX / 2
        });
    let highest = 4 * (significant.len() as i64 - part.len() as i64) - 1 - i64::from(zeros);
    match highest.saturating_add(power) {
        1023 => (top << zeros) >> 10 != (1 << 54) - 1,
        highest => highest < 1023,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn numbers_are_read_like_the_literals_of_go() {
        for text in [
            "1",
            "-.5",
            "+5.",
            "1e300",
            "1_000.5_0",
            "0x1p-2",
            "-0X_f.8P+3",
            "0x0p99999",
            "0x1.fffffffffffff7p1023",
            "0x.1p1027",
        ] {
            assert!(finite(text), "{text}");
        }
        for text in [
            "",
            ".",
            "1e999",
            "inf",
            "-Infinity",
            "nan",
            "+-1",
            "_1",
            "1_",
            "1__0",
            "1_e5",
            "0x1",
            "0x",
            "0xp1",
            "0x1p",
            "0x1p1024",
            "0x1.fffffffffffffcp1023",
            "1,5",
            " 1",
        ] {
            assert!(!finite(text), "{text}");
        }
    }

    #[test]
    fn a_dataset_takes_no_more_rows_than_its_limit() {
        let fields = fields(
            r#"{"fields":[{"name":"USER_ID","type":"string"},{"name":"ITEM_ID","type":"string"},
                {"name":"TIMESTAMP","type":"long"},{"name":"EVENT_TYPE","type":["null","string"]}]}"#,
        )
        .unwrap();
        let data = b"\xef\xbb\xbfTIMESTAMP,USER_ID,ITEM_ID,EVENT_TYPE\n1,u,i,\n2,u,j,buy\n";
        let events = parse(data, &fields, 2).unwrap();
        assert_eq!(events[0].kind, None);
        assert_eq!(events[1].kind.as_deref(), Some("buy"));
        assert_eq!(
            parse(data, &fields, 1).unwrap_err(),
            "The dataset would hold more than 100000 interactions, the simulator's limit."
        );
    }
}
