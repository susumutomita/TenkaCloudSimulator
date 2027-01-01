//! The document of a configuration revision: ActiveMQ XML, or Cuttlefish
//! lines for RabbitMQ. Only the syntax is checked.
use super::{
    invalid,
    rules::word,
    xml::{Scanner, Token},
};
use base64::{Engine as _, engine::general_purpose::STANDARD};
use tenka_sim_aws_catalog::value::Failure;

/// The simulator's choice.
const BYTES: usize = 32 << 10;
const SCHEMA: &str = "http://activemq.apache.org/schema/core";

pub(super) fn check(engine: &str, data: &str) -> Result<(), Failure> {
    let data = data.replace(['\r', '\n'], "");
    let data = STANDARD
        .decode(data)
        .map_err(|_| invalid("Data must be base64 encoded."))?;
    if data.is_empty() || data.len() > BYTES {
        return Err(invalid(format!(
            "The decoded Data must be 1 to {BYTES} bytes."
        )));
    }
    let text = std::str::from_utf8(&data)
        .ok()
        .filter(|text| !text.contains('\0'))
        .ok_or_else(|| invalid("Data must be UTF-8 text without NUL characters."))?;
    let text = text.strip_prefix('\u{feff}').unwrap_or(text);
    if engine == "RABBITMQ" {
        settings(text)
    } else {
        document(text)
    }
}

fn settings(text: &str) -> Result<(), Failure> {
    for (at, line) in text.split('\n').enumerate() {
        let line = line.trim();
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        let key = line.split_once('=').map_or("", |(key, _)| key.trim());
        if !word(key, 1..=usize::MAX, b"_.-") {
            return Err(invalid(format!(
                "Cuttlefish line {} is not a key = value setting.",
                at + 1
            )));
        }
    }
    Ok(())
}

fn document(text: &str) -> Result<(), Failure> {
    let mut scanner = Scanner::new(text);
    let mut complete = false;
    loop {
        let outside = scanner.depth() == 0;
        let token = scanner
            .token()
            .map_err(|_| invalid("Data is not well-formed XML."))?;
        match token {
            None => break,
            Some(Token::Root { space, local }) => {
                if complete || local != "broker" || space != SCHEMA {
                    return Err(invalid(format!(
                        "The ActiveMQ document must have one <broker> root in the {SCHEMA} namespace."
                    )));
                }
                complete = true;
            }
            Some(Token::Text(text)) if outside && !text.trim().is_empty() => {
                return Err(invalid("Text outside the <broker> root is not accepted."));
            }
            Some(Token::Directive) => {
                return Err(invalid("XML directives such as DOCTYPE are not accepted."));
            }
            Some(_) => {}
        }
    }
    if !complete {
        return Err(invalid("The ActiveMQ document has no <broker> root."));
    }
    Ok(())
}
