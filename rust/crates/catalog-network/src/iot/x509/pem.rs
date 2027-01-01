//! The text form of certificates and keys.
use base64::{
    Engine,
    engine::{DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig, general_purpose::STANDARD},
};

const BEGIN: &str = "-----BEGIN ";
const END: &str = "\n-----END ";
const DASHES: &str = "-----";

pub fn encode(label: &str, der: &[u8]) -> String {
    let body = STANDARD.encode(der);
    let mut out = format!("{BEGIN}{label}{DASHES}\n");
    for line in body.as_bytes().chunks(64) {
        out.extend(line.iter().map(|b| char::from(*b)));
        out.push('\n');
    }
    out + &format!("-----END {label}{DASHES}\n")
}

pub struct Block<'a> {
    pub label: &'a str,
    pub headers: bool,
    pub bytes: Vec<u8>,
    pub rest: &'a str,
}

/// A line without its end, and what follows it.
fn line(text: &str) -> (&str, &str) {
    let (line, rest) = text.split_once('\n').unwrap_or((text, ""));
    let line = if rest.is_empty() && !text.ends_with('\n') {
        line
    } else {
        line.strip_suffix('\r').unwrap_or(line)
    };
    (line.trim_end_matches([' ', '\t']), rest)
}

fn body(text: &str) -> Option<Vec<u8>> {
    let text = text
        .bytes()
        .filter(|b| !b.is_ascii_whitespace())
        .collect::<Vec<_>>();
    let config = GeneralPurposeConfig::new()
        .with_decode_allow_trailing_bits(true)
        .with_decode_padding_mode(DecodePaddingMode::RequireCanonical);
    GeneralPurpose::new(&base64::alphabet::STANDARD, config)
        .decode(text)
        .ok()
}

/// The first whole block. One that is broken is passed over, as the reference
/// does.
pub fn decode(text: &str) -> Option<Block<'_>> {
    let mut from = 0;
    loop {
        let text = text.get(from..)?;
        let end = text.find(END)?;
        from += end + END.len();
        let Some(begin) = text[..end].rfind(BEGIN) else {
            continue;
        };
        if begin > 0 && !text[..begin].ends_with('\n') {
            continue;
        }
        if let Some(block) = block(&text[begin + BEGIN.len()..]) {
            return Some(block);
        }
    }
}

/// The block whose text starts after the word BEGIN.
fn block(text: &str) -> Option<Block<'_>> {
    let (label, mut rest) = line(text);
    let label = label.strip_suffix(DASHES)?;
    let mut headers = false;
    while let (header, next) = line(rest)
        && header.contains(':')
    {
        headers = true;
        rest = next;
    }
    // An empty block has the line break before its end in the line above.
    let (data, tail) = match rest.strip_prefix(&END[1..]) {
        Some(tail) if !headers => ("", tail),
        _ => rest.split_once(END)?,
    };
    let after = tail.strip_prefix(label)?.strip_prefix(DASHES)?;
    let (remainder, rest) = line(after);
    if !remainder.is_empty() {
        return None;
    }
    Some(Block {
        label,
        headers,
        bytes: body(data)?,
        rest,
    })
}
