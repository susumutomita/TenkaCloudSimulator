//! Lists, maps, JSON, Base64 and hashes.
use super::{
    super::{
        Value,
        ground::{Ground, NODE},
        hash::{self, Hash},
        json,
        value::{MAX_STRING, R, WORD, memory_error, quoted, type_error, value_error},
    },
    Defined,
    Run::Plain,
};
use base64::{
    Engine,
    alphabet::STANDARD,
    engine::{DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig},
};

pub const ALL: &[Defined] = &[
    (
        "keys",
        "map",
        Plain(|ground, a| {
            let Value::Map(map) = &a[0] else {
                return type_error(format!(
                    "The argument of 'keys' must be a map; got: {}",
                    a[0].kind()
                ));
            };
            ground.charge(NODE + 16 * a[0].size())?;
            ground.list(map.members.keys().map(|name| Value::text(name)).collect())
        }),
    ),
    (
        "len",
        "x",
        Plain(|ground, a| {
            let count = match &a[0] {
                Value::Text(text) => {
                    ground.charge(text.len())?;
                    text.chars().count()
                }
                Value::List(list) => list.items.len(),
                Value::Map(map) => map.members.len(),
                v => {
                    return type_error(format!(
                        "The argument of 'len' must be a list, a map or a string; got: {}",
                        v.kind()
                    ));
                }
            };
            Ok(Value::Int(count as i64))
        }),
    ),
    ("base64.decode", "data ? padding", Plain(from_base64)),
    ("base64.encode", "data ? padding", Plain(to_base64)),
    (
        "hash.compute_checksum",
        "data algorithm",
        Plain(|ground, a| digest(ground, &a[0], &a[1], None)),
    ),
    (
        "hash.compute_hmac",
        "key data algorithm",
        Plain(|ground, a| digest(ground, &a[1], &a[2], Some(&a[0]))),
    ),
    (
        "json.decode",
        "data",
        Plain(|ground, a| {
            let data = match &a[0] {
                Value::Text(text) => text.as_bytes(),
                Value::Bytes(bytes) => bytes,
                v => {
                    return type_error(format!(
                        "The argument of json.decode must be bytes or a string; got: {}",
                        v.kind()
                    ));
                }
            };
            ground.charge(NODE + 64 * data.len())?;
            json::decode(data)
        }),
    ),
    (
        "json.encode",
        "data ? indent",
        Plain(|ground, a| Ok(Value::Bytes(indented(ground, a)?.into_bytes().into()))),
    ),
    (
        "json.encode_to_string",
        "data ? indent",
        Plain(|ground, a| Value::string(indented(ground, a)?)),
    ),
    (
        "list.concat",
        "objs val",
        Plain(|ground, a| {
            let (items, v) = extended(a)?;
            ground.list([items, v].concat())
        }),
    ),
    (
        "list.prepend",
        "objs val",
        Plain(|ground, a| {
            let (items, v) = extended(a)?;
            ground.list([v, items].concat())
        }),
    ),
    ("map.get", "map keys", Plain(look_up)),
    (
        "map.delete",
        "map key",
        Plain(|ground, a| {
            let (Value::Map(map), Value::Text(key)) = (&a[0], &a[1]) else {
                return type_error(format!(
                    "map.delete takes a map and a string; got: {} and {}",
                    a[0].kind(),
                    a[1].kind()
                ));
            };
            ground.changed(map, |members| {
                members.remove(key.as_ref());
                Ok(())
            })
        }),
    ),
    (
        "map.merge",
        "first second",
        Plain(|ground, a| merge(ground, &a[0], &a[1], false)),
    ),
    (
        "map.merge_nested",
        "first second",
        Plain(|ground, a| merge(ground, &a[0], &a[1], true)),
    ),
];

pub fn bytes_of<'a>(ground: &Ground<'_>, v: &'a Value) -> R<&'a [u8]> {
    let Value::Bytes(bytes) = v else {
        let kind = v.kind();
        return type_error(format!("The data must be bytes; got: {kind}"));
    };
    ground.charge(NODE + 8 * bytes.len())?;
    Ok(bytes)
}

fn alphabet(v: &Value) -> R<GeneralPurpose> {
    let padding = match v {
        Value::Bool(padding) => *padding,
        Value::Null => true,
        v => {
            let kind = v.kind();
            return type_error(format!("The padding must be a boolean; got: {kind}"));
        }
    };
    let config = GeneralPurposeConfig::new()
        .with_encode_padding(padding)
        .with_decode_padding_mode(if padding {
            DecodePaddingMode::RequireCanonical
        } else {
            DecodePaddingMode::RequireNone
        })
        .with_decode_allow_trailing_bits(true);
    Ok(GeneralPurpose::new(&STANDARD, config))
}

fn from_base64(ground: &Ground<'_>, a: &[Value]) -> R<Value> {
    let Value::Text(text) = &a[0] else {
        return type_error(format!(
            "The data of base64.decode must be a string; got: {}",
            a[0].kind()
        ));
    };
    let engine = alphabet(&a[1])?;
    ground.charge(NODE + 2 * text.len())?;
    // Line ends do not count.
    match engine.decode(text.replace(['\r', '\n'], "")) {
        Ok(data) => Ok(Value::Bytes(data.into())),
        Err(_) => value_error("The data is not valid Base64"),
    }
}

fn to_base64(ground: &Ground<'_>, a: &[Value]) -> R<Value> {
    let data = bytes_of(ground, &a[0])?;
    Value::string(alphabet(&a[1])?.encode(data))
}

fn digest(ground: &Ground<'_>, of: &Value, algorithm: &Value, key: Option<&Value>) -> R<Value> {
    let data = bytes_of(ground, of)?;
    let Value::Text(name) = algorithm else {
        let kind = algorithm.kind();
        return type_error(format!("The algorithm must be a string; got: {kind}"));
    };
    let Some(hash) = Hash::find(name) else {
        return value_error(format!(
            "The hashing algorithm is not supported: {}",
            quoted(name, 40)
        ));
    };
    let sum = match key {
        Some(key) => hash::keyed(hash, bytes_of(ground, key)?, data),
        None => hash::sum(hash, data),
    };
    Ok(Value::Bytes(sum.into()))
}

fn indented(ground: &Ground<'_>, a: &[Value]) -> R<String> {
    let (mut prefix, mut indent): (&str, &str) = ("", "");
    match &a[1] {
        Value::Null | Value::Bool(false) => {}
        Value::Bool(true) => indent = "    ",
        Value::Map(map) => {
            indent = "    ";
            for (name, to) in [("prefix", &mut prefix), ("indent", &mut indent)] {
                match map.members.get(name) {
                    None => {}
                    Some(Value::Text(text)) => *to = text,
                    Some(v) => {
                        return type_error(format!(
                            "The {name} of indent must be a string; got: {}",
                            v.kind()
                        ));
                    }
                }
            }
        }
        v => {
            return type_error(format!(
                "The indent must be a boolean or a map; got: {}",
                v.kind()
            ));
        }
    }
    // Every element has a line of its own with the prefix and its depth in
    // indents.
    let lines = a[0].size() / WORD + 2;
    let line = prefix.len() + a[0].depth() * indent.len();
    if lines.saturating_mul(line) > 8 * MAX_STRING {
        return memory_error(format!(
            "The JSON text would be larger than the limit of {MAX_STRING} bytes"
        ));
    }
    ground.charge(NODE + 16 * a[0].size() + lines * line)?;
    let text = json::encode(&a[0], prefix, indent)?;
    if text.len() > MAX_STRING {
        return memory_error(format!(
            "The JSON text is larger than the limit of {MAX_STRING} bytes"
        ));
    }
    Ok(text)
}

/// The items of a list, and another one for it.
fn extended(a: &[Value]) -> R<(&[Value], &[Value])> {
    match &a[0] {
        Value::List(list) => Ok((&list.items, &a[1..2])),
        v => {
            let kind = v.kind();
            type_error(format!("The first argument must be a list; got: {kind}"))
        }
    }
}

fn look_up(ground: &Ground<'_>, a: &[Value]) -> R<Value> {
    ground.charge(NODE + 4 * a[1].size())?;
    let keys = match &a[1] {
        Value::List(list) => &list.items,
        _ => &a[1..2],
    };
    let mut at = &a[0];
    for key in keys {
        let Value::Text(name) = key else {
            return type_error(format!(
                "The key of map.get must be a string or a list of strings; got: {}",
                key.kind()
            ));
        };
        let Value::Map(map) = at else {
            return Ok(Value::Null);
        };
        at = map.members.get(name.as_ref()).unwrap_or(&Value::Null);
    }
    Ok(at.clone())
}

fn merge(ground: &Ground<'_>, first: &Value, second: &Value, nested: bool) -> R<Value> {
    let (Value::Map(a), Value::Map(b)) = (first, second) else {
        return type_error(format!(
            "Only two maps can be merged; got: {} and {}",
            first.kind(),
            second.kind()
        ));
    };
    ground.charge(NODE + b.members.len() * 4 * WORD)?;
    ground.changed(a, |members| {
        for (name, v) in &b.members {
            let v = match (members.get(name), v) {
                (Some(left @ Value::Map(_)), Value::Map(_)) if nested => {
                    merge(ground, left, v, true)?
                }
                _ => v.clone(),
            };
            members.insert(name.clone(), v);
        }
        Ok(())
    })
}
