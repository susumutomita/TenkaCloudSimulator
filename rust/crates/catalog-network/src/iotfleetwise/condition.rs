//! The condition of a campaign, compiled to a list of steps on a stack. It is
//! a subset of the condition language: signals of the catalog, decimal
//! numbers, true, false, parentheses and the usual operators.
use std::collections::{BTreeMap, BTreeSet};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Kind {
    Number,
    Boolean,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Sign {
    Or,
    And,
    Equal,
    Different,
    Less,
    AtMost,
    Greater,
    AtLeast,
    Plus,
    Minus,
    Times,
    Over,
    Not,
    Negative,
}
impl Sign {
    fn strength(self) -> u8 {
        match self {
            Self::Or => 1,
            Self::And => 2,
            Self::Equal
            | Self::Different
            | Self::Less
            | Self::AtMost
            | Self::Greater
            | Self::AtLeast => 3,
            Self::Plus | Self::Minus => 4,
            Self::Times | Self::Over => 5,
            Self::Not | Self::Negative => 6,
        }
    }
}

#[derive(Debug)]
enum Step {
    Value(f64),
    Signal(String),
    Apply(Sign),
}

enum Token {
    Value(f64, Kind),
    Signal(String),
    Sign(Sign),
    Open,
    Close,
}

#[derive(Debug)]
pub(super) struct Condition(Vec<Step>);

/// True and false are 1 and 0.
pub(super) fn truth(value: bool) -> f64 {
    f64::from(u8::from(value))
}

const REFERENCE: &str = "$variable.`";

fn decimal(word: &str) -> Option<f64> {
    let (whole, fraction) = word.split_once('.').unwrap_or((word, "0"));
    let digits = |text: &str| !text.is_empty() && text.bytes().all(|b| b.is_ascii_digit());
    if !digits(whole) || !digits(fraction) || (whole.len() > 1 && whole.starts_with('0')) {
        return None;
    }
    word.parse().ok().filter(|value: &f64| value.is_finite())
}

// The longest sign wins, so `--` and `<-` are signs that do not exist here.
fn sign(text: &str) -> Option<(Sign, usize)> {
    const SIGNS: [(&str, Option<Sign>); 24] = [
        ("&&", Some(Sign::And)),
        ("||", Some(Sign::Or)),
        ("==", Some(Sign::Equal)),
        ("!=", Some(Sign::Different)),
        ("<=", Some(Sign::AtMost)),
        (">=", Some(Sign::AtLeast)),
        ("<<", None),
        (">>", None),
        ("<-", None),
        ("++", None),
        ("--", None),
        ("+=", None),
        ("-=", None),
        ("*=", None),
        ("/=", None),
        ("<", Some(Sign::Less)),
        (">", Some(Sign::Greater)),
        ("+", Some(Sign::Plus)),
        ("-", Some(Sign::Minus)),
        ("*", Some(Sign::Times)),
        ("/", Some(Sign::Over)),
        ("!", Some(Sign::Not)),
        ("&", None),
        ("|", None),
    ];
    let (mark, sign) = SIGNS.iter().find(|(mark, _)| text.starts_with(mark))?;
    Some(((*sign)?, mark.len()))
}

fn token(text: &str) -> Option<(Token, usize)> {
    let first = text.chars().next()?;
    match first {
        '(' => return Some((Token::Open, 1)),
        ')' => return Some((Token::Close, 1)),
        '`' => {
            let end = text[1..].find('`')? + 1;
            return Some((Token::Signal(text[1..end].into()), end + 1));
        }
        _ => {}
    }
    let part = |c: char| c.is_alphanumeric() || matches!(c, '_' | '.');
    if !part(first) {
        return sign(text).map(|(sign, size)| (Token::Sign(sign), size));
    }
    let end = text.find(|c| !part(c)).unwrap_or(text.len());
    let token = match &text[..end] {
        "true" => Token::Value(1., Kind::Boolean),
        "false" => Token::Value(0., Kind::Boolean),
        word => Token::Value(decimal(word)?, Kind::Number),
    };
    Some((token, end))
}

/// The steps with the type of each value still on the stack.
#[derive(Default)]
struct Compiler {
    steps: Vec<Step>,
    kinds: Vec<Kind>,
    waiting: Vec<Option<Sign>>,
}
impl Compiler {
    fn apply(&mut self, sign: Sign) -> Option<()> {
        use Kind::{Boolean, Number};
        let right = self.kinds.pop()?;
        let result = match (sign, right) {
            (Sign::Not, Boolean) => Boolean,
            (Sign::Negative, Number) => Number,
            (Sign::Not | Sign::Negative, _) => return None,
            _ => match (sign, self.kinds.pop()?, right) {
                (Sign::Equal | Sign::Different, left, right) if left == right => Boolean,
                (Sign::And | Sign::Or, Boolean, Boolean) => Boolean,
                (Sign::Plus | Sign::Minus | Sign::Times | Sign::Over, Number, Number) => Number,
                (Sign::Less | Sign::AtMost | Sign::Greater | Sign::AtLeast, Number, Number) => {
                    Boolean
                }
                _ => return None,
            },
        };
        self.kinds.push(result);
        self.steps.push(Step::Apply(sign));
        Some(())
    }

    /// Apply what binds at least as strongly as the next operator.
    fn settle(&mut self, strength: u8) -> Option<()> {
        while let Some(Some(sign)) = self.waiting.last().copied() {
            if sign.strength() < strength {
                break;
            }
            self.waiting.pop();
            self.apply(sign)?;
        }
        Some(())
    }
}

impl Condition {
    /// None when the text, or the type of an operand, is outside the subset.
    pub(super) fn compile(text: &str, kind: impl Fn(&str) -> Option<Kind>) -> Option<Self> {
        let source = text.replace(REFERENCE, "`");
        if text.matches('`').count() != 2 * text.matches(REFERENCE).count()
            || source.contains("//")
            || source.contains("/*")
        {
            return None;
        }
        let mut compiler = Compiler::default();
        let mut rest = source.trim_start_matches(' ');
        let mut operand = true;
        while !rest.is_empty() {
            let (token, size) = token(rest)?;
            rest = rest[size..].trim_start_matches(' ');
            match (token, operand) {
                (Token::Value(value, kind), true) => {
                    compiler.kinds.push(kind);
                    compiler.steps.push(Step::Value(value));
                    operand = false;
                }
                (Token::Signal(signal), true) => {
                    compiler.kinds.push(kind(&signal)?);
                    compiler.steps.push(Step::Signal(signal));
                    operand = false;
                }
                (Token::Sign(Sign::Not), true) => compiler.waiting.push(Some(Sign::Not)),
                (Token::Sign(Sign::Minus), true) => compiler.waiting.push(Some(Sign::Negative)),
                (Token::Open, true) => compiler.waiting.push(None),
                (Token::Sign(sign), false) if sign != Sign::Not => {
                    compiler.settle(sign.strength())?;
                    compiler.waiting.push(Some(sign));
                    operand = true;
                }
                (Token::Close, false) => {
                    compiler.settle(0)?;
                    compiler.waiting.pop()?;
                }
                _ => return None,
            }
        }
        compiler.settle(0)?;
        let complete = !operand && compiler.waiting.is_empty();
        (complete && compiler.kinds == [Kind::Boolean]).then_some(Self(compiler.steps))
    }

    fn signals(&self) -> BTreeSet<&str> {
        let steps = self.0.iter();
        steps
            .filter_map(|step| match step {
                Step::Signal(name) => Some(name.as_str()),
                _ => None,
            })
            .collect()
    }

    /// Whether the condition is met. It is not before every signal that it
    /// names has a value.
    pub(super) fn met(&self, latest: &BTreeMap<&str, f64>) -> bool {
        if self.signals().iter().any(|name| !latest.contains_key(name)) {
            return false;
        }
        let mut stack = Vec::new();
        for step in &self.0 {
            let value = match step {
                Step::Value(value) => *value,
                Step::Signal(name) => latest.get(name.as_str()).copied().unwrap_or_default(),
                Step::Apply(sign) => {
                    let b: f64 = stack.pop().unwrap_or_default();
                    match sign {
                        Sign::Not => 1. - b,
                        Sign::Negative => -b,
                        _ => binary(*sign, stack.pop().unwrap_or_default(), b),
                    }
                }
            };
            stack.push(value);
        }
        stack.pop() == Some(1.)
    }
}

#[allow(
    clippy::float_cmp,
    reason = "the language compares the values themselves"
)]
fn binary(sign: Sign, a: f64, b: f64) -> f64 {
    match sign {
        Sign::Plus => a + b,
        Sign::Minus => a - b,
        Sign::Times | Sign::And => a * b,
        Sign::Over => a / b,
        Sign::Less => truth(a < b),
        Sign::AtMost => truth(a <= b),
        Sign::Greater => truth(a > b),
        Sign::AtLeast => truth(a >= b),
        Sign::Equal => truth(a == b),
        Sign::Different => truth(a != b),
        Sign::Or | Sign::Not | Sign::Negative => a.max(b),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn run(text: &str) -> Option<bool> {
        let text = text.replace('{', REFERENCE).replace('}', "`");
        let kind = |name: &str| match name {
            "Speed" => Some(Kind::Number),
            "Door" => Some(Kind::Boolean),
            _ => None,
        };
        let condition = Condition::compile(&text, kind)?;
        Some(condition.met(&BTreeMap::from([("Speed", 50.), ("Door", 0.)])))
    }

    #[test]
    fn strength_order_and_types_of_operators() {
        for (text, met) in [
            ("{Speed} > 49.5 && !{Door}", true),
            ("1 + 2 * 3 == 7", true),
            ("(1 + 2) * 3 == 9", true),
            ("10 - 2 - 3 == 5", true),
            ("-{Speed} < -49", true),
            ("1 - -1 == 2", true),
            ("!!true", true),
            ("1 < 2 == true", true),
            ("true || false && false", true),
            ("!{Door} == false", false),
            ("1 / 0 > 1000000", true),
            ("0 / 0 == 0 / 0", false),
        ] {
            assert_eq!(run(text), Some(met), "{text}");
        }
    }

    #[test]
    fn outside_the_subset() {
        for text in [
            "",
            "{Speed}",
            "1--1 == 2",
            "1<-1",
            "01 == 1",
            "1. == 1",
            ".5 < 1",
            "1e3 > 1",
            "1_0 > 1",
            "0x1 == 1",
            "+1 == 1",
            "true false",
            "(true",
            "true)",
            "()",
            "true // x",
            "true /* x */",
            "{Speed} && true",
            "{Gone} == 1",
            "{Door} + 1 == 1",
            "1 % 2 == 1",
            "true & true",
            "`Speed` == 1",
            "True",
            "f(1) == 1",
            "1 == 1;",
        ] {
            assert_eq!(run(text), None, "{text}");
        }
        let deep = format!("{}true{}", "(".repeat(1000), ")".repeat(1000));
        assert_eq!(run(&deep), Some(true));
    }
}
