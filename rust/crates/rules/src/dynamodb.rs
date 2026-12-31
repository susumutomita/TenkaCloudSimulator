//! Decimal identity and the supported partition-key conditions. Keep the
//! original attribute text for storage, even when two keys compare equal.
//! https://docs.aws.amazon.com/amazondynamodb/latest/developerguide/Constraints.html
use alloc::{format, string::String};

fn exponent(text: &str) -> Option<i64> {
    let digits = text.strip_prefix(['+', '-']).unwrap_or(text);
    if digits.is_empty() || !digits.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    let digits = digits.trim_start_matches('0');
    if digits.len() > 9 {
        return None;
    }
    if digits.is_empty() {
        return Some(0);
    }
    let n = digits.parse::<i64>().ok()?;
    Some(if text.starts_with('-') { -n } else { n })
}

/// Return plain decimal spelling and the simulator's approximate byte size.
/// Precision is counted after removing both leading and trailing zeros.
pub fn decimal(text: &str) -> Option<(String, i64)> {
    let unsigned = text.strip_prefix(['+', '-']).unwrap_or(text);
    let (mantissa, power) = match unsigned.split_once(['e', 'E']) {
        Some((m, e)) => (m, exponent(e)?),
        None => (unsigned, 0),
    };
    let (whole, fraction) = mantissa.split_once('.').unwrap_or((mantissa, ""));
    if (whole.is_empty() && fraction.is_empty())
        || !whole
            .bytes()
            .chain(fraction.bytes())
            .all(|b| b.is_ascii_digit())
    {
        return None;
    }
    let digits = format!("{whole}{fraction}");
    let digits = digits.trim_start_matches('0');
    if digits.is_empty() {
        return Some(("0".into(), 2));
    }
    let significant = digits.trim_end_matches('0');
    // The distance from the first significant digit to the decimal point
    // is one greater than the scientific exponent. Bound it before padding.
    let point = digits.len() as i64 - fraction.len() as i64 + power;
    if significant.len() > 38 || !(-129..=126).contains(&point) {
        return None;
    }
    let mut out = String::new();
    if text.starts_with('-') {
        out.push('-');
    }
    if point <= 0 {
        out.push_str("0.");
        out.extend(core::iter::repeat_n('0', (-point) as usize));
        out.push_str(significant);
    } else if point as usize >= significant.len() {
        out.push_str(significant);
        out.extend(core::iter::repeat_n(
            '0',
            point as usize - significant.len(),
        ));
    } else {
        let (left, right) = significant.split_at(point as usize);
        out.push_str(left);
        out.push('.');
        out.push_str(right);
    }
    Some((out, significant.len().div_ceil(2) as i64 + 1))
}

pub fn canonical_number(text: &str) -> Option<String> {
    decimal(text).map(|(canonical, _)| canonical)
}

pub fn condition(expr: &str, partition: &str) -> Option<&'static str> {
    let compact: String = expr.split_whitespace().collect();
    if compact.is_empty() {
        return Some("");
    }
    let prefix = compact.strip_suffix(')')?.strip_suffix(partition)?;
    match prefix {
        "attribute_not_exists(" => Some("not_exists"),
        "attribute_exists(" => Some("exists"),
        _ => None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn decimal_spelling_and_storage_precision() {
        for (input, canonical, size) in [
            ("-.012300e4", "-123", 3),
            ("+001.2300", "1.23", 3),
            ("-0.0", "0", 2),
            ("0e999999999", "0", 2),
            ("1000.", "1000", 2),
            ("0.00012e+00001", "0.0012", 2),
            ("2e-2", "0.02", 2),
            ("0002.000", "2", 2),
            (".1", "0.1", 2),
        ] {
            assert_eq!(decimal(input), Some((canonical.into(), size)), "{input}");
        }
        assert_eq!(
            canonical_number("1e-130"),
            Some(format!("0.{}1", "0".repeat(129)))
        );
        assert_eq!(
            canonical_number("1e125"),
            Some(format!("1{}", "0".repeat(125)))
        );
        assert_eq!(decimal(&"9".repeat(38)), Some(("9".repeat(38), 20)));
        assert_eq!(decimal(&"9".repeat(39)), None);
        for input in [
            "",
            ".",
            "1/2",
            "0x10",
            "NaN",
            "Infinity",
            " 1",
            "1 ",
            "1e",
            "-+1",
            "1e-131",
            "1e126",
            "0e9999999999",
            "1e++",
            "2e-+2",
            "1.2.3",
            "１",
        ] {
            assert_eq!(decimal(input), None, "{input}");
        }
    }
    #[test]
    fn only_conditions_on_the_partition_key() {
        assert_eq!(condition("  ", "id"), Some(""));
        assert_eq!(condition("attribute_exists ( id )", "id"), Some("exists"));
        assert_eq!(
            condition("attribute_not_exists(\u{3000}id)", "id"),
            Some("not_exists")
        );
        for expr in [
            "attribute_exists(sort)",
            "attribute_exists(id) AND true",
            "Attribute_exists(id)",
            "id = :id",
        ] {
            assert_eq!(condition(expr, "id"), None);
        }
    }
}
