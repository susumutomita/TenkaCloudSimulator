//! Which type a plain value has.

const LONG: &str = "tag:yaml.org,2002:";

pub(super) fn short_tag(tag: &str) -> String {
    match tag.strip_prefix(LONG) {
        Some(name) => format!("!!{name}"),
        None => tag.into(),
    }
}

/// The tag that a value without one gets.
pub(super) fn resolve(text: &str) -> &'static str {
    match text {
        "true" | "True" | "TRUE" | "false" | "False" | "FALSE" => return "!!bool",
        "" | "~" | "null" | "Null" | "NULL" => return "!!null",
        ".nan" | ".NaN" | ".NAN" | ".inf" | ".Inf" | ".INF" | "+.inf" | "+.Inf" | "+.INF"
        | "-.inf" | "-.Inf" | "-.INF" => return "!!float",
        "<<" => return "!!merge",
        _ => {}
    }
    match text.as_bytes()[0] {
        b'.' if underscores_separate(text) && is_float(&text.replace('_', "")) => "!!float",
        b'0'..=b'9' | b'+' | b'-' => {
            let plain = text.replace('_', "");
            if is_timestamp(text) {
                "!!timestamp"
            } else if is_integer(&plain) {
                "!!int"
            } else if is_float(&plain) {
                "!!float"
            } else {
                "!!str"
            }
        }
        _ => "!!str",
    }
}

/// Each `_` stands between two digits.
fn underscores_separate(text: &str) -> bool {
    let bytes = text.as_bytes();
    (0..bytes.len()).filter(|&i| bytes[i] == b'_').all(|i| {
        let digit = |at: Option<usize>| {
            at.and_then(|at| bytes.get(at))
                .is_some_and(u8::is_ascii_digit)
        };
        digit(i.checked_sub(1)) && digit(Some(i + 1))
    })
}

/// A number in Go's notation, where a leading zero means an octal one. It has to fit
/// into 64 bits.
fn is_integer(text: &str) -> bool {
    let (sign, digits) = match text.as_bytes() {
        [sign @ (b'+' | b'-'), ..] => (Some(sign), &text[1..]),
        _ => (None, text),
    };
    let lower = digits.to_ascii_lowercase();
    let (radix, digits) = match lower.as_bytes() {
        [b'0', b'b', _, ..] => (2, &digits[2..]),
        [b'0', b'o', _, ..] => (8, &digits[2..]),
        [b'0', b'x', _, ..] => (16, &digits[2..]),
        [b'0', _, ..] => (8, &digits[1..]),
        _ => (10, digits),
    };
    // The reader of a prefix by itself, such as `0b-1`, takes another sign.
    let (sign, digits) = match (sign, text.get(..2), digits.as_bytes()) {
        (None, Some("0b" | "0o"), [inner @ (b'+' | b'-'), _, ..]) => (Some(inner), &digits[1..]),
        _ => (sign, digits),
    };
    if !digits.bytes().all(|byte| byte.is_ascii_alphanumeric()) {
        return false;
    }
    u64::from_str_radix(digits, radix).is_ok_and(|value| match sign {
        None => true,
        Some(b'-') => value <= 1 << 63,
        Some(_) => value < 1 << 63,
    })
}

fn is_float(text: &str) -> bool {
    let text = text.strip_prefix(['+', '-']).unwrap_or(text);
    let (number, exponent) = match text.split_once(['e', 'E']) {
        Some((number, exponent)) => (number, Some(exponent)),
        None => (text, None),
    };
    let digits = |text: &str| text.bytes().all(|byte| byte.is_ascii_digit());
    let (whole, part) = number.split_once('.').unwrap_or((number, ""));
    let exponent = exponent.is_none_or(|text| {
        let text = text.strip_prefix(['+', '-']).unwrap_or(text);
        !text.is_empty() && digits(text)
    });
    digits(whole)
        && digits(part)
        && !(whole.is_empty() && part.is_empty())
        && exponent
        && text.parse::<f64>().is_ok_and(f64::is_finite)
}

/// Takes one or two digits that are at most `most`.
fn number(text: &mut &str, most: u32) -> Option<u32> {
    let length = text.bytes().take(2).take_while(u8::is_ascii_digit).count();
    let value = text[..length].parse().ok()?;
    *text = &text[length..];
    (value <= most).then_some(value)
}

fn skip(text: &mut &str, prefix: char) -> Option<()> {
    *text = text.strip_prefix(prefix)?;
    Some(())
}

fn is_timestamp(text: &str) -> bool {
    timestamp(text).is_some()
}

/// The forms with which Go calls a text a time.
fn timestamp(mut text: &str) -> Option<()> {
    let digits = text.bytes().take_while(u8::is_ascii_digit).count();
    if digits != 4 {
        return None;
    }
    let year: u32 = text[..4].parse().ok()?;
    text = &text[4..];
    skip(&mut text, '-')?;
    let month = number(&mut text, 12).filter(|month| *month > 0)?;
    skip(&mut text, '-')?;
    let leap = year.is_multiple_of(4) && (!year.is_multiple_of(100) || year.is_multiple_of(400));
    let most = match month {
        2 if leap => 29,
        2 => 28,
        4 | 6 | 9 | 11 => 30,
        _ => 31,
    };
    number(&mut text, most).filter(|day| *day > 0)?;
    if text.is_empty() {
        return Some(());
    }
    let zoned = text.starts_with(['T', 't']);
    text = match zoned {
        true => &text[1..],
        false => text.strip_prefix(' ')?.trim_start_matches(' '),
    };
    number(&mut text, 23)?;
    skip(&mut text, ':')?;
    number(&mut text, 59)?;
    skip(&mut text, ':')?;
    number(&mut text, 59)?;
    if let [b'.' | b',', b'0'..=b'9', ..] = text.as_bytes() {
        text = text[1..].trim_start_matches(|char: char| char.is_ascii_digit());
    }
    if !zoned {
        return text.is_empty().then_some(());
    }
    match text.as_bytes() {
        [b'Z'] => Some(()),
        [b'+' | b'-', a, b, b':', c, d]
            if [a, b, c, d].iter().all(|byte| byte.is_ascii_digit()) =>
        {
            (text[1..3].parse::<u32>().ok()? <= 24 && text[4..6].parse::<u32>().ok()? <= 60)
                .then_some(())
        }
        _ => None,
    }
}
