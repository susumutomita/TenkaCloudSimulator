//! Exact moments of one bounded CSV column. Every finite double is an
//! integer multiple of 2^-1074. With fewer than 2^20 rows the squared sum
//! needs at most 2*(2098+20) bits, plus two bits for midpoint comparisons.
use serde_json::{Value, json};
use std::cmp::Ordering;
use std::collections::BTreeSet;

#[derive(Clone, Eq, PartialEq, Ord, PartialOrd)]
struct Wide([u64; 67]); // most significant first
impl Default for Wide {
    fn default() -> Self {
        Self([0; 67])
    }
}
impl Wide {
    fn add_word(&mut self, mut i: usize, mut word: u64) {
        while word != 0 {
            let (sum, carry) = self.0[66 - i].overflowing_add(word);
            self.0[66 - i] = sum;
            word = u64::from(carry);
            i += 1;
        }
    }
    fn add(&mut self, n: u128, shift: usize) {
        let (i, b) = (shift / 64, shift % 64);
        self.add_word(i, (n << b) as u64);
        self.add_word(i + 1, (n >> (64 - b)) as u64);
        if b != 0 {
            self.add_word(i + 2, (n >> (128 - b)) as u64)
        }
    }
    fn sub(mut self, other: &Self) -> Self {
        let mut borrow = false;
        for (a, b) in self.0.iter_mut().zip(other.0).rev() {
            let (d, c) = a.overflowing_sub(b);
            let (e, f) = d.overflowing_sub(u64::from(borrow));
            *a = e;
            borrow = c || f;
        }
        debug_assert!(!borrow);
        self
    }
    fn times(&self, n: u64) -> Self {
        let mut out = Self::default();
        for (i, &v) in self.0.iter().rev().enumerate() {
            if v != 0 {
                out.add(v as u128 * n as u128, i * 64)
            }
        }
        out
    }
    fn square(&self) -> Self {
        let mut out = Self::default();
        for (i, &v) in self.0.iter().rev().enumerate().filter(|(_, v)| **v != 0) {
            for (j, &w) in self.0.iter().rev().enumerate().filter(|(_, w)| **w != 0) {
                out.add(v as u128 * w as u128, (i + j) * 64)
            }
        }
        out
    }
    // Compare the exact result to each adjacent pair's midpoint. Positive
    // finite f64 bit patterns are ordered, including subnormals and zero.
    fn rounded(&self, count: u64, root: bool) -> f64 {
        let target = self.times(if root { 4 } else { 2 });
        let (mut lo, mut hi) = (0, f64::MAX.to_bits());
        while lo < hi {
            let mid = lo + (hi - lo) / 2;
            let (m, b) = parts(mid);
            let mut test = Self::default();
            test.add((2 * m as u128 + 1) * count as u128, b);
            if root {
                test = test.square()
            }
            match target.cmp(&test) {
                Ordering::Equal => return f64::from_bits(mid + (mid & 1)),
                Ordering::Less => hi = mid,
                Ordering::Greater => lo = mid + 1,
            }
        }
        f64::from_bits(lo)
    }
}
fn parts(bits: u64) -> (u64, usize) {
    let exp = ((bits >> 52) & 2047) as usize;
    let mantissa = bits & ((1 << 52) - 1);
    (
        mantissa | (u64::from(exp != 0) << 52),
        exp.saturating_sub(1),
    )
}
#[derive(Clone, Copy, PartialEq, PartialOrd)]
enum Numeric {
    Int(i64),
    Float(f64),
}
impl Numeric {
    fn text(self) -> String {
        match self {
            Self::Int(n) => n.to_string(),
            Self::Float(0.) => "0".into(),
            Self::Float(n) if (1e-4..1e6).contains(&n.abs()) => n.to_string(),
            Self::Float(n) => {
                let s = format!("{n:e}");
                let (base, exponent) = s.split_once('e').unwrap();
                format!("{base}e{:+03}", exponent.parse::<i32>().unwrap())
            }
        }
    }
}
#[derive(Default)]
pub(super) struct Column {
    count: u64,
    nulls: u64,
    nans: u64,
    distinct: BTreeSet<String>,
    positive: Wide,
    negative: Wide,
    squares: Wide,
    range: Option<(Numeric, Numeric)>,
}
impl Column {
    pub(super) fn observe(&mut self, kind: &str, s: &str) -> Result<(), String> {
        if s.is_empty() {
            if !matches!(kind, "integer" | "float") {
                return Err("is empty; only integer and float attributes may be missing.".into());
            }
            self.nulls += 1;
            return Ok(());
        }
        self.count += 1;
        self.distinct.insert(s.into());
        let (value, negative, m, shift) = match kind {
            "integer" => {
                let n = s
                    .parse::<i64>()
                    .map_err(|_| format!(": {s:?} is not an integer."))?;
                (Numeric::Int(n), n < 0, n.unsigned_abs(), 1074)
            }
            "float" => {
                let n = s
                    .parse::<f64>()
                    .ok()
                    .filter(|n| !n.is_infinite())
                    .ok_or_else(|| format!(": {s:?} is not a finite float."))?;
                if n.is_nan() {
                    self.nans += 1;
                    return Ok(());
                }
                let (m, b) = parts(n.to_bits());
                (Numeric::Float(n), n < 0., m, b)
            }
            _ => return Ok(()),
        };
        let (min, max) = self.range.get_or_insert((value, value));
        if value < *min {
            *min = value
        }
        if value > *max {
            *max = value
        }
        let total = if negative {
            &mut self.negative
        } else {
            &mut self.positive
        };
        total.add(m as u128, shift);
        self.squares.add(m as u128 * m as u128, shift * 2);
        Ok(())
    }
    pub(super) fn output(self) -> Value {
        let mut out = json!({"Count":self.count,"CountDistinct":self.distinct.len(),"CountNull":self.nulls,"CountNan":self.nans});
        if let Some((lo, hi)) = self.range {
            let n = self.count - self.nans;
            let (sum, sign) = if self.negative > self.positive {
                (self.negative.sub(&self.positive), -1.)
            } else {
                (self.positive.sub(&self.negative), 1.)
            };
            let spread = self.squares.times(n).sub(&sum.square());
            out["Min"] = json!(lo.text());
            out["Max"] = json!(hi.text());
            out["Avg"] = super::super::number(sign * sum.rounded(n, false));
            out["Stddev"] = super::super::number(spread.rounded(n, true));
        }
        out
    }
}
// Same boundary values as TestForecastImportStatisticsAreExact.
#[test]
fn exact_moments_in_both_orders() {
    for (kind, values, min, max, avg, stddev) in [
        (
            "float",
            "1.7976931348623157e308",
            "1.7976931348623157e+308",
            "1.7976931348623157e+308",
            1.7976931348623157e308_f64,
            0_f64,
        ),
        ("float", "0.1 0.1 0.1", "0.1", "0.1", 0.1_f64, 0_f64),
        (
            "float",
            "100000000 100000002",
            "1e+08",
            "1.00000002e+08",
            100000001_f64,
            1_f64,
        ),
        (
            "float",
            "0.1 1.1 1.7",
            "0.1",
            "1.7",
            0.9666666666666667_f64,
            0.6599663291074443_f64,
        ),
        (
            "float",
            "4503599627370496 4503599627370497",
            "4.503599627370496e+15",
            "4.503599627370497e+15",
            4503599627370496_f64,
            0.5_f64,
        ),
        (
            "float",
            "5.2e152 1.3397720458579197e154",
            "5.2e+152",
            "1.3397720458579197e+154",
            6.958860229289599e153_f64,
            6.4388602292895984e153_f64,
        ),
        (
            "float",
            "1.2076679759428935e170 1.2076679759428932e170",
            "1.2076679759428932e+170",
            "1.2076679759428935e+170",
            1.2076679759428932e170_f64,
            1.3407807929942597e154_f64,
        ),
        (
            "float",
            "1.7e308 1.7e308",
            "1.7e+308",
            "1.7e+308",
            1.7e308_f64,
            0_f64,
        ),
        (
            "float",
            "1.7976931348623157e308 -1.7976931348623157e308 0",
            "-1.7976931348623157e+308",
            "1.7976931348623157e+308",
            0_f64,
            1.4678102981723262e308_f64,
        ),
        (
            "float",
            "1.7976931348623157e308 5e-324",
            "5e-324",
            "1.7976931348623157e+308",
            8.988465674311579e307_f64,
            8.988465674311579e307_f64,
        ),
        (
            "float",
            "2.2227587494850775e-162 -2.2227587494850775e-162 0 0",
            "-2.2227587494850775e-162",
            "2.2227587494850775e-162",
            0_f64,
            1.5717277847026288e-162_f64,
        ),
        ("float", "0 2e-200", "0", "2e-200", 1e-200_f64, 1e-200_f64),
        ("float", "-0 0", "0", "0", 0_f64, 0_f64),
        (
            "float",
            "9007199254740992 1 1e-100 0",
            "0",
            "9.007199254740992e+15",
            2251799813685248.5_f64,
            3900231685776981_f64,
        ),
        (
            "float",
            "1.1975041857208325e308 -1.1975041857208325e308 1.5966722476277766e308 -1.5966722476277766e308 5e-324 -5e-324 0 0",
            "-1.5966722476277766e+308",
            "1.5966722476277766e+308",
            0_f64,
            9.979201547673605e307_f64,
        ),
        (
            "integer",
            "6144000000000003072 -6144000000000003072 8192000000000004096 -8192000000000004096 1 0 0 0",
            "-8192000000000004096",
            "8192000000000004096",
            0.125_f64,
            5120000000000003072_f64,
        ),
        (
            "float",
            "9007199254740992 1 -9007199254740992",
            "-9.007199254740992e+15",
            "9.007199254740992e+15",
            0.3333333333333333_f64,
            7354347395230782_f64,
        ),
        (
            "integer",
            "9007199254740992 9007199254740993",
            "9007199254740992",
            "9007199254740993",
            9007199254740992_f64,
            0.5_f64,
        ),
        (
            "integer",
            "9223372036854775807 -9223372036854775808",
            "-9223372036854775808",
            "9223372036854775807",
            -0.5_f64,
            9223372036854775808_f64,
        ),
        (
            "integer",
            "9007199254740992 1 -9007199254740992",
            "-9007199254740992",
            "9007199254740992",
            0.3333333333333333_f64,
            7354347395230782_f64,
        ),
    ] {
        let mut fields = values.split_whitespace().collect::<Vec<_>>();
        for _ in 0..2 {
            let mut col = Column::default();
            for s in &fields {
                col.observe(kind, s).unwrap();
            }
            let out = col.output();
            assert_eq!(out["Avg"].as_f64(), Some(avg), "{values}");
            assert_eq!(out["Stddev"].as_f64(), Some(stddev), "{values}");
            assert_eq!(out["Min"], min);
            assert_eq!(out["Max"], max);
            fields.reverse();
        }
    }
}
