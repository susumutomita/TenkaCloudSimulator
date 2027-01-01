//! Numbers as Go's strconv and encoding/json read and write them.

/// A decimal integer of 64 bits, with or without a sign.
pub fn integer(text: &str) -> Option<i64> {
    text.parse().ok()
}

/// An integer of 64 bits with an optional prefix for its base, as the constants
/// of Go have it. Inner None is one that only fits without a sign.
pub fn prefixed(text: &str) -> Option<Option<i64>> {
    let (negative, digits) = match text.strip_prefix(['+', '-']) {
        Some(digits) => (text.starts_with('-'), digits),
        None => (false, text),
    };
    let lower = digits.to_ascii_lowercase();
    let (base, digits) = match lower.as_bytes() {
        [b'0', b'x', _, ..] => (16, &lower[2..]),
        [b'0', b'b', _, ..] => (2, &lower[2..]),
        [b'0', b'o', _, ..] => (8, &lower[2..]),
        [b'0', _, ..] => (8, &lower[1..]),
        _ => (10, lower.as_str()),
    };
    if digits.starts_with(['+', '-']) {
        return None;
    }
    let n = i128::from(u64::from_str_radix(digits, base).ok()?);
    match i64::try_from(if negative { -n } else { n }) {
        Ok(n) => Some(Some(n)),
        // Only a text without a sign can be one without a sign.
        Err(_) => text
            .starts_with(|c: char| c.is_ascii_digit())
            .then_some(None),
    }
}

/// Whether a text has the form of a decimal number, as YAML 1.2 has it.
pub fn is_decimal(text: &str) -> bool {
    let text = text.strip_prefix(['+', '-']).unwrap_or(text);
    let (mantissa, exponent) = match text.split_once(['e', 'E']) {
        Some((mantissa, exponent)) => (mantissa, Some(exponent)),
        None => (text, None),
    };
    let digits = |text: &str| text.bytes().all(|b| b.is_ascii_digit());
    let (whole, part) = mantissa.split_once('.').unwrap_or((mantissa, "0"));
    (!whole.is_empty() || !part.is_empty() && mantissa.starts_with('.'))
        && digits(whole)
        && digits(part)
        && exponent.is_none_or(|e| {
            let e = e.strip_prefix(['+', '-']).unwrap_or(e);
            !e.is_empty() && digits(e)
        })
}

/// A finite double as strconv.ParseFloat reads it: also with a hexadecimal
/// mantissa, and with underscores between digits.
pub fn double(text: &str) -> Option<f64> {
    let plain;
    let mut text = text;
    if text.contains('_') {
        if !underscores(text) {
            return None;
        }
        plain = text.replace('_', "");
        text = &plain;
    }
    let bare = text.strip_prefix(['+', '-']).unwrap_or(text);
    if let Some(digits) = bare.strip_prefix("0x").or(bare.strip_prefix("0X")) {
        let f = hexadecimal(digits)?;
        return Some(if text.starts_with('-') { -f } else { f });
    }
    if !is_decimal(text) {
        return None;
    }
    text.parse().ok().filter(|f: &f64| f.is_finite())
}

/// Whether each underscore stands between digits or after the prefix of a base.
fn underscores(text: &str) -> bool {
    let text = text.strip_prefix(['+', '-']).unwrap_or(text).as_bytes();
    let base = match text {
        [b'0', base, ..] => base.to_ascii_lowercase(),
        _ => 0,
    };
    let (mut last, rest) = match base {
        b'x' | b'b' | b'o' => (b'0', &text[2..]),
        _ => (b'^', text),
    };
    for c in rest {
        let digit = c.is_ascii_digit() || base == b'x' && c.is_ascii_hexdigit();
        let now = match c {
            _ if digit => b'0',
            b'_' if last == b'0' => b'_',
            b'_' => return false,
            _ if last == b'_' => return false,
            _ => b'!',
        };
        last = now;
    }
    last != b'_'
}

fn hexadecimal(text: &str) -> Option<f64> {
    let (digits, exponent) = text.split_once(['p', 'P'])?;
    let bare = exponent.strip_prefix(['+', '-']).unwrap_or(exponent);
    if bare.is_empty() || !bare.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    let (whole, part) = digits.split_once('.').unwrap_or((digits, ""));
    if whole.len() + part.len() == 0 {
        return None;
    }
    // The bits after the first 60 only matter as whether there is one.
    let (mut mantissa, mut shift) = (0u64, 0i64);
    for (after, c) in whole
        .chars()
        .map(|c| (false, c))
        .chain(part.chars().map(|c| (true, c)))
    {
        let digit = u64::from(c.to_digit(16)?);
        if mantissa >> 56 == 0 {
            mantissa = mantissa << 4 | digit;
            shift -= if after { 4 } else { 0 };
        } else {
            mantissa |= u64::from(digit != 0);
            shift += if after { 0 } else { 4 };
        }
    }
    let size: i64 = bare.parse().map_or(10_000, |e: i64| e.min(10_000));
    let mut exp = shift
        + if exponent.starts_with('-') {
            -size
        } else {
            size
        };
    if mantissa == 0 {
        return Some(0.0);
    }
    // 53 bits and two for rounding, fewer for a number without a leading one.
    while mantissa >> 54 == 0 {
        mantissa <<= 1;
        exp -= 1;
    }
    while mantissa >> 55 != 0 || mantissa > 1 && exp < -1076 {
        mantissa = mantissa >> 1 | mantissa & 1;
        exp += 1;
    }
    let round = mantissa & 3;
    mantissa >>= 2;
    exp += 2;
    if round == 3 || round == 2 && mantissa & 1 == 1 {
        mantissa += 1;
    }
    if mantissa >> 53 != 0 {
        mantissa >>= 1;
        exp += 1;
    }
    // A small number has no leading one and the lowest exponent.
    let exponent = if mantissa >> 52 == 0 { 0 } else { exp + 1075 };
    (exponent < 2047).then(|| f64::from_bits(mantissa & ((1 << 52) - 1) | (exponent as u64) << 52))
}

/// The shortest digits of a double, and its exponent.
fn digits(f: f64) -> (String, i32) {
    let split = |text: String| {
        let (mantissa, exponent) = text.split_once('e').unwrap_or((&text, "0"));
        (mantissa.replace('.', ""), exponent.parse().unwrap_or(0))
    };
    let (up, exponent) = split(format!("{:e}", f.abs()));
    // Of two that are as near, Go has the even one and Rust the larger one.
    if let Ok(n) = up.parse::<u64>()
        && n % 2 == 1
    {
        let down = (n - 1).to_string();
        // A double has at most 767 digits.
        let (all, _) = split(format!("{:.770e}", f.abs()));
        let half = all
            .strip_prefix(&down)
            .and_then(|rest| rest.strip_prefix('5'));
        if half.is_some_and(|rest| rest.bytes().all(|b| b == b'0'))
            && scientific(&down, exponent).parse() == Ok(f.abs())
        {
            return (down, exponent);
        }
    }
    (up, exponent)
}
fn scientific(digits: &str, exponent: i32) -> String {
    let (first, rest) = digits.split_at(1);
    let dot = if rest.is_empty() { "" } else { "." };
    format!("{first}{dot}{rest}e{exponent:+03}")
}
fn with_sign(f: f64, text: String) -> String {
    if f.is_sign_negative() {
        format!("-{text}")
    } else {
        text
    }
}

/// The digits without an exponent at the end.
fn plain(digits: &str, exponent: i32) -> String {
    let zeros = |count: i32| "0".repeat(count.max(0) as usize);
    let size = digits.len() as i32;
    if exponent < 0 {
        return format!("0.{}{digits}", zeros(-exponent - 1));
    }
    if size <= exponent + 1 {
        return format!("{digits}{}", zeros(exponent + 1 - size));
    }
    let (whole, part) = digits.split_at(exponent as usize + 1);
    format!("{whole}.{part}")
}

/// As strconv.FormatFloat(f, 'g', -1, 64).
pub fn text(f: f64) -> String {
    let (digits, exponent) = digits(f);
    with_sign(
        f,
        if !(-4..6).contains(&exponent) {
            scientific(&digits, exponent)
        } else {
            plain(&digits, exponent)
        },
    )
}

/// As encoding/json writes a double.
pub fn json(f: f64) -> String {
    let (digits, exponent) = digits(f);
    with_sign(
        f,
        if f != 0.0 && (f.abs() < 1e-6 || f.abs() >= 1e21) {
            // e-09 is e-9 there.
            scientific(&digits, exponent).replace("e-0", "e-")
        } else {
            plain(&digits, exponent)
        },
    )
}
