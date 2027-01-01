//! PEM as Go reads it: text around a block is skipped, and a block that is not
//! well formed is none.
use base64::{Engine, engine::general_purpose::STANDARD};

pub struct Block {
    pub kind: String,
    pub bytes: Vec<u8>,
}

const BEGIN: &str = "-----BEGIN ";
const END: &str = "\n-----END ";
const DASHES: &str = "-----";

pub fn encode(kind: &str, bytes: &[u8]) -> String {
    let text = STANDARD.encode(bytes);
    let mut made = format!("{BEGIN}{kind}{DASHES}\n");
    for line in text.as_bytes().chunks(64) {
        made.extend(line.iter().map(|b| char::from(*b)));
        made.push('\n');
    }
    made + &END[1..] + kind + DASHES + "\n"
}

/// The first line without the spaces at its end, and what is behind it.
fn line(text: &str) -> (&str, &str) {
    let (line, rest) = text.split_once('\n').unwrap_or((text, ""));
    let line = line.strip_suffix('\r').filter(|_| line.len() < text.len());
    let line = line.unwrap_or_else(|| text.split('\n').next().unwrap_or(""));
    (line.trim_end_matches([' ', '\t']), rest)
}

/// The first block, and the text behind it.
pub fn decode(text: &str) -> Option<(Block, &str)> {
    let mut rest = text;
    loop {
        let end = rest.find(END)?;
        let next = &rest[end + END.len()..];
        if let Some(found) = block(&rest[..end], next) {
            return Some(found);
        }
        rest = next;
    }
}

fn block<'a>(before: &str, after: &'a str) -> Option<(Block, &'a str)> {
    let start = before.rfind(BEGIN)?;
    if start > 0 && !before[..start].ends_with('\n') {
        return None;
    }
    let (first, mut body) = line(&before[start + BEGIN.len()..]);
    let kind = first.strip_suffix(DASHES)?;
    while let (header, rest) = line(body)
        && header.contains(':')
    {
        body = rest;
    }
    let tail = after.strip_prefix(kind)?.strip_prefix(DASHES)?;
    let (behind, rest) = line(tail);
    if !behind.is_empty() {
        return None;
    }
    let digits: String = body.chars().filter(|c| !c.is_ascii_whitespace()).collect();
    let bytes = STANDARD.decode(digits).ok()?;
    let kind = kind.to_owned();
    Some((Block { kind, bytes }, rest))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn blocks_are_found_between_other_text() {
        let data: Vec<u8> = (0..100).collect();
        let text = encode("A B", &data);
        assert_eq!(text.lines().nth(1).map(str::len), Some(64));
        for (text, rest) in [
            (text.clone(), ""),
            (format!("before\n{text}after"), "after"),
            (text.replace('\n', " \r\n"), ""),
            (
                text.replace("A B-----\n", "A B-----\nKey: value\n\n")
                    .replacen("END A B-----\nKey: value\n\n", "END A B-----\n", 1),
                "",
            ),
            (format!("-----BEGIN C-----\n!\n-----END C-----\n{text}"), ""),
        ] {
            let (block, behind) = decode(&text).expect("a block");
            assert_eq!(
                (&*block.kind, block.bytes, behind),
                ("A B", data.clone(), rest),
                "{text}"
            );
        }
        for wrong in [
            "",
            "-----BEGIN A-----\nAA==\n",
            "x-----BEGIN A-----\nAA==\n-----END A-----",
            "-----BEGIN A-----\nAA==\n-----END B-----\n",
        ] {
            assert!(decode(wrong).is_none(), "{wrong}");
        }
        assert!(
            decode("-----BEGIN A-----\n-----END A-----").is_some_and(|(b, _)| b.bytes.is_empty())
        );
    }
}
