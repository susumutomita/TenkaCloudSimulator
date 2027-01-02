//! ARM expression conversions only. This adapter does not parse request bodies.
//! Attach it to the evaluation budget before evaluating the chosen branches.
use base64::{
    Engine,
    engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig, STANDARD},
};
use serde_json::{Value, value::RawValue};
use sha1::Sha1;
use sha2::{Digest, Sha256};
use std::collections::BTreeMap;
use tenka_sim_rules::azure::expression::evaluate::{Data, ValueConversions, decimal_digits};

pub struct ExpressionValues;
const INVALID: &str = "The value is not valid JSON.";
const UNWRITABLE: &str = "The value cannot be written as JSON.";
/// Go accepts any bits after the last letter.
const LENIENT: GeneralPurpose = GeneralPurpose::new(
    &base64::alphabet::STANDARD,
    GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true),
);

impl ValueConversions for ExpressionValues {
    fn read(
        &self,
        text: &str,
        visit: &mut dyn FnMut() -> Result<(), String>,
    ) -> Result<Data, String> {
        let raw = serde_json::from_str::<&RawValue>(text).map_err(|_| INVALID)?;
        decode(raw, 0, visit)
    }

    fn render(&self, value: &Data) -> Result<String, String> {
        let mut text = String::new();
        write(value, &mut text, 0)?;
        Ok(text)
    }

    fn text(&self, name: &str, args: &[&str]) -> Result<String, String> {
        let first = args.first().copied().unwrap_or_default();
        Ok(match name {
            "base64" => STANDARD.encode(first),
            "datauri" => format!(
                "data:text/plain;charset=utf8;base64,{}",
                STANDARD.encode(first)
            ),
            "base64tostring" => plain(first).ok_or("the value is not base64 of UTF-8 text.")?,
            "guid" => guid(args),
            "uniquestring" => unique(args),
            _ => return Err(UNWRITABLE.into()),
        })
    }
}

/// Go skips line breaks inside of base64.
fn plain(text: &str) -> Option<String> {
    let text = text.replace(['\r', '\n'], "");
    String::from_utf8(LENIENT.decode(text).ok()?).ok()
}

/// The name-based UUID of RFC 4122, version 5, in the documented namespace
/// of the function.
fn guid(args: &[&str]) -> String {
    const NAMESPACE: u128 = 0x11fb_06fb_712d_4ddd_98c7_e71b_bd58_8830;
    let sum = Sha1::new()
        .chain_update(NAMESPACE.to_be_bytes())
        .chain_update(args.join("-"))
        .finalize();
    let mut id = [0; 16];
    id.copy_from_slice(&sum[..16]);
    id[6] = id[6] & 15 | 80;
    id[8] = id[8] & 63 | 128;
    let hex = format!("{:032x}", u128::from_be_bytes(id));
    [
        &hex[..8],
        &hex[8..12],
        &hex[12..16],
        &hex[16..20],
        &hex[20..],
    ]
    .join("-")
}

/// 13 characters that depend on every argument. Azure does not publish its
/// hash, so only the shape is the same.
fn unique(args: &[&str]) -> String {
    let all = args.iter().fold(Sha256::new(), |all, arg| {
        all.chain_update(Sha256::digest(arg))
    });
    let bits = all.finalize();
    (0..13)
        .map(|i| {
            let (at, shift) = (i * 5 / 8, i * 5 % 8);
            let pair = u16::from_be_bytes([bits[at], bits[at + 1]]);
            char::from(b"abcdefghijklmnopqrstuvwxyz234567"[usize::from(pair << shift >> 11)])
        })
        .collect()
}

/// A value of a document for an expression.
pub fn data(value: &Value) -> Data {
    match value {
        Value::Null => Data::Null,
        Value::Bool(b) => Data::Boolean(*b),
        Value::Number(n) => match n.as_i64() {
            Some(n) => Data::Integer(n),
            None => Data::Decimal(n.as_f64().unwrap_or_default()),
        },
        Value::String(text) => Data::Text(text.as_str().into()),
        Value::Array(items) => Data::array(items.iter().map(data).collect()),
        Value::Object(map) => Data::object(map.iter().map(|(k, v)| (k.clone(), data(v))).collect()),
    }
}

/// An evaluated value for a document. A whole number has no fraction there,
/// as in the text that Go writes.
pub fn value(data: &Data) -> Value {
    match data {
        Data::Null | Data::Deferred(_) => Value::Null,
        Data::Boolean(b) => (*b).into(),
        Data::Integer(n) => (*n).into(),
        Data::Decimal(n) if n.fract() == 0.0 && n.abs() < 9_223_372_036_854_775_808.0 => {
            (*n as i64).into()
        }
        Data::Decimal(n) => (*n).into(),
        Data::Text(text) => text.as_ref().into(),
        Data::Array(items) => items.iter().map(value).collect(),
        Data::Object(map) => map.iter().map(|(k, v)| (k.clone(), value(v))).collect(),
    }
}

// Keep number tokens intact until conversion. In particular, reading a large
// integer via a floating point intermediate would lose precision. Objects are
// reduced to their last member per name before charging the surviving values.
fn decode(
    raw: &RawValue,
    depth: usize,
    visit: &mut dyn FnMut() -> Result<(), String>,
) -> Result<Data, String> {
    visit()?;
    if depth > 64 {
        return Err("The JSON value nests deeper than 64 levels.".into());
    }
    let text = raw.get();
    Ok(match text.as_bytes()[0] {
        b'n' => Data::Null,
        b't' | b'f' => Data::Boolean(text == "true"),
        b'"' => Data::Text(
            serde_json::from_str::<String>(text)
                .map_err(|_| INVALID)?
                .into(),
        ),
        b'[' => {
            let list: Vec<&RawValue> = serde_json::from_str(text).map_err(|_| INVALID)?;
            Data::array(
                list.into_iter()
                    .map(|item| decode(item, depth + 1, visit))
                    .collect::<Result<_, _>>()?,
            )
        }
        b'{' => {
            let map: BTreeMap<String, &RawValue> =
                serde_json::from_str(text).map_err(|_| INVALID)?;
            Data::object(
                map.into_iter()
                    .map(|(k, v)| Ok((k, decode(v, depth + 1, visit)?)))
                    .collect::<Result<_, String>>()?,
            )
        }
        _ => match text.parse::<i64>() {
            Ok(n) => Data::Integer(n),
            Err(_) => Data::Decimal(
                text.parse::<f64>()
                    .ok()
                    .filter(|n| n.is_finite())
                    .ok_or("The JSON value has a number that is out of range.")?,
            ),
        },
    })
}

fn quoted(s: &str, out: &mut String) -> Result<(), String> {
    let encoded = serde_json::to_string(s).map_err(|_| UNWRITABLE)?;
    for c in encoded.chars() {
        match c {
            '\u{2028}' => out.push_str("\\u2028"),
            '\u{2029}' => out.push_str("\\u2029"),
            _ => out.push(c),
        }
    }
    Ok(())
}

// Go uses fixed-point notation in [1e-6, 1e21) and leaves HTML characters intact.
fn write(value: &Data, out: &mut String, depth: usize) -> Result<(), String> {
    if depth > 64 {
        return Err(UNWRITABLE.into());
    }
    match value {
        Data::Deferred(_) => return Err(UNWRITABLE.into()),
        Data::Null => out.push_str("null"),
        Data::Boolean(b) => out.push_str(if *b { "true" } else { "false" }),
        Data::Integer(n) => out.push_str(&n.to_string()),
        Data::Decimal(n) => {
            if !n.is_finite() {
                return Err(UNWRITABLE.into());
            }
            if *n == 0.0 || (1e-6..1e21).contains(&n.abs()) {
                out.push_str(&decimal_digits(*n, false));
            } else {
                let exp = decimal_digits(*n, true);
                let (base, power) = exp.split_once('e').ok_or(UNWRITABLE)?;
                out.push_str(base);
                out.push('e');
                if !power.starts_with('-') {
                    out.push('+')
                }
                out.push_str(power);
            }
        }
        Data::Text(s) => quoted(s, out)?,
        Data::Array(items) => {
            out.push('[');
            for (i, item) in items.iter().enumerate() {
                if i > 0 {
                    out.push(',')
                }
                write(item, out, depth + 1)?;
            }
            out.push(']');
        }
        Data::Object(map) => {
            out.push('{');
            for (i, (key, item)) in map.iter().enumerate() {
                if i > 0 {
                    out.push(',')
                }
                quoted(key, out)?;
                out.push(':');
                write(item, out, depth + 1)?;
            }
            out.push('}');
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use tenka_sim_rules::azure::expression::{Dialect, evaluate::Budget, parse};

    #[test]
    fn compact_values_and_shared_limits() {
        let mut check = || Ok(());
        let mut budget = Budget::new(1000, 2000, &mut check).with_conversions(&ExpressionValues);
        let eval = |b: &mut Budget<'_>, src: &str| {
            b.eval(&parse(src, Dialect::Template).unwrap(), Dialect::Template)
        };
        let src = r#"string(json('{"z":[1.0,1e-7,"<&>"],"a":0,"a":9007199254740993}'))"#;
        assert_eq!(
            eval(&mut budget, src),
            Ok(Data::Text(
                r#"{"a":9007199254740993,"z":[1,1e-7,"<&>"]}"#.into()
            ))
        );
        assert_eq!(
            eval(&mut budget, "if(true(),1,json('broken'))"),
            Ok(Data::Integer(1))
        );
        assert_eq!(
            eval(&mut budget, "string(json('[8187070666537162e-2]'))"),
            Ok(Data::Text("[81870706665371.62]".into()))
        );
        for (src, want) in [
            ("guid('a','b')", "2d796349-8c7e-55ec-9624-54ece82ed031"),
            ("uniqueString('a','b')", "4wqb73qu4dwvy"),
            ("base64ToJson(base64('{\"a\":\"雪\"}')).a", "雪"),
            ("dataUriToString(dataUri('a b'))", "a b"),
            ("dataUriToString('data:,a%20b')", "a b"),
        ] {
            assert_eq!(eval(&mut budget, src), Ok(Data::Text(want.into())), "{src}");
        }
        for bad in ["json('1 2')", "json('1e999')", "json('[1,]')"] {
            assert!(eval(&mut budget, bad).is_err());
            assert!(budget.spent().is_none());
        }
        for depth in [64, 65] {
            let src = format!("json('{}0{}')", "[".repeat(depth), "]".repeat(depth));
            assert_eq!(eval(&mut budget, &src).is_ok(), depth == 64);
        }
        // Call, argument, array, two numbers. Source is five bytes.
        for (steps, bytes) in [(5, 5), (4, 5), (5, 4)] {
            let mut limited =
                Budget::new(steps, bytes, &mut check).with_conversions(&ExpressionValues);
            let ok = steps == 5 && bytes == 5;
            assert_eq!(eval(&mut limited, "json('[1,2]')").is_ok(), ok);
            if !ok {
                let err = limited.spent().unwrap().to_owned();
                assert_eq!(eval(&mut limited, "1"), Err(err));
            }
        }
    }
}
