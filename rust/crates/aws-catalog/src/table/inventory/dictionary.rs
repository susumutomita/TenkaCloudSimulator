//! Dictionary text is stored separately so it never appears in the parent response.
use super::{Attachment, Fields, Hook, Input, Lookup, Projection, Raw, Result, attach, read};
use crate::{
    raw::Fault,
    store::{Row, write},
};
use regex::Regex;
use rusqlite::Transaction;
use std::sync::LazyLock;
const PART: &str = "dictionaryEntries";
pub(crate) const HOOKS: &[Attachment] = &[
    (
        "elementalinference.Resources.dictionary.initDocument",
        Hook::Document(|doc| {
            doc.insert("references".into(), Raw::Array(vec![]));
        }),
    ),
    (
        "elementalinference.CreateDictionary.check",
        Hook::Check(tags),
    ),
    (
        "elementalinference.CreateDictionary.record",
        Hook::Stored(save),
    ),
    (
        "elementalinference.UpdateDictionary.checkUpdate",
        Hook::Update(language),
    ),
    (
        "elementalinference.UpdateDictionary.record",
        Hook::Stored(save),
    ),
    (
        "elementalinference.DeleteDictionary.checkDelete",
        Hook::Stored(released),
    ),
    (
        "elementalinference.DeleteDictionary.record",
        Hook::Stored(clear),
    ),
    (
        "elementalinference.ExportDictionaryEntries.handle",
        Hook::Handle(export),
    ),
];
fn tags(doc: &mut Fields) -> attach::Checked {
    if let Some(Raw::Object(tags)) = doc.get("tags")
        && tags
            .keys()
            .any(|k| k.get(..4).is_some_and(|v| v.eq_ignore_ascii_case("aws:")))
    {
        return Err(invalid("Tag keys starting with aws: are reserved."));
    }
    Ok(())
}

fn references(row: &Row) -> usize {
    match row.document.get("references") {
        Some(Raw::Array(a)) => a.len(),
        _ => 0,
    }
}

fn language(_: &mut Lookup, _: &Transaction, old: &Row, new: &Row) -> Result<()> {
    if references(old) > 0 && old.document.get("language") != new.document.get("language") {
        return Err(invalid("language: a feed refers to the dictionary.").into());
    }
    Ok(())
}

fn released(_: &mut Lookup, _: &Transaction, row: &mut Row) -> Result<()> {
    let count = references(row);
    if count > 0 {
        return Err(attach::fault(
            "conflict",
            "",
            format!("dictionary {} is in use by {count} feed(s).", row.id),
        )
        .into());
    }
    Ok(())
}

fn clear(_: &mut Lookup, tx: &Transaction, row: &mut Row) -> Result<()> {
    write::delete_children(tx, &row.service, &row.region, &row.id, &[PART])?;
    Ok(())
}

fn entries(db: &rusqlite::Connection, row: &Row) -> Result<String> {
    let parts = read::list(db, &row.service, &row.region, PART, &row.id)?;
    Ok(parts
        .iter()
        .map(|p| attach::text(&p.document, "entries"))
        .collect())
}

fn export(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let (row, _) = q.lookup(attach::resource(q, "dictionary")?)?;
    Ok(Fields::from([(
        "entries".into(),
        Raw::String(entries(q.db, &row)?),
    )]))
}

fn save(q: &mut Lookup, tx: &Transaction, row: &mut Row) -> Result<()> {
    let language = attach::text(&row.document, "language").to_owned();
    let Some(Raw::String(text)) = row.document.remove("entries") else {
        return validate(&entries(tx, row)?, &language);
    };
    validate(&text, &language)?;
    clear(q, tx, row)?;
    // The Go store uses character offsets, including for non-BMP text.
    for (i, chunk) in text.chars().collect::<Vec<_>>().chunks(10240).enumerate() {
        let id = i.to_string();
        let part = Row {
            service: row.service.clone(),
            region: row.region.clone(),
            kind: PART.into(),
            parent: row.id.clone(),
            id: id.clone(),
            name: id.clone(),
            arn: format!("{}/entries/{id}", row.arn),
            document: Fields::from([
                ("part".into(), Raw::String(id)),
                ("entries".into(), Raw::String(chunk.iter().collect())),
            ]),
            seq: write::next_seq(tx)?,
            ..Default::default()
        };
        write::insert_unchecked(tx, &part)?;
    }
    Ok(())
}

#[derive(Default)]
struct Entry {
    content: Option<String>,
    sounds_like: Option<Vec<Option<String>>>,
}

// Visit every member in input order. An invalid earlier occurrence must
// still fail when a second occurrence of the same key is well typed.
impl<'de> serde::Deserialize<'de> for Entry {
    fn deserialize<D: serde::Deserializer<'de>>(decoder: D) -> std::result::Result<Self, D::Error> {
        struct Object;
        impl<'de> serde::de::Visitor<'de> for Object {
            type Value = Entry;
            fn expecting(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {
                f.write_str("a dictionary entry object")
            }
            fn visit_map<M: serde::de::MapAccess<'de>>(
                self,
                mut map: M,
            ) -> std::result::Result<Entry, M::Error> {
                let mut entry = Entry::default();
                while let Some(key) = map.next_key::<String>()? {
                    // Long s and Kelvin sign also fold to ASCII in Go field names.
                    match key
                        .replace('ſ', "s")
                        .replace('K', "k")
                        .to_ascii_lowercase()
                        .as_str()
                    {
                        "content" => {
                            if let Some(content) = map.next_value::<Option<String>>()? {
                                entry.content = Some(content);
                            }
                        }
                        "sounds_like" => entry.sounds_like = map.next_value()?,
                        _ => {
                            map.next_value::<serde::de::IgnoredAny>()?;
                        }
                    }
                }
                Ok(entry)
            }
        }
        decoder.deserialize_map(Object)
    }
}

fn validate(text: &str, language: &str) -> Result<()> {
    if text.is_empty() {
        return Ok(());
    }
    static LATIN: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"[^\p{Latin}\p{Common}\p{Inherited}]").unwrap());
    static ARABIC: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"[^\p{Arabic}\p{Common}\p{Inherited}]").unwrap());
    let excluded = if language == "ara" { &ARABIC } else { &LATIN };
    let malformed = || {
        invalid(
            "entries: expected a JSON array of objects with a content and an optional list sounds_like.",
        )
    };
    let items: Vec<Option<Entry>> = serde_json::from_str(text).map_err(|_| malformed())?;
    for (i, item) in items.into_iter().enumerate() {
        let item = item.unwrap_or_default();
        if item.content.unwrap_or_default().trim().is_empty() {
            return Err(invalid(format!("entries: entry {i} has no content.")).into());
        }
        for sound in item.sounds_like.unwrap_or_default() {
            let sound = sound.unwrap_or_default();
            if sound.trim().is_empty() {
                return Err(invalid(format!("entries: entry {i} has a blank sounds_like.")).into());
            }
            if excluded.is_match(&sound) {
                return Err(invalid(format!("entries: a sounds_like of entry {i} has characters outside the script of the language {language}.")).into());
            }
        }
    }
    Ok(())
}

fn invalid(message: impl Into<String>) -> crate::value::Failure {
    Fault::invalid(message).into()
}
