//! The path, the query and the JSON body of a request as values.
use super::{Query, Result};
use crate::dataplane::{Shape, object};
use base64::{
    Engine,
    alphabet::URL_SAFE,
    engine::{GeneralPurpose, GeneralPurposeConfig},
};
use percent_encoding::percent_decode_str;
use serde_json::Value;
use tenka_sim_rules::azure::keyvault::{Attributes, bad, settings::Tags};

const TEXTS: Shape<'static> = Shape::List(&Shape::Text);
const TAGS: (&str, Shape<'static>) = ("tags", Shape::Map(&Shape::Text));
const RELEASE_POLICY: (&str, Shape<'static>) = ("release_policy", Shape::Any);
const ATTRIBUTES: (&str, Shape<'static>) = (
    "attributes",
    Shape::Object(&[
        ("enabled", Shape::Boolean),
        ("nbf", Shape::Integer),
        ("exp", Shape::Integer),
        ("exportable", Shape::Boolean),
        ("created", Shape::Integer),
        ("updated", Shape::Integer),
        ("recoverableDays", Shape::Integer),
        ("recoveryLevel", Shape::Text),
    ]),
);
pub(super) const SECRET: &[(&str, Shape<'static>)] = &[
    ("value", Shape::Text),
    ("contentType", Shape::Text),
    ATTRIBUTES,
    TAGS,
];
pub(super) const UPDATE: &[(&str, Shape<'static>)] = &[
    ("contentType", Shape::Text),
    ("key_ops", TEXTS),
    RELEASE_POLICY,
    ATTRIBUTES,
    TAGS,
];
pub(super) const NEW_KEY: &[(&str, Shape<'static>)] = &[
    ("kty", Shape::Text),
    ("crv", Shape::Text),
    ("key_size", Shape::Integer),
    ("public_exponent", Shape::Integer),
    ("key_ops", TEXTS),
    RELEASE_POLICY,
    ATTRIBUTES,
    TAGS,
];
pub(super) const OLD_KEY: &[(&str, Shape<'static>)] = &[
    (
        "key",
        Shape::Object(&[
            ("kid", Shape::Text),
            ("kty", Shape::Text),
            ("crv", Shape::Text),
            ("key_ops", TEXTS),
            ("n", Shape::Text),
            ("e", Shape::Text),
            ("d", Shape::Text),
            ("x", Shape::Text),
            ("y", Shape::Text),
            ("p", Shape::Text),
            ("q", Shape::Text),
            ("dp", Shape::Text),
            ("dq", Shape::Text),
            ("qi", Shape::Text),
            ("k", Shape::Text),
            ("key_hsm", Shape::Text),
        ]),
    ),
    ("Hsm", Shape::Boolean),
    RELEASE_POLICY,
    ATTRIBUTES,
    TAGS,
];
pub(super) const USE: &[(&str, Shape<'static>)] = &[
    ("alg", Shape::Text),
    ("value", Shape::Text),
    ("digest", Shape::Text),
    ("iv", Shape::Text),
    ("aad", Shape::Text),
    ("tag", Shape::Text),
];

fn escaped(text: &str) -> bool {
    text.split('%').skip(1).all(|rest| {
        rest.as_bytes()
            .get(..2)
            .is_some_and(|hex| hex.iter().all(u8::is_ascii_hexdigit))
    })
}

/// The vault and the parts below it. A part can hold an escaped slash.
pub(super) fn path(path: &str) -> Result<Vec<String>> {
    if !escaped(path) {
        return Err(bad("The path cannot be read.").into());
    }
    Ok(path
        .strip_prefix('/')
        .unwrap_or(path)
        .split('/')
        .map(|part| percent_decode_str(part).decode_utf8_lossy().into_owned())
        .collect())
}

pub(super) fn query(query: &str) -> Result<Query> {
    if query.contains(';') || !escaped(query) {
        return Err(bad("The query cannot be read.").into());
    }
    Ok(form_urlencoded::parse(query.as_bytes())
        .into_owned()
        .collect())
}

/// The members of a body. A member that is null is as good as missing.
pub(super) struct Body(Value);

impl Body {
    pub fn read(body: &[u8], fields: &[(&str, Shape<'_>)]) -> Result<Self> {
        object(body, fields)
            .map(Self)
            .map_err(|why| bad(format!("The request body cannot be read: {why}.")).into())
    }

    pub fn member(&self, name: &str) -> Option<&Value> {
        self.0.get(name).filter(|value| !value.is_null())
    }

    pub fn has(&self, name: &str) -> bool {
        self.member(name).is_some()
    }

    pub fn text(&self, name: &str) -> Option<&str> {
        self.member(name)?.as_str()
    }

    pub fn flag(&self, name: &str) -> bool {
        self.member(name).and_then(Value::as_bool) == Some(true)
    }

    pub fn number(&self, name: &str) -> Option<i64> {
        self.member(name)?.as_i64()
    }

    /// The object in this member, out of the body.
    pub fn take(&mut self, name: &str) -> Option<Self> {
        let value = self.0.get_mut(name)?.take();
        (!value.is_null()).then_some(Self(value))
    }

    /// A text that is null in the list is an empty one.
    pub fn key_operations(&self) -> Option<Vec<String>> {
        let list = self.member("key_ops")?.as_array()?;
        Some(
            list.iter()
                .map(|item| item.as_str().unwrap_or_default().to_owned())
                .collect(),
        )
    }

    pub fn attributes(&self) -> Attributes {
        let Some(given) = self.member("attributes") else {
            return Attributes::default();
        };
        Attributes {
            enabled: given["enabled"].as_bool(),
            nbf: given["nbf"].as_i64(),
            exp: given["exp"].as_i64(),
            exportable: given["exportable"].as_bool(),
        }
    }

    pub fn tags(&self) -> Option<Tags> {
        let tags = self.member("tags")?.as_object()?;
        Some(
            tags.iter()
                .map(|(name, value)| (name.clone(), value.as_str().map(str::to_owned)))
                .collect(),
        )
    }
}

/// Bounds a value before it is decoded. The longest is a number of 4096 bits.
const MAX_ENCODED: usize = 1024;

const BASE64: GeneralPurpose = GeneralPurpose::new(
    &URL_SAFE,
    GeneralPurposeConfig::new()
        .with_encode_padding(false)
        .with_decode_padding_mode(base64::engine::DecodePaddingMode::RequireNone)
        .with_decode_allow_trailing_bits(true),
);

/// Nothing when the value is missing, too long or not base64url. Line ends in
/// it and the padding do not count.
pub(super) fn decode(value: Option<&str>) -> Option<Vec<u8>> {
    let value = value.filter(|value| value.len() <= MAX_ENCODED)?;
    let value = value.trim_end_matches('=').replace(['\r', '\n'], "");
    BASE64.decode(value).ok()
}

pub(super) fn base64url(data: &[u8]) -> String {
    BASE64.encode(data)
}
