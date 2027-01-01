//! One key-value: read, write, delete, lock and unlock.
use super::{
    moment::http_date,
    problem::{Result, invalid},
    request::{Answer, Call, segment},
    store::wire,
};
use crate::dataplane::{Shape, object};
use http::{StatusCode, header};
use serde_json::Value;
use tenka_sim_rules::azure::appconfig::{
    Content, KeyValue, MAX_KEY_VALUE, Refusal, Tags, check_tags, filter::Matcher, key_name,
    label_name,
};

pub const FIELDS: &[&str] = &[
    "key",
    "label",
    "content_type",
    "value",
    "last_modified",
    "tags",
    "description",
    "locked",
    "etag",
];

/// The official clients send the whole key-value. The key and the label of the
/// path are the ones that count, and the service sets the next three.
const BODY: &[(&str, Shape<'_>)] = &[
    ("key", Shape::Text),
    ("label", Shape::Text),
    ("etag", Shape::Text),
    ("last_modified", Shape::Text),
    ("locked", Shape::Boolean),
    ("content_type", Shape::Text),
    ("value", Shape::Text),
    ("tags", Shape::Map(&Shape::Text)),
    ("description", Shape::Text),
];

/// A text member of a body. Null and a missing member are the same.
pub fn member(body: &mut Value, name: &str) -> Option<String> {
    match body[name].take() {
        Value::String(text) => Some(text),
        _ => None,
    }
}

pub fn tags(body: &mut Value) -> Result<Tags> {
    Ok(serde_json::from_value::<Option<Tags>>(body["tags"].take())?.unwrap_or_default())
}

impl Call<'_> {
    /// The address that the path and the label name.
    fn address(&self) -> Result<(&str, &str), Refusal> {
        Ok((
            key_name(&self.target.name)?,
            label_name(self.param("label"))?,
        ))
    }

    /// The key-value at the address, if there is one.
    fn addressed(&self) -> Result<Option<KeyValue>> {
        let (key, label) = self.address()?;
        self.find(key, label)
    }

    /// The answer with one key-value.
    fn show(&self, kv: &KeyValue) -> Result<Answer> {
        let fields = self.selected(FIELDS)?;
        let mut answer = Answer {
            status: StatusCode::OK,
            kind: "kv",
            body: Some(fields.of(wire(kv))),
            headers: vec![
                (header::ETAG, format!("\"{}\"", kv.etag)),
                (header::LAST_MODIFIED, http_date(kv.modified)),
            ],
        };
        let path = format!("/kv/{}", segment(kv.key.as_bytes()));
        self.dated(&mut answer, &path, Vec::new());
        Ok(answer)
    }
}

pub fn get(call: &Call<'_>) -> Result<Answer> {
    let matcher = Matcher::new("", b"", None, call.tags(), false)?;
    let kv = call
        .addressed()?
        .filter(|kv| matcher.matches(kv))
        .ok_or(Refusal::NotFound)?;
    call.conditional(call.show(&kv)?, &kv.etag)
}

pub fn put(call: &Call<'_>) -> Result<Answer> {
    let (key, label) = call.address()?;
    let old = call.find(key, label)?;
    call.condition(old.as_ref().map(|kv| kv.etag.as_str()))?;
    if let Some(old) = &old {
        old.unlocked()?;
    }
    let body = call.http.body();
    let mut body = if body.is_empty() {
        serde_json::json!({})
    } else {
        object(body, BODY).map_err(|text| invalid("entity", text))?
    };
    let differs = |sent: Option<String>, address| sent.is_some_and(|text| text != address);
    if differs(member(&mut body, "key"), key) || differs(member(&mut body, "label"), label) {
        return Err(invalid(
            "entity",
            "The key and the label must be those of the address.",
        ));
    }
    let mut kv = KeyValue {
        key: key.into(),
        label: label.into(),
        etag: String::new(),
        locked: false,
        modified: 0,
        content: Content {
            tags: tags(&mut body)?,
            content_type: member(&mut body, "content_type"),
            value: member(&mut body, "value"),
            description: member(&mut body, "description"),
        },
    };
    check_tags(&kv.content.tags)?;
    if kv.size() > MAX_KEY_VALUE {
        return Err(Refusal::LargeKeyValue.into());
    }
    call.save(old.as_ref(), &mut kv)?;
    call.show(&kv)
}

pub fn delete(call: &Call<'_>) -> Result<Answer> {
    let Some(kv) = call.addressed()? else {
        call.condition(None)?;
        return Ok(Answer {
            status: StatusCode::NO_CONTENT,
            kind: "",
            body: None,
            headers: Vec::new(),
        });
    };
    call.condition(Some(&kv.etag))?;
    kv.unlocked()?;
    call.end(&kv)?;
    call.show(&kv)
}

/// A lock is a change like any other: the key-value gets a new entity tag and a
/// new revision.
fn set_lock(call: &Call<'_>, locked: bool) -> Result<Answer> {
    let old = call.addressed()?.ok_or(Refusal::NotFound)?;
    call.condition(Some(&old.etag))?;
    if old.locked == locked {
        return call.show(&old);
    }
    let mut kv = KeyValue {
        locked,
        ..old.clone()
    };
    call.save(Some(&old), &mut kv)?;
    call.show(&kv)
}

pub fn lock(call: &Call<'_>) -> Result<Answer> {
    set_lock(call, true)
}

pub fn unlock(call: &Call<'_>) -> Result<Answer> {
    set_lock(call, false)
}
