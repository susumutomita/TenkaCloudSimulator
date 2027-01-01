//! Compare the decimal strings used by the budget service without rounding a
//! percentage product to a binary float. Inputs are at most 32 bytes each.
use super::{Fault, Result};
use serde_json::Value;
use std::cmp::Ordering;

struct Decimal {
    digits: Vec<u8>,
    scale: i32,
}
impl Decimal {
    fn parse(raw: &str) -> Result<Self> {
        if raw.len() > 32 || !raw.parse::<f64>().is_ok_and(|n| n.is_finite() && n >= 0.) {
            return Err(Fault::Invalid);
        }
        let (mantissa, exponent) = match raw.split_once(['E', 'e']) {
            Some((m, e)) => (
                m,
                e.parse::<i32>()
                    .ok()
                    .filter(|n| (-300..=300).contains(n))
                    .ok_or(Fault::Invalid)?,
            ),
            None => (raw, 0),
        };
        let fraction = mantissa.split_once('.').map_or(0, |(_, f)| f.len() as i32);
        let digits = mantissa
            .bytes()
            .filter(u8::is_ascii_digit)
            .map(|b| b - b'0')
            .rev()
            .collect();
        Ok(Self {
            digits,
            scale: exponent - fraction,
        })
    }
    fn percentage(self, limit: Self) -> Self {
        let mut digits = vec![0; self.digits.len() + limit.digits.len() + 1];
        for (i, a) in self.digits.iter().enumerate() {
            let mut carry = 0;
            for (j, b) in limit.digits.iter().enumerate() {
                let n = digits[i + j] + a * b + carry;
                digits[i + j] = n % 10;
                carry = n / 10;
            }
            digits[i + limit.digits.len()] = carry;
        }
        Self {
            digits,
            scale: self.scale + limit.scale - 2,
        }
    }
    fn compare(mut self, mut other: Self) -> Ordering {
        let scale = self.scale.min(other.scale);
        for n in [&mut self, &mut other] {
            while n.digits.last() == Some(&0) {
                n.digits.pop();
            }
            if !n.digits.is_empty() {
                n.digits.reverse();
                n.digits
                    .resize(n.digits.len() + (n.scale - scale) as usize, 0);
            }
        }
        self.digits
            .len()
            .cmp(&other.digits.len())
            .then(self.digits.cmp(&other.digits))
    }
}
pub(super) fn stored_limit(raw: &str) -> Result<()> {
    Decimal::parse(raw).map(|_| ()).map_err(|_| Fault::Storage)
}
pub(super) fn crossed(bytes: i64, limit: &str, rule: &Value) -> Result<bool> {
    let mut threshold = Decimal::parse(&rule["Threshold"].to_string())?;
    match rule["ThresholdType"].as_str() {
        Some("PERCENTAGE") => threshold = threshold.percentage(Decimal::parse(limit)?),
        Some("ABSOLUTE_VALUE") => (),
        _ => return Err(Fault::Invalid),
    }
    let order = Decimal::parse(&bytes.to_string())?.compare(threshold);
    match rule["ComparisonOperator"].as_str() {
        Some("GREATER_THAN") => Ok(order.is_gt()),
        Some("LESS_THAN") => Ok(order.is_lt()),
        Some("EQUAL_TO") => Ok(order.is_eq()),
        _ => Err(Fault::Invalid),
    }
}
