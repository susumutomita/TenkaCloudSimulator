//! RFC 4648 standard alphabet for Fn::Base64 and WAF SearchString.
//! Require canonical padding and zero pad bits. WAF ignores CR and LF.
use alloc::string::String;
#[cfg(test)]
use alloc::vec::Vec;
const ALPHABET: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

pub(crate) fn encode(input: &[u8]) -> String {
    let mut out = String::with_capacity(input.len().div_ceil(3) * 4);
    for chunk in input.chunks(3) {
        let bits = u32::from_be_bytes([
            0,
            chunk[0],
            chunk.get(1).copied().unwrap_or_default(),
            chunk.get(2).copied().unwrap_or_default(),
        ]);
        for i in 0..4 {
            out.push(if i > chunk.len() {
                '='
            } else {
                ALPHABET[((bits >> (18 - 6 * i)) & 63) as usize] as char
            });
        }
    }
    out
}

#[cfg(test)]
pub(crate) fn decode(text: &str) -> Option<Vec<u8>> {
    let mut out = Vec::new();
    let mut buffer = 0u16;
    let mut bits = 0;
    let mut padding = 0;
    for c in text.bytes() {
        let value = match c {
            b'\r' | b'\n' => continue,
            b'=' if padding < 2 => {
                padding += 1;
                continue;
            }
            _ if padding != 0 => return None,
            b'A'..=b'Z' => c - b'A',
            b'a'..=b'z' => c - b'a' + 26,
            b'0'..=b'9' => c - b'0' + 52,
            b'+' => 62,
            b'/' => 63,
            _ => return None,
        };
        buffer = (buffer << 6) | u16::from(value);
        bits += 6;
        if bits >= 8 {
            bits -= 8;
            out.push((buffer >> bits) as u8);
            buffer &= (1 << bits) - 1;
        }
    }
    (bits == 2 * padding && buffer == 0).then_some(out)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn standard_vectors_and_padding() {
        for (plain, encoded) in [
            ("", ""),
            ("f", "Zg=="),
            ("fo", "Zm8="),
            ("foo", "Zm9v"),
            ("foob", "Zm9vYg=="),
            ("fooba", "Zm9vYmE="),
            ("foobar", "Zm9vYmFy"),
        ] {
            assert_eq!(encode(plain.as_bytes()), encoded);
            assert_eq!(decode(encoded).unwrap(), plain.as_bytes());
        }
        assert_eq!(encode(&[251, 255, 255]), "+///");
        assert_eq!(decode("Z\rg=\n=").unwrap(), b"f");
        for invalid in [
            "A", "AA", "AAA", "AA=", "AA===", "=AAA", "A=AA", "AAAA=", "AA=A", "Zh==", "Zm9=",
            "Z g==", "_w==", "-w==",
        ] {
            assert_eq!(decode(invalid), None, "{invalid}");
        }
        let bytes: Vec<u8> = (0..=255).collect();
        for n in 0..=bytes.len() {
            assert_eq!(decode(&encode(&bytes[..n])).unwrap(), bytes[..n]);
        }
    }
}
