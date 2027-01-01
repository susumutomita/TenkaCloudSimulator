use super::{Fault, Raw, RawValue};
use std::borrow::Cow;

/// Encode without rounding numbers carried through a document shape.
pub fn encode(value: &Raw) -> Result<Vec<u8>, Fault> {
    let mut s = String::new();
    write(&mut s, value, string)?;
    Ok(s.into_bytes())
}
/// The same with the characters of markup as they are, for a document that
/// its own clients read.
pub fn encode_text(value: &Raw) -> Result<Vec<u8>, Fault> {
    let mut s = String::new();
    write(&mut s, value, |out, text| {
        for c in serde_json::to_string(text).expect("string").chars() {
            match c {
                '\u{2028}' => out.push_str("\\u2028"),
                '\u{2029}' => out.push_str("\\u2029"),
                _ => out.push(c),
            }
        }
    })?;
    Ok(s.into_bytes())
}
/// JSON text with the characters that the reference writes as escapes.
pub fn escape(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    escaped(&mut out, text);
    out
}
fn string(out: &mut String, v: &str) {
    escaped(out, &serde_json::to_string(v).expect("string"));
}
fn escaped(out: &mut String, text: &str) {
    for c in text.chars() {
        match c {
            '<' => out.push_str("\\u003c"),
            '>' => out.push_str("\\u003e"),
            '&' => out.push_str("\\u0026"),
            '\u{2028}' => out.push_str("\\u2028"),
            '\u{2029}' => out.push_str("\\u2029"),
            _ => out.push(c),
        }
    }
}

// Documents pass through projection unchanged. The decoder has already
// checked JSON syntax and nesting, so a separate output depth limit would
// discard valid stored data. Retain borrowed nodes for the common case and
// move the bounded chunks expanded from Deferred into the same work list.
enum Part<'a> {
    Value(Cow<'a, Raw>),
    Key(Cow<'a, str>),
    Punctuation(char),
}

fn array<'a>(
    stack: &mut Vec<Part<'a>>,
    items: impl DoubleEndedIterator<Item = Cow<'a, Raw>> + ExactSizeIterator,
) {
    stack.push(Part::Punctuation(']'));
    for (i, value) in items.enumerate().rev() {
        stack.push(Part::Value(value));
        if i != 0 {
            stack.push(Part::Punctuation(','));
        }
    }
}

fn object<'a>(
    stack: &mut Vec<Part<'a>>,
    fields: impl DoubleEndedIterator<Item = (Cow<'a, str>, Cow<'a, Raw>)> + ExactSizeIterator,
) {
    stack.push(Part::Punctuation('}'));
    for (i, (key, value)) in fields.enumerate().rev() {
        stack.push(Part::Value(value));
        stack.push(Part::Key(key));
        if i != 0 {
            stack.push(Part::Punctuation(','));
        }
    }
}

fn write(out: &mut String, value: &Raw, string: fn(&mut String, &str)) -> Result<(), Fault> {
    use Cow::{Borrowed, Owned};
    let mut stack = vec![Part::Value(Borrowed(value))];
    while let Some(part) = stack.pop() {
        match part {
            Part::Punctuation(c) => out.push(c),
            Part::Key(key) => {
                string(out, &key);
                out.push(':');
            }
            Part::Value(Borrowed(Raw::Array(a))) => {
                out.push('[');
                array(&mut stack, a.iter().map(Borrowed));
            }
            Part::Value(Owned(Raw::Array(a))) => {
                out.push('[');
                array(&mut stack, a.into_iter().map(Owned));
            }
            Part::Value(Borrowed(Raw::Object(o))) => {
                out.push('{');
                object(
                    &mut stack,
                    o.iter().map(|(k, v)| (Borrowed(k.as_str()), Borrowed(v))),
                );
            }
            Part::Value(Owned(Raw::Object(o))) => {
                out.push('{');
                object(&mut stack, o.into_iter().map(|(k, v)| (Owned(k), Owned(v))));
            }
            Part::Value(v) => match v.as_ref() {
                Raw::Null => out.push_str("null"),
                Raw::Bool(b) => out.push_str(if *b { "true" } else { "false" }),
                Raw::String(s) => string(out, s),
                Raw::Number(n)
                    if matches!(n.as_bytes().first(), Some(b'-' | b'0'..=b'9'))
                        && serde_json::from_str::<&RawValue>(n).is_ok_and(|v| v.get() == n) =>
                {
                    out.push_str(n)
                }
                Raw::Deferred(s) => {
                    let r = serde_json::from_str(s).map_err(|_| Fault::serialization())?;
                    stack.push(Part::Value(Owned(super::read(r, 0)?)));
                }
                _ => return Err(Fault::serialization()),
            },
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::raw::json_object;

    #[test]
    fn deep_document_preserves_keys_escaping_and_number_spelling() {
        let open = "[".repeat(130);
        let close = "]".repeat(130);
        let source = format!(
            r#"{{"other":true,"configuration":{open}{{"z":0,"a&":"<\u2028>","z":1.500,"b":[-0,1e+009]}}{close}}}"#
        );
        let expected = format!(
            r#"{{"configuration":{open}{{"a\u0026":"\u003c\u2028\u003e","b":[-0,1e+009],"z":1.500}}{close},"other":true}}"#
        );
        let raw = Raw::Object(json_object(source.as_bytes()).unwrap());
        assert_eq!(encode(&raw).unwrap(), expected.as_bytes());
    }

    #[test]
    fn repeated_deferred_chunks_restore_parent_order() {
        let source = format!(
            "{}{}{}",
            r#"{"a":["#.repeat(80),
            r#"{"b":[],"c":{}}"#,
            r#",null],"z":false}"#.repeat(80)
        );
        let raw = Raw::Object(json_object(source.as_bytes()).unwrap());
        assert_eq!(encode(&raw).unwrap(), source.as_bytes());
        for bad in [
            Raw::Deferred("[]{}".into()),
            Raw::Number("01".into()),
            Raw::InvalidUtf8,
        ] {
            assert_eq!(encode(&bad).unwrap_err().kind, "serialization");
        }
    }
}
