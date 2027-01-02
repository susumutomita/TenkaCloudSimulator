//! Spells the name of a record set as no other one does.
use super::{
    json::{self, Html},
    value::{Fields, FieldsMut, Pattern, is_null, pattern, results},
};
use std::sync::LazyLock;
use tenka_sim_rules::cfn::{Object, Value};

/// The types of a record. The index of a type tells which of the first letters of a name
/// are capitals. A CNAME stands alone, so it shares the index of A.
const RECORD_KINDS: [&str; 16] = [
    "A", "AAAA", "TXT", "MX", "CAA", "HTTPS", "SRV", "NS", "SPF", "NAPTR", "PTR", "SVCB", "DS",
    "SSHFP", "TLSA", "SOA",
];

/// A letter, or a part of a text that is no part of the name.
static SPELLED_TEXT: Pattern = LazyLock::new(|| pattern(r"\{\{[^{}]*\}\}|\$\{[^{}]*\}|[A-Za-z]"));

/// Gives a record set a name that no other record set with the same name has. The
/// CloudFormation of the AWS Emulator takes the name alone for the identity of a record
/// set, so a stack could not have an A and an AAAA record of one name. Amazon Route 53
/// ignores the case of letters, so the caller's own does not count. The spelling depends
/// only on the record set itself, because the emulator replaces one whose spelling
/// changes.
pub(super) fn spell_record(properties: &mut Object) -> bool {
    let kind = properties.at("Type").text();
    let index = RECORD_KINDS.iter().position(|one| *one == kind);
    let mut letters = index.unwrap_or_default() as u32;
    let identifier = properties.at("SetIdentifier");
    if !is_null(identifier) {
        letters |= fnv(json::text(identifier, Html::Escape).as_bytes()) << 4;
    }
    let mut changed = false;
    let name = properties.entry("Name".into()).or_insert(Value::Null);
    results(name, &mut |name| {
        // Each branch of a condition is a whole name.
        spell(name, &mut letters.clone(), &mut changed);
    });
    changed
}

/// The 32-bit FNV-1a hash.
fn fnv(bytes: &[u8]) -> u32 {
    bytes.iter().fold(0x811c_9dc5, |sum, byte| {
        (sum ^ u32::from(*byte)).wrapping_mul(0x0100_0193)
    })
}

/// Makes capitals of the letters whose bits are set in `left`, and of no other.
fn spell(value: &mut Value, left: &mut u32, changed: &mut bool) {
    if let Value::String(text) = value {
        let spelled = SPELLED_TEXT.replace_all(text, |found: &regex::Captures| {
            let part = &found[0];
            if part.len() != 1 {
                return part.to_owned();
            }
            let letter = if *left & 1 != 0 {
                part.to_ascii_uppercase()
            } else {
                part.to_ascii_lowercase()
            };
            *left >>= 1;
            *changed |= letter != part;
            letter
        });
        *text = spelled.into_owned();
        return;
    }
    if let Some(Value::Array(join)) = value.at_mut("Fn::Join")
        && let [_, Value::Array(parts)] = join.as_mut_slice()
    {
        for part in parts {
            spell(part, left, changed);
        }
    }
    match value.at_mut("Fn::Sub") {
        Some(Value::Array(pair)) if pair.len() == 2 => spell(&mut pair[0], left, changed),
        Some(text @ Value::String(_)) => spell(text, left, changed),
        _ => {}
    }
}
