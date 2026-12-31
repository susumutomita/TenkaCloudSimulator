//! Go accepts separators and hexadecimal floats in strings (also in Query).
//! Keep explicit Inf/NaN distinct from overflow for timestamp diagnostics.

pub(super) fn parse(s: &str) -> Option<f64> {
    let unsigned = s.strip_prefix(['-', '+']).unwrap_or(s);
    if unsigned.starts_with("0x") || unsigned.starts_with("0X") {
        let n = hex(&unsigned[2..])?;
        return Some(if s.starts_with('-') { -n } else { n });
    }
    if s.eq_ignore_ascii_case("nan") {
        return Some(f64::NAN);
    }
    if unsigned.eq_ignore_ascii_case("inf") || unsigned.eq_ignore_ascii_case("infinity") {
        return Some(if s.starts_with('-') {
            f64::NEG_INFINITY
        } else {
            f64::INFINITY
        });
    }
    let n = if s.contains('_') {
        if !separators(s, false) {
            return None;
        }
        s.replace('_', "").parse::<f64>().ok()?
    } else {
        s.parse::<f64>().ok()?
    };
    n.is_finite().then_some(n)
}

fn separators(s: &str, hex: bool) -> bool {
    let digit = |b: &u8| b.is_ascii_digit() || hex && b.is_ascii_hexdigit();
    let bytes = s.as_bytes();
    bytes.iter().enumerate().all(|(i, b)| {
        *b != b'_'
            || (if i == 0 { hex } else { digit(&bytes[i - 1]) })
                && bytes.get(i + 1).is_some_and(digit)
    })
}

fn hex(s: &str) -> Option<f64> {
    let (mantissa, exponent) = s.split_once(['p', 'P'])?;
    if !separators(mantissa, true) || !separators(exponent, false) {
        return None;
    }
    let digits = exponent.strip_prefix(['+', '-']).unwrap_or(exponent);
    if digits.is_empty() {
        return None;
    }
    let mut exp = 0i64;
    for b in digits.bytes().filter(|&b| b != b'_') {
        if !b.is_ascii_digit() {
            return None;
        }
        exp = exp.saturating_mul(10).saturating_add(i64::from(b - b'0'));
    }
    if exponent.starts_with('-') {
        exp = -exp;
    }
    // Keep enough leading bits for one rounding step, including subnormals.
    let mut head = 0u64;
    let mut sticky = false;
    let mut point = false;
    let mut any = false;
    for c in mantissa.chars() {
        if c == '_' {
            continue;
        }
        if !point && c == '.' {
            point = true;
            continue;
        }
        let digit = u64::from(c.to_digit(16)?);
        any = true;
        if point {
            exp = exp.saturating_sub(4);
        }
        if head < 1 << 56 {
            head = (head << 4) | digit;
        } else {
            exp = exp.saturating_add(4);
            sticky |= digit != 0;
        }
    }
    if !any {
        return None;
    }
    if head == 0 {
        return Some(0.);
    }
    let width = 64 - head.leading_zeros();
    let power = exp.saturating_add(i64::from(width) - 1);
    if power > 1023 {
        return None;
    }
    if power < -1075 {
        return Some(0.);
    }
    let keep = (power + 1075).min(53) as u32;
    let rounded = if width <= keep {
        head << (keep - width)
    } else {
        let shift = width - keep;
        let top = head >> shift;
        let rest = head & ((1 << shift) - 1);
        let half = 1 << (shift - 1);
        top + u64::from(rest > half || rest == half && (sticky || top & 1 != 0))
    };
    // Include the leading one in the exponent, carrying into the next
    // exponent when rounding from a significand of all ones.
    let bits = (((power + 1022).max(0) as u64) << 52) + rounded;
    let n = f64::from_bits(bits);
    n.is_finite().then_some(n)
}
