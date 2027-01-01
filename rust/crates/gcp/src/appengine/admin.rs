//! What a call of the Admin API must satisfy before its method runs, and what
//! the methods share to read one.
use super::model::{Field, MODEL};
use crate::front::{Result, blank, fault, missing, unserved, wrong};
use crate::text::lossy;
use crate::{OWNER, PROJECT};
use base64::{Engine, alphabet::URL_SAFE, engine::GeneralPurpose, engine::general_purpose::NO_PAD};
use http::Request;
use serde::Deserialize;
use serde_json::{Map, Value, value::RawValue};
use std::collections::BTreeMap;
use tenka_sim_rules::gcp::appengine::source::unescape;
use tenka_sim_wire::local::local_unicode;

const MOST_BODY: usize = 256 << 10;

/// The members of a JSON object. The last one of a name counts.
pub type Members<'a> = BTreeMap<String, &'a RawValue>;

/// None when the text is not an object.
pub fn object<'a, T: Deserialize<'a>>(raw: &'a str) -> Option<BTreeMap<String, T>> {
    serde_json::from_str(raw).ok()
}

/// A text, which is empty for null.
pub fn text(raw: &RawValue) -> Option<String> {
    serde_json::from_str::<Option<String>>(raw.get())
        .ok()
        .map(Option::unwrap_or_default)
}

/// A call whose method is served and whose caller is the owner.
pub struct Call<'a> {
    pub subject: &'a str,
    /// The name of the method in the discovery document.
    pub method: &'static str,
    /// The message that the method takes.
    message: Option<&'static str>,
    ids: BTreeMap<&'static str, String>,
    query: BTreeMap<String, String>,
}

pub fn denied() -> crate::front::Fault {
    fault(
        403,
        "PERMISSION_DENIED",
        "The caller does not have permission. Only the configured local project owner may manage this App Engine application; this is not Google IAM.",
    )
}

/// The parameters that every Google API takes.
const SYSTEM: &[&str] = &[
    "alt",
    "prettyPrint",
    "$.xgafv",
    "key",
    "quotaUser",
    "access_token",
    "oauth_token",
    "upload_protocol",
    "uploadType",
    "callback",
    "fields",
];

/// The parameters of a query, without those that are not well formed.
fn parameters(raw: &str) -> BTreeMap<String, Vec<String>> {
    let mut out = BTreeMap::<_, Vec<_>>::new();
    for pair in raw.split('&').filter(|p| !p.is_empty() && !p.contains(';')) {
        let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
        let decoded = |part: &str| unescape(&part.replace('+', " "));
        if let (Some(name), Some(value)) = (decoded(name), decoded(value)) {
            out.entry(lossy(&name)).or_default().push(lossy(&value));
        }
    }
    out
}

impl<'a> Call<'a> {
    /// Another caller or project learns nothing of the application: the
    /// caller is checked before the request.
    pub fn admit<B>(subject: &'a str, request: &Request<B>) -> Result<Self> {
        const NOWHERE: &str = "The requested URL was not found on this simulator.";
        let path = request.uri().path().trim_matches('/');
        let path = path.strip_prefix("appengine/").unwrap_or_default();
        let parts: Option<Vec<String>> = path
            .split('/')
            .map(|part| unescape(part).filter(|p| !p.is_empty()))
            .map(|part| part.map(|p| lossy(&p)))
            .collect();
        let (method, ids) = parts
            .and_then(|parts| MODEL.find(request.method().as_str(), &parts))
            .ok_or_else(|| missing(NOWHERE))?;
        let served = MODEL.methods.get(method).ok_or_else(|| {
            unserved(format!(
                "Method appengine.{method} is not implemented by the simulator."
            ))
        })?;
        if subject.is_empty() {
            return Err(fault(
                401,
                "UNAUTHENTICATED",
                "An authenticated exercise actor is required by this provider.",
            ));
        }
        if subject != OWNER.get() || ids.get("appsId").is_some_and(|id| id != PROJECT.get()) {
            return Err(denied());
        }
        let mut query = BTreeMap::new();
        for (name, mut values) in parameters(request.uri().query().unwrap_or_default()) {
            if !SYSTEM.contains(&name.as_str()) && !served.reads(&name) {
                return Err(wrong(format!("Unknown query parameter {name}.")));
            }
            if values.len() != 1 {
                return Err(wrong(format!("Query parameter {name} must appear once.")));
            }
            query.extend(values.pop().map(|value| (name, value)));
        }
        Ok(Self {
            subject,
            method,
            message: served.request.as_deref(),
            ids,
            query,
        })
    }

    /// The JSON text of a body, for members to read.
    pub fn document(&self, request: &Request<Vec<u8>>) -> Result<String> {
        const FORM: &str = "The request body must be one JSON object.";
        let body = request.body();
        if self.message.is_none() {
            // A body without a length in front of it is not looked at.
            let sent = !body.is_empty() && !request.headers().contains_key("transfer-encoding");
            return if sent {
                Err(wrong("This method takes no request body."))
            } else {
                Ok("{}".into())
            };
        }
        if body.len() > MOST_BODY {
            return Err(wrong("Request bodies are limited to 256 KiB."));
        }
        if blank(body) {
            return Ok("{}".into());
        }
        let body = lossy(body);
        let text = local_unicode(body.as_bytes()).ok_or_else(|| wrong(FORM))?;
        String::from_utf8(text.into_owned())
            .ok()
            .filter(|text| object::<&RawValue>(text).is_some())
            .ok_or_else(|| wrong(FORM))
    }

    /// An ID of the path, empty when the method has none with this name.
    pub fn id(&self, name: &str) -> &str {
        self.ids.get(name).map_or("", String::as_str)
    }

    /// A query parameter, empty when it is not given.
    pub fn parameter(&self, name: &str) -> &str {
        self.query.get(name).map_or("", String::as_str)
    }

    /// The fields of a mask that must be given and may name only these.
    pub fn mask(&self, supported: &[&'static str]) -> Result<Vec<&'static str>> {
        let raw = self.parameter("updateMask");
        if raw.is_empty() {
            return Err(wrong("An update mask is required (updateMask)."));
        }
        raw.split(',')
            .map(|path| {
                let path = path.trim();
                supported.iter().copied().find(|s| *s == path).ok_or_else(|| {
                    wrong(format!(
                        "Update mask field {path} is not supported by the local App Engine simulator; supported: {}.",
                        supported.join(", ")
                    ))
                })
            })
            .collect()
    }

    pub fn page(&self) -> Result<Page> {
        let size = match self.parameter("pageSize") {
            "" => 0,
            raw => raw
                .parse::<i64>()
                .ok()
                .and_then(|n| usize::try_from(n).ok())
                .ok_or_else(|| wrong("pageSize must be a non-negative integer."))?,
        };
        let token = self.parameter("pageToken");
        let after = BASE64
            .decode(token.replace(['\r', '\n'], ""))
            .ok()
            .filter(|key| key.is_empty() == token.is_empty() && key.len() <= 256)
            .ok_or_else(|| wrong("Invalid page token."))?;
        Ok(Page {
            size: if size == 0 { 50 } else { size.min(1000) },
            after,
        })
    }
}

/// Like Go's, this does not look at the bits behind the last byte.
const BASE64: GeneralPurpose =
    GeneralPurpose::new(&URL_SAFE, NO_PAD.with_decode_allow_trailing_bits(true));

/// A part of a list that is sorted by a key. Its token is the key of the last
/// item of the part before it.
pub struct Page {
    size: usize,
    after: Vec<u8>,
}

impl Page {
    /// The key after which the part begins.
    pub fn after(&self) -> String {
        lossy(&self.after)
    }

    /// How many of the items that come after it a reply needs: one more than
    /// it shows.
    pub fn most(&self) -> i64 {
        self.size as i64 + 1
    }

    /// Whether the item with a key comes after the earlier parts.
    pub fn wants(&self, key: &str) -> bool {
        key.as_bytes() > self.after.as_slice()
    }

    /// The reply of a list method with the first of the items that come after
    /// the earlier parts.
    pub fn reply<T>(
        &self,
        member: &str,
        mut items: Vec<T>,
        key: impl Fn(&T) -> String,
        shown: impl FnMut(&T) -> Value,
    ) -> Value {
        let more = items.len() > self.size;
        items.truncate(self.size);
        let list = items.iter().map(shown).collect();
        let mut reply = Map::from_iter([(member.to_owned(), Value::Array(list))]);
        if let Some(last) = items.last().filter(|_| more) {
            reply.insert("nextPageToken".into(), BASE64.encode(key(last)).into());
        }
        reply.into()
    }
}

/// The fields of a new resource. Those that the service sets are ignored, and
/// those that it does not know are refused. Null is no value.
pub fn fields<'a>(body: Members<'a>, message: &str, supported: &[&str]) -> Result<Members<'a>> {
    let mut kept = Members::new();
    for (name, value) in body {
        if supported.contains(&name.as_str()) {
            if value.get() != "null" {
                kept.insert(name, value);
            }
            continue;
        }
        match MODEL.field(message, &name) {
            Field::Output => {}
            Field::Official => {
                return Err(wrong(format!(
                    "Field {name} of {message} is not supported by the local App Engine simulator."
                )));
            }
            Field::Unknown => {
                return Err(wrong(format!("Unknown field {name} in {message}.")));
            }
        }
    }
    Ok(kept)
}

/// The fields of a change that the mask names. The others are ignored.
pub fn masked<'a>(mut body: Members<'a>, message: &str, mask: &[&str]) -> Result<Members<'a>> {
    if let Some(name) = body
        .keys()
        .find(|name| MODEL.field(message, name) == Field::Unknown)
    {
        return Err(wrong(format!("Unknown field {name} in {message}.")));
    }
    body.retain(|name, _| mask.contains(&name.as_str()));
    Ok(body)
}

/// A field with a text, empty when it is not given.
pub fn string(fields: &Members<'_>, name: &str) -> Result<String> {
    fields.get(name).map_or(Ok(String::new()), |raw| {
        text(raw).ok_or_else(|| wrong(format!("Field {name} must be a string.")))
    })
}
