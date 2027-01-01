//! S3 interprets raw header bytes as Latin-1 before RFC 2047 decoding.
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, PAD, STANDARD},
};

fn quoted(text: &[u8]) -> Option<Vec<u8>> {
    let mut result = Vec::with_capacity(text.len());
    let mut bytes = text.iter().copied();
    while let Some(byte) = bytes.next() {
        result.push(match byte {
            b'_' => b' ',
            b'=' => {
                let high = char::from(bytes.next()?).to_digit(16)?;
                let low = char::from(bytes.next()?).to_digit(16)?;
                ((high << 4) | low) as u8
            }
            b' '..=b'~' | b'\t' | b'\r' | b'\n' => byte,
            _ => return None,
        });
    }
    Some(result)
}

fn word(encoding: u8, text: &str) -> Option<Vec<u8>> {
    const B64: GeneralPurpose = GeneralPurpose::new(
        &alphabet::STANDARD,
        PAD.with_decode_allow_trailing_bits(true),
    );
    match encoding {
        b'B' | b'b' => B64.decode(text).ok(),
        b'Q' | b'q' => quoted(text.as_bytes()),
        _ => None,
    }
}

fn words(mut text: &str) -> Option<String> {
    let mut output = Vec::with_capacity(text.len());
    let mut adjacent = false;
    while let Some((before, rest)) = text.split_once("=?") {
        let Some((charset, rest)) = rest.split_once('?') else {
            break;
        };
        let Some((encoding, rest)) = rest.split_once('?') else {
            break;
        };
        if encoding.len() != 1 {
            break;
        }
        let Some((encoded, tail)) = rest.split_once("?=") else {
            break;
        };
        let Some(bytes) = word(encoding.as_bytes()[0], encoded) else {
            // Malformed encoded words stay literal; the next one can still decode.
            output.extend_from_slice(&text.as_bytes()[..text.len() - tail.len()]);
            text = tail;
            adjacent = false;
            continue;
        };
        if !adjacent
            || !before
                .bytes()
                .all(|b| matches!(b, b' ' | b'\t' | b'\n' | b'\r'))
        {
            output.extend_from_slice(before.as_bytes());
        }
        if charset.eq_ignore_ascii_case("utf-8") {
            output.extend_from_slice(&bytes);
        } else if charset.eq_ignore_ascii_case("iso-8859-1") {
            output.extend(
                bytes
                    .into_iter()
                    .map(char::from)
                    .collect::<String>()
                    .bytes(),
            );
        } else if charset.eq_ignore_ascii_case("us-ascii") {
            for byte in bytes {
                if byte.is_ascii() {
                    output.push(byte);
                } else {
                    output.extend_from_slice("\u{fffd}".as_bytes());
                }
            }
        } else {
            // A charset error invalidates the whole conversion, not just one word.
            return None;
        }
        text = tail;
        adjacent = true;
    }
    output.extend_from_slice(text.as_bytes());
    String::from_utf8(output).ok()
}

pub(super) fn decode(raw: Vec<u8>) -> String {
    let text: String = raw.into_iter().map(char::from).collect();
    if text.contains("=?") {
        return words(&text).unwrap_or(text);
    }
    text
}

pub(super) fn encode(mut text: &str) -> String {
    if text.is_ascii() {
        return text.into();
    }
    let mut output = String::new();
    while !text.is_empty() {
        if !output.is_empty() {
            output.push(' ');
        }
        // 75 bytes including delimiters allow 60 base64 digits, or 45 source bytes.
        let end = text.floor_char_boundary(45);
        output.push_str("=?UTF-8?B?");
        output.push_str(&STANDARD.encode(&text.as_bytes()[..end]));
        output.push_str("?=");
        text = &text[end..];
    }
    output
}
