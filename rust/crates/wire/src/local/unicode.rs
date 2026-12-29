//! AWS jsonwire validates escapes independently of JSON syntax and UTF-8.
//! Local requests use Go's encoding/json replacement behavior instead.
use std::borrow::Cow;

fn unit(bytes: &[u8]) -> Option<u16> {
    let digits = bytes.get(..4)?;
    if !digits.iter().all(u8::is_ascii_hexdigit) {
        return None;
    }
    u16::from_str_radix(std::str::from_utf8(digits).ok()?, 16).ok()
}

fn scan(input: &[u8], replace: bool) -> Option<Cow<'_, [u8]>> {
    let mut data = Cow::Borrowed(input);
    let mut inside = false;
    let mut i = 0;
    while let Some(&byte) = input.get(i) {
        i += 1;
        if byte == b'"' {
            inside = !inside;
        } else if inside && byte == b'\\' {
            let escape = *input.get(i)?;
            i += 1;
            if escape != b'u' {
                continue;
            }
            let value = unit(&input[i..])?;
            if (0xd800..=0xdbff).contains(&value)
                && input[i + 4..]
                    .strip_prefix(b"\\u")
                    .and_then(unit)
                    .is_some_and(|low| (0xdc00..=0xdfff).contains(&low))
            {
                i += 10;
                continue;
            }
            if (0xd800..=0xdfff).contains(&value) {
                if !replace {
                    return None;
                }
                data.to_mut()[i..i + 4].copy_from_slice(b"fffd");
            }
            i += 4;
        }
    }
    (!inside).then_some(data)
}

/// Check only string boundaries and UTF-16 escapes. Callers must also
/// validate UTF-8 and parse JSON before accepting a document.
pub fn valid_unicode_escapes(input: &[u8]) -> bool {
    scan(input, false).is_some()
}

pub(super) fn local(input: &[u8]) -> Option<Cow<'_, [u8]>> {
    std::str::from_utf8(input).ok()?;
    scan(input, true)
}
