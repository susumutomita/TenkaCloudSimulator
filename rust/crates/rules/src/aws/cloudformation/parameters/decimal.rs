//! Compare finite decimal strings without floating-point conversion. For a
//! non-zero value the position of its highest decimal digit determines the
//! order first, followed by the significant digits with trailing zeros removed.
use alloc::string::String;
use core::cmp::Ordering;

#[derive(Eq, PartialEq, Debug)]
pub(super) struct Decimal {
    sign: i8,
    position: i16,
    digits: String,
}

impl Ord for Decimal {
    fn cmp(&self, other: &Self) -> Ordering {
        self.sign.cmp(&other.sign).then_with(|| {
            let order = (self.position, &self.digits).cmp(&(other.position, &other.digits));
            if self.sign < 0 {
                order.reverse()
            } else {
                order
            }
        })
    }
}
impl PartialOrd for Decimal {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}

fn digits(raw: &str) -> bool {
    !raw.is_empty() && raw.bytes().all(|b| b.is_ascii_digit())
}

pub(super) fn parse(raw: &str) -> Result<Decimal, &'static str> {
    const INVALID: &str = "expected bounded finite decimal number";
    if raw.len() > 128 {
        return Err(INVALID);
    }
    let unsigned = raw.strip_prefix('-').unwrap_or(raw);
    let (mantissa, exponent) = unsigned.split_once(['e', 'E']).unwrap_or((unsigned, "0"));
    let (integer, fraction) = match mantissa.split_once('.') {
        Some((i, f)) if digits(f) => (i, f),
        Some(_) => return Err(INVALID),
        None => (mantissa, ""),
    };
    if !digits(integer)
        || integer.len() > 1 && integer.starts_with('0')
        || !digits(exponent.strip_prefix(['+', '-']).unwrap_or(exponent))
    {
        return Err(INVALID);
    }
    let exp = exponent
        .parse::<i16>()
        .ok()
        .filter(|n| (-308..=308).contains(n))
        .ok_or("numeric exponent exceeds local bound")?;
    let all = [integer, fraction].concat();
    let trimmed = all.trim_start_matches('0');
    if trimmed.is_empty() {
        return Ok(Decimal {
            sign: 0,
            position: 0,
            digits: String::new(),
        });
    }
    Ok(Decimal {
        sign: if raw.starts_with('-') { -1 } else { 1 },
        position: exp + trimmed.len() as i16 - fraction.len() as i16,
        digits: trimmed.trim_end_matches('0').into(),
    })
}
