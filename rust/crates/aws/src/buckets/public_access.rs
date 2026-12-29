//! Read or update the bucket's public access block without changing the
//! other S3 configuration fields. The caller commits the transaction.
use super::{Failure, Input, Reply, attributes, internal, xml};
use rusqlite::{OptionalExtension, Transaction};
use serde::{Serialize, ser::SerializeMap};
use tenka_sim_rules::{
    buckets::{
        public_access::{self as rules, FIELDS, Operation},
        versioning::BODY_LIMIT,
    },
    store,
};

mod audit;
pub(super) use audit::Audit;
#[cfg(test)]
mod tests;

const ROOT: &str = "PublicAccessBlockConfiguration";
const NS: &str = "http://s3.amazonaws.com/doc/2006-03-01/";

#[derive(Default)]
pub(crate) struct Settings(pub(crate) [bool; 4]);

// The persisted JSON follows Go's struct field order. The CloudTrail record
// uses a sorted JSON object instead, built from the very same settings.
impl Serialize for Settings {
    fn serialize<S: serde::Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        let mut map = s.serialize_map(Some(FIELDS.len()))?;
        for (name, value) in FIELDS.into_iter().zip(self.0) {
            map.serialize_entry(name, &value)?;
        }
        map.end()
    }
}

// Decode in source order. Go's struct decoder ignores unknown fields and
// nulls, but a non-boolean known field is a state error even if repeated.
impl<'de> serde::Deserialize<'de> for Settings {
    fn deserialize<D: serde::Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        struct Fields;
        impl<'de> serde::de::Visitor<'de> for Fields {
            type Value = Settings;
            fn expecting(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
                f.write_str("S3 public access block settings")
            }
            fn visit_map<M: serde::de::MapAccess<'de>>(
                self,
                mut map: M,
            ) -> Result<Settings, M::Error> {
                let mut out = Settings::default();
                while let Some(name) = map.next_key::<String>()? {
                    let folded = name.replace('K', "k").replace('ſ', "s");
                    if let Some(index) = FIELDS
                        .iter()
                        .position(|field| field.eq_ignore_ascii_case(&folded))
                    {
                        if let Some(value) = map.next_value::<Option<bool>>()? {
                            out.0[index] = value;
                        }
                    } else {
                        map.next_value::<serde::de::IgnoredAny>()?;
                    }
                }
                Ok(out)
            }
        }
        d.deserialize_map(Fields)
    }
}

impl Settings {
    fn read(raw: &str) -> Result<Self, Failure> {
        let data = tenka_sim_core::policy::normalize_json(raw.as_bytes());
        serde_json::from_slice::<Option<Self>>(&data)
            .map(Option::unwrap_or_default)
            .map_err(|_| {
                Failure::new(
                    "InternalError",
                    "Public access block state could not be read.",
                )
            })
    }

    fn reply(&self) -> Reply {
        let mut body = format!("{}<{ROOT} xmlns=\"{NS}\">", xml::HEADER);
        for (name, value) in FIELDS.into_iter().zip(self.0) {
            body.push_str(&format!("<{name}>{value}</{name}>"));
        }
        body.push_str(&format!("</{ROOT}>"));
        xml::xml(200, body)
    }
}

// Check the whole XML structure before interpreting any boolean values.
fn fields(input: &[u8]) -> Option<[Option<String>; 4]> {
    let source = xml::content(std::str::from_utf8(input).ok()?)?;
    if source.starts_with('\u{feff}') {
        return None;
    }
    let doc = roxmltree::Document::parse(source).ok()?;
    let root = doc.root_element();
    if doc.descendants().any(|n| n.is_pi())
        || root.tag_name().name() != ROOT
        || !matches!(root.tag_name().namespace(), None | Some("") | Some(NS))
        || root.attributes().len() != 0
        || root.namespaces().any(|ns| ns.name().is_some())
    {
        return None;
    }
    let mut fields: [Option<String>; 4] = Default::default();
    for child in root.children() {
        if child.is_comment() || (child.is_text() && child.text()?.trim().is_empty()) {
            continue;
        }
        if !child.is_element()
            || !matches!(child.tag_name().namespace(), None | Some("") | Some(NS))
            || child.children().any(|n| n.is_element())
            || source[child.range()].split_once('>')?.0.contains('=')
        {
            return None;
        }
        let index = FIELDS.iter().position(|k| *k == child.tag_name().name())?;
        if fields[index].is_some() {
            return None;
        }
        let text: String = child
            .children()
            .filter(|n| n.is_text())
            .filter_map(|n| n.text())
            .collect();
        fields[index] = Some(text.trim().to_owned());
    }
    Some(fields)
}

fn put(request: &Input, audit: Option<&mut Audit>) -> Result<String, Failure> {
    if request.body().len() > BODY_LIMIT {
        return Err(Failure::new("MalformedXML", "Configuration exceeds 4 KiB."));
    }
    attributes::checksums(request.headers(), request.body())?;
    let parsed = fields(request.body()).ok_or_else(rules::malformed)?;
    let settings = Settings(rules::settings(parsed)?);
    if let Some(event) = audit {
        event.note(&settings)?;
    }
    serde_json::to_string(&settings).map_err(|_| internal())
}

pub(super) fn handle(
    tx: &Transaction<'_>,
    name: &str,
    request: &Input,
    params: &[(String, String)],
    audit: Option<&mut Audit>,
) -> Result<Reply, Failure> {
    let op = rules::operation(name, request.method().as_str(), params)?;
    let config = if matches!(op, Operation::Put) {
        Some(put(request, audit)?)
    } else {
        None
    };
    let sql = "SELECT coalesce(c.status,'') FROM buckets b
        LEFT JOIN aws_s3_config c ON c.bucket=b.name WHERE b.name=?";
    let state = tx
        .query_row(sql, [name], |r| r.get::<_, String>(0))
        .optional()
        .map_err(|_| internal())?;
    store::bucket(state)?;
    match op {
        Operation::Get => {
            let raw = tx
                .query_row(
                    "SELECT public_access FROM aws_s3_config WHERE bucket=?",
                    [name],
                    |r| r.get::<_, Option<String>>(0),
                )
                .optional()
                .map_err(|_| internal())?
                .flatten()
                .ok_or_else(|| {
                    Failure::new(
                        "NoSuchPublicAccessBlockConfiguration",
                        "The public access block configuration was not found.",
                    )
                })?;
            Ok(Settings::read(&raw)?.reply())
        }
        Operation::Put => {
            let sql = "INSERT INTO aws_s3_config(bucket,status,public_access) VALUES(?,'',?)
                ON CONFLICT(bucket) DO UPDATE SET public_access=excluded.public_access";
            tx.execute(sql, (name, config.ok_or_else(internal)?))
                .map_err(|_| internal())?;
            Ok(Reply::new(Vec::new()))
        }
        Operation::Delete => {
            tx.execute(
                "UPDATE aws_s3_config SET public_access=NULL WHERE bucket=?",
                [name],
            )
            .map_err(|_| internal())?;
            Ok(http::Response::builder()
                .status(204)
                .body(Vec::new())
                .unwrap())
        }
    }
}
