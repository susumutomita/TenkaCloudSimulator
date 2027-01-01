//! Checks that data is a gzip-compressed pprof profile.
//! https://github.com/google/pprof/blob/main/proto/profile.proto
use crate::protowire::{Element, Malformed, each};
use std::collections::HashSet;
use std::io::Read;

pub const MAX_CONTENT: usize = 1 << 20;
const MAX_PROFILE: u64 = 8 << 20;

/// The collection time in Unix nanoseconds that the profile holds, or 0.
pub fn recorded(data: &[u8]) -> Result<i64, String> {
    if data.is_empty() || data.len() > MAX_CONTENT {
        return Err(
            "profileBytes must hold a gzip-compressed pprof profile of at most 1 MiB.".into(),
        );
    }
    let mut head = flate2::read::GzDecoder::new(data);
    if head.header().is_none() {
        return Err("profileBytes is not gzip data.".into());
    }
    let mut raw = Vec::new();
    // Gzip data may have more than one member.
    flate2::read::MultiGzDecoder::new(data)
        .take(MAX_PROFILE + 1)
        .read_to_end(&mut raw)
        .map_err(|_| "profileBytes is not complete gzip data.")?;
    drop(head.read(&mut []));
    if raw.len() as u64 > MAX_PROFILE {
        return Err("The decompressed profile is larger than 8 MiB.".into());
    }
    profile(&raw).map_err(|e| format!("profileBytes does not hold a pprof profile: {e}."))
}

/// What a field holds: a plain number, a value of a sample, a text, an index
/// of the string table, the ID of an entry, or a message.
#[derive(Clone, Copy)]
enum Kind {
    Number,
    Values,
    Text,
    String,
    Strings,
    Mapping,
    Locations,
    Function,
    Message(&'static [(u64, Kind)]),
}
use Kind::{Function, Locations, Mapping, Message, Number, Strings, Text, Values};

const VALUE_TYPE: Kind = Message(&[(1, Kind::String), (2, Kind::String)]);
const LABEL: Kind = Message(&[
    (1, Kind::String),
    (2, Kind::String),
    (3, Number),
    (4, Kind::String),
]);
const LINE: Kind = Message(&[(1, Function), (2, Number), (3, Number)]);
const PROFILE: &[(u64, Kind)] = &[
    (1, VALUE_TYPE),
    (2, Message(&[(1, Locations), (2, Values), (3, LABEL)])),
    (
        3,
        Message(&[
            (1, Number),
            (2, Number),
            (3, Number),
            (4, Number),
            (5, Kind::String),
            (6, Kind::String),
            (7, Number),
            (8, Number),
            (9, Number),
            (10, Number),
        ]),
    ),
    (
        4,
        Message(&[
            (1, Number),
            (2, Mapping),
            (3, Number),
            (4, LINE),
            (5, Number),
        ]),
    ),
    (
        5,
        Message(&[
            (1, Number),
            (2, Kind::String),
            (3, Kind::String),
            (4, Kind::String),
            (5, Number),
        ]),
    ),
    (6, Text),
    (7, Kind::String),
    (8, Kind::String),
    (9, Number),
    (10, Number),
    (11, VALUE_TYPE),
    (12, Number),
    (13, Strings),
    (14, Kind::String),
    (15, Kind::String),
];

const STRINGS: &str = "the string table must start with an empty string";
const IDS: &str = "mapping, location and function IDs must be unique and nonzero";
const REFERENCE: &str = "an entry refers to a missing string, mapping, location or function";
const VALUES: &str = "a sample does not have one value for each sample type";

#[derive(Debug)]
struct Wrong(String);
impl From<Malformed> for Wrong {
    fn from(error: Malformed) -> Self {
        Self(error.to_string())
    }
}
impl From<&str> for Wrong {
    fn from(error: &str) -> Self {
        Self(error.into())
    }
}

/// What the first pass finds, so that the second can check every reference in
/// whatever order the entries are.
#[derive(Default)]
struct Tables {
    types: usize,
    strings: u64,
    values: usize,
    mappings: HashSet<u64>,
    locations: HashSet<u64>,
    functions: HashSet<u64>,
    recorded: i64,
}

fn profile(raw: &[u8]) -> Result<i64, String> {
    let mut tables = Tables::default();
    each(raw, |e| tables.index(&e)).map_err(|Wrong(e)| e)?;
    if tables.strings == 0 {
        return Err(STRINGS.into());
    }
    each(raw, |e| {
        tables.values = 0;
        tables.check(&e, PROFILE)?;
        if e.number == 2 && tables.values != tables.types {
            return Err(VALUES.into());
        }
        Ok(())
    })
    .map_err(|Wrong(e)| e)?;
    Ok(tables.recorded)
}

fn add(ids: &mut HashSet<u64>, entry: &Element<'_>) -> Result<(), Wrong> {
    if entry.wire != 2 {
        return Err(Malformed.into());
    }
    let mut id = 0;
    each(entry.data, |e| {
        if e.number == 1 {
            id = e.value;
        }
        Ok::<_, Wrong>(())
    })?;
    if id == 0 || !ids.insert(id) {
        return Err(IDS.into());
    }
    Ok(())
}

impl Tables {
    fn index(&mut self, e: &Element<'_>) -> Result<(), Wrong> {
        match e.number {
            1 => self.types += 1,
            3 => add(&mut self.mappings, e)?,
            4 => add(&mut self.locations, e)?,
            5 => add(&mut self.functions, e)?,
            6 => {
                if self.strings == 0 && !e.data.is_empty() {
                    return Err(STRINGS.into());
                }
                self.strings += 1;
            }
            9 => self.recorded = e.value as i64,
            _ => {}
        }
        Ok(())
    }

    /// Skips the fields that a newer profile.proto may add.
    fn check(&mut self, e: &Element<'_>, fields: &[(u64, Kind)]) -> Result<(), Wrong> {
        let Some((_, kind)) = fields.iter().find(|(number, _)| *number == e.number) else {
            return Ok(());
        };
        match kind {
            Message(inner) if e.wire == 2 => {
                return each(e.data, |child| self.check(&child, inner));
            }
            Text if e.wire == 2 => return Ok(()),
            Message(_) | Text => return Err(Malformed.into()),
            Values | Locations | Strings => {}
            _ if e.wire != 0 => return Err(Malformed.into()),
            _ => {}
        }
        e.numbers(|v| {
            let found = match kind {
                Values => {
                    self.values += 1;
                    true
                }
                Kind::String | Strings => v < self.strings,
                // Only the mapping of a location may be absent.
                Mapping => v == 0 || self.mappings.contains(&v),
                Locations => self.locations.contains(&v),
                Function => self.functions.contains(&v),
                _ => true,
            };
            if found { Ok(()) } else { Err(REFERENCE.into()) }
        })
    }
}
