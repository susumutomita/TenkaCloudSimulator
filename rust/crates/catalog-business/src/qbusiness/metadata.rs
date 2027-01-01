//! The document of one S3 object and its metadata file, held to the rules of
//! a document that a request carries.
use super::{
    attributes::{invalid, reserved},
    documents::Document,
    settings::{Settings, folded},
};
use serde::de::IgnoredAny;
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::text,
    dispatch::Fields,
    handover::quote,
    model::Model,
    raw::{Fault, Raw, json_object, normalize},
    value::{Canonical, Failure, decode},
};

/// Why an object gives no document.
#[derive(Debug)]
pub struct Refusal {
    pub reason: Fault,
    /// Its metadata has, or may have, an access control list, which answers
    /// cannot enforce: an earlier version of the document has to go too.
    pub restricted: bool,
    /// The document that the metadata names.
    pub id: String,
}
impl From<Failure> for Refusal {
    fn from(reason: Failure) -> Self {
        Self {
            reason: reason.fault,
            restricted: false,
            id: String::new(),
        }
    }
}

/// Read a metadata file. Only the documented members remain.
fn members(key: &str, file: &[u8]) -> Result<Fields, Refusal> {
    let broken = |restricted| Refusal {
        restricted,
        ..invalid(format!(
            "{key}: the metadata file does not follow the documented structure."
        ))
        .into()
    };
    // A file that is not valid JSON may hold an access control list.
    if serde_json::from_slice::<IgnoredAny>(&normalize(file)).is_err() {
        return Err(broken(true));
    }
    if file.trim_ascii() == b"null" {
        return Err(broken(false));
    }
    let members = json_object(file).map_err(|_| broken(true))?;
    if members
        .keys()
        .any(|name| folded(name) == "accesscontrollist")
    {
        return Err(Refusal {
            reason: Fault::invalid(format!(
                "{key}: anonymous applications ingest documents without access control lists."
            )),
            restricted: true,
            id: text(&members, "DocumentId").into(),
        });
    }
    if members.values().any(overflows) {
        return Err(broken(true));
    }
    let fits = |(name, value): (&String, &Raw)| {
        matches!(
            (folded(name).as_str(), value),
            (_, Raw::Null)
                | ("documentid" | "title" | "contenttype", Raw::String(_))
                | ("attributes", Raw::Object(_))
        ) || !matches!(
            folded(name).as_str(),
            "documentid" | "title" | "contenttype" | "attributes"
        )
    };
    if !members.iter().all(fits) {
        return Err(broken(false));
    }
    for (name, value) in &members {
        let empty = matches!(value, Raw::Null) || matches!(value, Raw::String(s) if s.is_empty());
        if empty
            || !matches!(
                name.as_str(),
                "DocumentId" | "Title" | "ContentType" | "Attributes"
            )
        {
            return Err(invalid(format!(
                "{key}: the metadata file has an empty or unknown member {}.",
                quote(name)
            ))
            .into());
        }
    }
    Ok(members)
}

/// A number that no double holds is not valid to the reader of the members.
fn overflows(value: &Raw) -> bool {
    match value {
        Raw::Number(number) => number.parse::<f64>().is_ok_and(f64::is_infinite),
        Raw::Array(items) => items.iter().any(overflows),
        Raw::Object(fields) => fields.values().any(overflows),
        _ => false,
    }
}

/// The content type that the documented extensions stand for.
fn by_extension(key: &str) -> Option<&'static str> {
    let name = key.rsplit('/').next().unwrap_or(key);
    let (_, extension) = name.rsplit_once('.')?;
    [
        ("txt", "PLAIN_TEXT"),
        ("md", "MD"),
        ("csv", "CSV"),
        ("json", "JSON"),
    ]
    .into_iter()
    .find(|(known, _)| extension.eq_ignore_ascii_case(known))
    .map(|(_, kind)| kind)
}

pub fn document(
    model: &Model,
    settings: &Settings,
    key: &str,
    data: &[u8],
    metadata: Option<&[u8]>,
) -> Result<Document, Refusal> {
    let file = match metadata {
        Some(file) => members(key, file)?,
        None => Fields::new(),
    };
    let string = |text: &str| Raw::String(text.into());
    let id = match text(&file, "DocumentId") {
        "" => format!("s3://{}/{key}", settings.bucket),
        id => id.into(),
    };
    let kind = match text(&file, "ContentType") {
        "" => by_extension(key).ok_or_else(|| {
            invalid(format!(
                "{key}: the simulator indexes only .txt, .md, .csv and .json files."
            ))
        })?,
        kind => kind,
    };
    let attribute = |name: &str, member: &str, value: Raw| {
        Raw::Object(Fields::from([
            ("name".into(), string(name)),
            (
                "value".into(),
                Raw::Object(Fields::from([(member.into(), value)])),
            ),
        ]))
    };
    let mut attributes = Vec::new();
    if let Some(Raw::Object(given)) = file.get("Attributes") {
        for (name, value) in given {
            let member = match value {
                Raw::Null => None,
                Raw::String(text) if text.is_empty() => None,
                Raw::Array(items) if items.is_empty() => None,
                _ if reserved(name) == Some("dateValue") => Some("dateValue"),
                Raw::Number(_) => Some("longValue"),
                Raw::Array(_) => Some("stringListValue"),
                _ => Some("stringValue"),
            };
            let Some(member) = member else {
                return Err(invalid(format!(
                    "{key}: the metadata attribute {} has no value.",
                    quote(name)
                ))
                .into());
            };
            attributes.push(attribute(name, member, value.clone()));
        }
    }
    for field in &settings.fields {
        attributes.push(attribute(field, "stringValue", string(&id)));
    }
    let mut wire = Fields::from([
        ("id".into(), Raw::String(id)),
        ("contentType".into(), string(kind)),
    ]);
    if let Some(title) = file.get("Title") {
        wire.insert("title".into(), title.clone());
    }
    if !attributes.is_empty() {
        wire.insert("attributes".into(), Raw::Array(attributes));
    }
    // The content is put in after the official shape was checked, so it is
    // not copied as Base64.
    let content = Fields::from([("blob".into(), string(""))]);
    wire.insert("content".into(), Raw::Object(content));
    let mut decoded = decode(model, "Document", &Raw::Object(wire), key, &BTreeMap::new())?;
    if let Canonical::Object(decoded) = &mut decoded {
        let content = BTreeMap::from([("blob".into(), Canonical::Blob(data.to_vec()))]);
        decoded.insert("content".into(), Canonical::Object(content));
    }
    Ok(Document::ingested(&decoded, key)?)
}
