use std::{collections::BTreeSet, fmt::Write, sync::LazyLock};

pub const MONTHS: [&str; 12] = [
    "JAN", "FEB", "MAR", "APR", "MAY", "JUN", "JUL", "AUG", "SEP", "OCT", "NOV", "DEC",
];
pub const DAYS: [&str; 7] = ["SUN", "MON", "TUE", "WED", "THU", "FRI", "SAT"];

// Go %q, without the query decoder's field-name clipping.
fn quote(s: &str) -> String {
    static PRINTABLE: LazyLock<regex::Regex> =
        LazyLock::new(|| regex::Regex::new(r"[\pL\pM\pN\pP\pS]").unwrap());
    let mut out = String::from("\"");
    for c in s.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\x07' => out.push_str("\\a"),
            '\x08' => out.push_str("\\b"),
            '\t' => out.push_str("\\t"),
            '\n' => out.push_str("\\n"),
            '\x0b' => out.push_str("\\v"),
            '\x0c' => out.push_str("\\f"),
            '\r' => out.push_str("\\r"),
            c if c.is_ascii_control() => write!(out, "\\x{:02x}", c as u32).unwrap(),
            c if !c.is_ascii() && !PRINTABLE.is_match(c.encode_utf8(&mut [0; 4])) => {
                if (c as u32) <= 0xffff {
                    write!(out, "\\u{:04x}", c as u32).unwrap()
                } else {
                    write!(out, "\\U{:08x}", c as u32).unwrap()
                }
            }
            _ => out.push(c),
        }
    }
    out.push('"');
    out
}

fn digits(s: &str) -> bool {
    !s.is_empty() && s.bytes().all(|b| b.is_ascii_digit())
}

fn value(s: &str, low: i32, names: &[&str]) -> Result<i64, String> {
    if digits(s) {
        return s
            .parse()
            .map_err(|_| format!("strconv.Atoi: parsing {}: value out of range", quote(s)));
    }
    // strings.ToUpper uses one Unicode scalar per input character.
    let upper: String = s
        .chars()
        .map(|c| {
            let mut it = c.to_uppercase();
            let first = it.next().unwrap_or(c);
            if it.next().is_some() { c } else { first }
        })
        .collect();
    names
        .iter()
        .position(|name| *name == upper)
        .map(|i| i as i64 + i64::from(low))
        .ok_or_else(|| format!("value {} is not supported", quote(s)))
}

/// Expand a list of bounded values, ranges and steps. A stepped singleton
/// extends to the upper bound. The maximum step is the endpoint difference.
pub fn field(text: &str, low: i32, high: i32, names: &[&str]) -> Result<BTreeSet<i32>, String> {
    let mut out = BTreeSet::new();
    for part in text.split(',') {
        let (body, step) = if let Some((body, suffix)) = part.split_once('/') {
            let n = suffix
                .parse::<i64>()
                .ok()
                .filter(|n| digits(suffix) && (1..=i64::from(high) - i64::from(low)).contains(n))
                .ok_or_else(|| format!("step {} is invalid", quote(suffix)))?;
            (body, Some(n))
        } else {
            (part, None)
        };
        let (first, last) = if body == "*" {
            (i64::from(low), i64::from(high))
        } else if let Some((a, b)) = body.split_once('-') {
            (value(a, low, names)?, value(b, low, names)?)
        } else {
            let n = value(body, low, names)?;
            (n, if step.is_some() { i64::from(high) } else { n })
        };
        if first < i64::from(low) || last > i64::from(high) || first > last {
            return Err(format!(
                "range {} is outside {low}-{high} or reversed",
                quote(part)
            ));
        }
        let mut current = first;
        while current <= last {
            out.insert(current as i32);
            current += step.unwrap_or(1);
        }
    }
    Ok(out)
}
