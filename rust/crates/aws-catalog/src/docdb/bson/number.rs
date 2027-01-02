//! BSON numbers share equality across widths, binary64 and Decimal128.
//! Keep a signed coefficient times powers of two and five. Each original
//! coefficient fits in i128. Only a close mixed-radix comparison may need
//! more space, and never needs the full range of decimal exponents.
use super::B;
use std::cmp::Ordering;

#[derive(PartialEq, Eq, PartialOrd, Ord)]
enum Class {
    Nan,
    NegativeInfinity,
    Finite,
    PositiveInfinity,
}
use Class::*;

struct Number {
    class: Class,
    digits: i128,
    two: i32,
    five: i32,
}

pub fn nan(v: &B) -> bool {
    match v {
        B::Double(x) => x.is_nan(),
        B::Decimal(h, _) => h >> 58 & 31 == 31,
        _ => false,
    }
}

pub fn integer(v: &B) -> Option<i64> {
    match v {
        B::Int(i) => Some(i64::from(*i)),
        B::Long(i) => Some(*i),
        B::Double(x) if x.trunc() == *x && x.abs() < (1u64 << 62) as f64 => Some(*x as i64),
        B::Decimal(..) => {
            let n = number(v);
            (n.class == Finite && n.digits == 0).then_some(0)
        }
        _ => None,
    }
}

fn number(v: &B) -> Number {
    let mut n = Number {
        class: Finite,
        digits: 0,
        two: 0,
        five: 0,
    };
    match *v {
        B::Int(x) => n.digits = x.into(),
        B::Long(x) => n.digits = x.into(),
        B::Double(x) => {
            if x.is_nan() {
                n.class = Nan;
            } else if x.is_infinite() {
                n.class = if x.is_sign_negative() {
                    NegativeInfinity
                } else {
                    PositiveInfinity
                };
            } else {
                let bits = x.to_bits();
                let biased = ((bits >> 52) & 2047) as i32;
                let fraction = bits & ((1 << 52) - 1);
                n.digits = i128::from(if biased == 0 {
                    fraction
                } else {
                    fraction | (1 << 52)
                });
                if x.is_sign_negative() {
                    n.digits = -n.digits;
                }
                n.two = biased.max(1) - 1023 - 52;
            }
        }
        B::Decimal(high, low) => {
            match (high >> 58) & 31 {
                31 => n.class = Nan,
                30 => {
                    n.class = if high >> 63 == 1 {
                        NegativeInfinity
                    } else {
                        PositiveInfinity
                    }
                }
                0..=23 => {
                    let coefficient = (i128::from(high & ((1 << 49) - 1)) << 64) | i128::from(low);
                    if coefficient < 10i128.pow(34) {
                        n.digits = if high >> 63 == 1 {
                            -coefficient
                        } else {
                            coefficient
                        };
                        n.two = ((high >> 49) & 0x3fff) as i32 - 6176;
                        n.five = n.two;
                    }
                }
                _ => {} // Noncanonical coefficients stand for zero.
            }
        }
        _ => unreachable!("only numeric BSON values"),
    }
    n
}

pub(super) fn canonical(v: &B) -> String {
    let mut n = number(v);
    match n.class {
        Nan => return "NaN".into(),
        NegativeInfinity => return "-Inf".into(),
        PositiveInfinity => return "+Inf".into(),
        Finite if n.digits == 0 => return "0".into(),
        Finite => {}
    }
    let shift = n.digits.trailing_zeros();
    n.digits >>= shift;
    n.two += shift as i32;
    while n.digits % 5 == 0 {
        n.digits /= 5;
        n.five += 1;
    }
    let mut digits = n.digits.unsigned_abs();
    let mut chars = Vec::new();
    while digits != 0 {
        chars.push(char::from_digit((digits % 36) as u32, 36).unwrap());
        digits /= 36;
    }
    if n.digits < 0 {
        chars.push('-');
    }
    format!(
        "{},{},{}",
        chars.into_iter().rev().collect::<String>(),
        n.two,
        n.five
    )
}

pub(super) fn compare(a: &B, b: &B) -> Ordering {
    if let (B::Double(x), B::Double(y)) = (a, b) {
        return x
            .partial_cmp(y)
            .unwrap_or_else(|| y.is_nan().cmp(&x.is_nan()));
    }
    let (n, m) = (number(a), number(b));
    let rank = n
        .class
        .cmp(&m.class)
        .then_with(|| n.digits.signum().cmp(&m.digits.signum()));
    if !rank.is_eq() || n.digits == 0 {
        return rank;
    }
    let two = n.two - m.two;
    let five = n.five - m.five;
    if two == 0 && five == 0 {
        return n.digits.cmp(&m.digits);
    }
    let a = n.digits.unsigned_abs();
    let b = m.digits.unsigned_abs();
    // The estimate ignores less than one bit of each coefficient. Close
    // values are compared exactly after clearing the common powers.
    let bits = b.leading_zeros() as i32 - a.leading_zeros() as i32 + two;
    let estimate = f64::from(bits) + f64::from(five) * 5f64.log2();
    let magnitude = if estimate.abs() > 2.0 {
        estimate.total_cmp(&0.0)
    } else {
        let x = scaled(a, two, five);
        let y = scaled(b, -two, -five);
        x.len()
            .cmp(&y.len())
            .then_with(|| x.iter().rev().cmp(y.iter().rev()))
    };
    if n.digits < 0 {
        magnitude.reverse()
    } else {
        magnitude
    }
}

// Little-endian base 2^32 limbs. Scale by nonnegative powers, batching
// at most 13 factors of five per pass to keep products within u64.
fn scaled(mut x: u128, two: i32, mut five: i32) -> Vec<u32> {
    let shift = two.max(0) as usize;
    let mut words = vec![0; shift / 32];
    while x != 0 {
        words.push(x as u32);
        x >>= 32;
    }
    multiply(&mut words, 1 << (shift % 32));
    while five > 0 {
        let step = five.min(13);
        multiply(&mut words, 5u32.pow(step as u32));
        five -= step;
    }
    words
}
fn multiply(words: &mut Vec<u32>, factor: u32) {
    let mut carry = 0;
    for word in words.iter_mut() {
        let product = u64::from(*word) * u64::from(factor) + carry;
        *word = product as u32;
        carry = product >> 32;
    }
    if carry != 0 {
        words.push(carry as u32);
    }
}
