//! The query statements and substitution templates of AWS IoT rules, a part of
//! https://docs.aws.amazon.com/iot/latest/developerguide/iot-sql-reference.html.
//! What the simulator cannot do is refused when a rule is stored.
mod eval;
mod functions;
mod json;
mod number;
mod parse;
#[cfg(test)]
mod tests;

pub(super) use eval::{Eval, Source};
pub(super) use json::{Id, Json, Node, Value};
use parse::Parser;
pub(super) use parse::Statement;

pub(super) const V2015: &str = "2015-10-08";
pub(super) const V2016: &str = "2016-03-23";

// Choices of the simulator.
/// The bytes of one statement or template.
const SOURCE: usize = 8 << 10;
/// The bytes that a rule may read, compare and make for one message.
const WORK: usize = 1 << 20;
/// The bytes of an action parameter with its templates replaced.
const PARAMETER: usize = 2 << 10;

/// Replace every `${expression}` of a text. Without a message only the
/// expressions are checked.
pub(super) fn template(
    mut text: &str,
    version: &str,
    mut eval: Option<&mut Eval<'_>>,
) -> Result<String, String> {
    if text.len() > SOURCE {
        return Err(format!(
            "The simulator supports action parameters of at most {SOURCE} bytes."
        ));
    }
    let mut out = String::new();
    loop {
        let (before, rest) = match text.split_once("${") {
            Some((before, rest)) => (before, Some(rest)),
            None => (text, None),
        };
        out.push_str(before);
        eval::bounded(&out)?;
        let Some(rest) = rest else {
            return Ok(out);
        };
        let (expression, after) = Parser::new(rest, version == V2016).template()?;
        if let Some(eval) = eval.as_deref_mut() {
            let value = expression.of(eval);
            eval.charge(value);
            let part = eval.text(value);
            eval.within()?;
            out.push_str(&part.unwrap_or_default());
        }
        text = after;
    }
}
