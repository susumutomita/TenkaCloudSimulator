//! Shows that Tenka wrote a template or a request.
use super::{
    document::{decode, document, is_json_number},
    error::{Error, Result},
    json::{self, Html, escape},
    template::{MAX_SOURCE, METADATA_KEY},
    value::{Fields, FieldsMut},
    yaml::{Kind, Node},
};
use base64::{Engine, engine::general_purpose::STANDARD};
use constant_time_eq::constant_time_eq;
use flate2::read::MultiGzDecoder;
use hmac::{Hmac, KeyInit, Mac};
use sha2::Sha256;
use std::io::Read;
use tenka_sim_rules::cfn::{Object, Value};

pub(super) const SEAL_PROPERTY: &str = "TenkaSeal";

/// The JSON of a template in ASCII. It has no other form, so the seal of a template
/// stays the same after somebody has read and written it.
pub(super) fn encode(document: &Object) -> Result<Vec<u8>> {
    if let Some(number) = document.values().find_map(wrong_number) {
        return Err(Error::Text(format!(
            "json: invalid number literal \"{number}\""
        )));
    }
    let mut text = String::new();
    json::write_object(document, Html::Keep, &mut text);
    let mut output = String::with_capacity(text.len());
    for char in text.chars() {
        if char.is_ascii() {
            output.push(char);
        } else {
            escape(char, &mut output);
        }
    }
    Ok(output.into_bytes())
}

/// A number with a spelling that JSON does not have, such as `+5` from a parameter.
fn wrong_number(value: &Value) -> Option<&str> {
    match value {
        Value::Number(text) => (!is_json_number(text)).then_some(text),
        Value::Array(items) => items.iter().find_map(wrong_number),
        Value::Object(members) => members.values().find_map(wrong_number),
        _ => None,
    }
}

pub(super) fn seal(unsealed: &[u8], key: &str) -> String {
    let key = [METADATA_KEY, key].concat();
    // A key for this code can have any length.
    Hmac::<Sha256>::new_from_slice(key.as_bytes()).map_or_else(
        |_| String::new(),
        |code| STANDARD.encode(code.chain_update(unsealed).finalize().into_bytes()),
    )
}

/// The seal of the requests for one resource of a stack. CloudFormation passes it on
/// with the properties. Anybody who can send a message to Tenka's topic can write the
/// rest of a request.
pub fn request_seal(key: &str, stack: &str, kind: &str, logical: &str) -> String {
    let name = match stack.split_once(":stack/") {
        Some((_, rest)) => rest.split('/').next().unwrap_or_default(),
        None => stack,
    };
    seal(
        [SEAL_PROPERTY, name, kind, logical].join("\n").as_bytes(),
        key,
    )
}

/// Whether a template has a resource that asks Tenka for work. A template that nobody
/// can read here has one if its text can name it.
pub fn asks_tenka(text: &[u8]) -> bool {
    match document(text) {
        Ok(root) => holds(&root, SEAL_PROPERTY),
        Err(_) => {
            let seal = SEAL_PROPERTY.as_bytes();
            text.contains(&b'\\') || text.windows(seal.len()).any(|part| part == seal)
        }
    }
}

/// Whether a key or a value of the tree is this text.
fn holds(node: &Node, text: &str) -> bool {
    node.kind == Kind::Scalar && node.value == text
        || node.content.iter().any(|child| holds(child, text))
}

/// Whether the properties of a request carry this seal.
pub fn sealed(properties: &[u8], seal: &str) -> bool {
    let stated = json::parse(properties).and_then(|text| text.json.text_field(SEAL_PROPERTY));
    stated.is_some_and(|stated| constant_time_eq(stated.as_bytes(), seal.as_bytes()))
}

/// The source of a template that `Template::render` wrote with this key.
pub fn original(rendered: &[u8], key: &str) -> Option<Vec<u8>> {
    let mut document = decode(rendered).ok()?;
    let metadata = document.at_mut("Metadata");
    let record = metadata.and_then(|metadata| metadata.at_mut(METADATA_KEY)?.fields_mut());
    let (mut content, mut stated) = (String::new(), String::new());
    if let Some(record) = record {
        content = record.at("Source").text().to_owned();
        stated = record.at("Seal").text().to_owned();
        record.remove("Seal");
    }
    let unsealed = encode(&document).ok()?;
    if !constant_time_eq(stated.as_bytes(), seal(&unsealed, key).as_bytes()) {
        return None;
    }
    let packed = STANDARD.decode(content).ok()?;
    let mut source = Vec::new();
    let mut reader = MultiGzDecoder::new(packed.as_slice()).take(MAX_SOURCE as u64 + 1);
    reader.read_to_end(&mut source).ok()?;
    (source.len() <= MAX_SOURCE).then_some(source)
}
