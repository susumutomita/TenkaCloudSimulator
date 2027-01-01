//! The numbers of AWS IoT SQL: an Int of up to 34 digits, or a Decimal, for
//! which the simulator has double precision and not the documented 34 digits.
use super::json::Node;
use std::sync::LazyLock;
use tenka_sim_aws_catalog::{raw::Raw, value::Canonical};

/// Choice of the simulator: the digits of a number that is computed with.
pub const LENGTH: usize = 1 << 10;
/// The documented digits of an Int.
const DIGITS: usize = 34;

#[derive(Clone, Copy, Debug)]
pub struct Number {
    pub whole: Option<i128>,
    pub decimal: f64,
}

pub fn number(node: Option<&Node>, v2016: bool) -> Option<Number> {
    // Documented.
    static DECIMAL: LazyLock<regex::Regex> = LazyLock::new(|| {
        regex::Regex::new(r"^-?[0-9]+(\.[0-9]+)?([eE]-?[0-9]+)?$").expect("constant pattern")
    });
    match node? {
        Node::Number(text) => written(text, v2016),
        Node::Text(text) if DECIMAL.is_match(text) => written(text, v2016),
        _ => None,
    }
}

fn written(text: &str, v2016: bool) -> Option<Number> {
    if text.len() > LENGTH {
        return None;
    }
    let decimal = text.parse::<f64>().ok().filter(|n| n.is_finite())?;
    let whole = if text.len() <= DIGITS + 1 && !text.contains(['.', 'e', 'E']) {
        text.parse().ok()
    } else if v2016 && decimal.fract() == 0. && decimal.abs() < (1_i64 << 53) as f64 {
        Some(decimal as i128) // 10.0 is an Int in this version (documented)
    } else {
        None
    };
    Some(Number { whole, decimal })
}

/// Numbers that are too large or too long to compute with are equal when they
/// are written the same.
pub fn same(a: &str, b: &str, v2016: bool) -> bool {
    match (written(a, v2016), written(b, v2016)) {
        (Some(a), Some(b)) => match (a.whole, b.whole) {
            (Some(a), Some(b)) => a == b,
            _ => a.decimal == b.decimal,
        },
        _ => a == b,
    }
}

/// None, as Undefined, for more digits than an Int has.
pub fn int(n: i128) -> Option<Node> {
    let text = n.to_string();
    (text.trim_start_matches('-').len() <= DIGITS).then_some(Node::Number(text))
}

/// None, as Undefined, when it is not a finite number.
pub fn decimal(n: f64) -> Option<Node> {
    match Canonical::Float(n).stored() {
        Ok(Raw::Number(text)) => Some(Node::Number(text)),
        _ => None,
    }
}

/// The Int that a Decimal was rounded to.
pub fn rounded(n: f64) -> Option<Node> {
    (n.abs() < 1e35).then(|| int(n as i128)).flatten()
}
