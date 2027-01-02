//! Dictionary metadata and original entry text. No feed processing.
use super::{Fields, Input, Lookup, Projection, Raw, Result, attach, read};
use crate::{
    raw::Fault,
    store::{Row, write},
};
use regex::Regex;
use rusqlite::{Connection, Transaction};
use serde::de::{Deserialize, Deserializer, IgnoredAny, MapAccess, Visitor};
use std::sync::LazyLock;

const PART: &str = "dictionaryEntries";
const PART_CHARS: usize = 10240;

pub(super) fn init(doc: &mut Fields) {
    doc.insert("references".into(), Raw::Array(vec![]));
}

fn references(row: &Row) -> usize {
    match row.document.get("references") {
        Some(Raw::Array(items)) => items.len(),
        _ => 0,
    }
}

pub(super) fn released(_: &mut Lookup, _: &Transaction, row: &mut Row) -> Result<()> {
    let count = references(row);
    if count > 0 {
        return Err(attach::fault(
            "conflict",
            "",
            format!("{} {} is in use by {count} feed(s).", row.kind, row.id),
        )
        .into());
    }
    Ok(())
}

pub(super) fn same_language(_: &mut Lookup, _: &Transaction, old: &Row, new: &Row) -> Result<()> {
    if references(old) > 0 && old.document.get("language") != new.document.get("language") {
        return Err(attach::fault(
            "validation",
            "",
            "language: a feed refers to the dictionary.",
        )
        .into());
    }
    Ok(())
}

pub(super) fn drop_entries(_: &mut Lookup, tx: &Transaction, row: &mut Row) -> Result<()> {
    Ok(write::delete_children(
        tx,
        &row.service,
        &row.region,
        &row.id,
        &[PART],
    )?)
}

fn entries(db: &Connection, row: &Row) -> Result<String> {
    let mut text = String::new();
    for part in read::list(db, &row.service, &row.region, PART, &row.id)? {
        text.push_str(attach::text(&part.document, "entries"));
    }
    Ok(text)
}

pub(super) fn export(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let (row, _) = q.lookup(attach::resource(q, "dictionary")?)?;
    attach::reply(q, &serde_json::json!({"entries":entries(q.db,&row)?}))
}

pub(super) fn keep(q: &mut Lookup, tx: &Transaction, row: &mut Row) -> Result<()> {
    let sent = row.document.remove("entries");
    let language = attach::text(&row.document, "language");
    let Some(Raw::String(text)) = sent else {
        // A language-only change must still validate the saved pronunciations.
        return Ok(validate(&entries(tx, row)?, language)?);
    };
    validate(&text, language)?;
    drop_entries(q, tx, row)?;
    let mut chars = text.chars();
    for index in 0.. {
        let chunk: String = chars.by_ref().take(PART_CHARS).collect();
        if chunk.is_empty() {
            break;
        }
        let id = index.to_string();
        let part = Row {
            service: row.service.clone(),
            region: row.region.clone(),
            kind: PART.into(),
            parent: row.id.clone(),
            id: id.clone(),
            name: id.clone(),
            arn: format!("{}/entries/{id}", row.arn),
            seq: write::next_seq(tx)?,
            document: Fields::from([
                ("part".into(), Raw::String(id)),
                ("entries".into(), Raw::String(chunk)),
            ]),
            ..Default::default()
        };
        // The enclosing dictionary write checks the combined budget.
        write::insert_unchecked(tx, &part)?;
    }
    Ok(())
}

// Decode in wire order like Go's typed struct. A later duplicate key must
// not hide an earlier type error, even if the final value would be valid.
#[derive(Default)]
struct Entry {
    content: String,
    sounds: Vec<Option<String>>,
}

impl<'de> Deserialize<'de> for Entry {
    fn deserialize<D: Deserializer<'de>>(decoder: D) -> std::result::Result<Self, D::Error> {
        struct FieldsVisitor;
        impl<'de> Visitor<'de> for FieldsVisitor {
            type Value = Entry;
            fn expecting(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {
                f.write_str("a dictionary entry")
            }
            fn visit_map<M: MapAccess<'de>>(
                self,
                mut map: M,
            ) -> std::result::Result<Entry, M::Error> {
                let mut entry = Entry::default();
                while let Some(key) = map.next_key::<String>()? {
                    if key.eq_ignore_ascii_case("content") {
                        if let Some(content) = map.next_value::<Option<String>>()? {
                            entry.content = content;
                        }
                    } else if key.eq_ignore_ascii_case("sounds_like") {
                        entry.sounds = map
                            .next_value::<Option<Vec<Option<String>>>>()?
                            .unwrap_or_default();
                    } else {
                        map.next_value::<IgnoredAny>()?;
                    }
                }
                Ok(entry)
            }
        }
        decoder.deserialize_map(FieldsVisitor)
    }
}

fn malformed() -> Fault {
    Fault::invalid(
        "entries: expected a JSON array of objects with a content and an optional list sounds_like.",
    )
}

fn validate(text: &str, language: &str) -> attach::Checked {
    static LATIN: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^[\p{Latin}\p{Common}\p{Inherited}]*$").unwrap());
    static ARABIC: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^[\p{Arabic}\p{Common}\p{Inherited}]*$").unwrap());
    if text.is_empty() {
        return Ok(());
    }
    let allowed = if language == "ara" { &ARABIC } else { &LATIN };
    let items: Vec<Option<Entry>> = serde_json::from_str(text).map_err(|_| malformed())?;
    for (i, item) in items.into_iter().enumerate() {
        let Entry { content, sounds } = item.unwrap_or_default();
        if content.trim().is_empty() {
            return Err(Fault::invalid(format!("entries: entry {i} has no content.")).into());
        }
        for sound in sounds {
            let sound = sound.unwrap_or_default();
            if sound.trim().is_empty() {
                return Err(
                    Fault::invalid(format!("entries: entry {i} has a blank sounds_like.")).into(),
                );
            }
            if !allowed.is_match(&sound) {
                return Err(Fault::invalid(format!("entries: a sounds_like of entry {i} has characters outside the script of the language {language}.")).into());
            }
        }
    }
    Ok(())
}
