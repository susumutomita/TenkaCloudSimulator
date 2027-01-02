//! AWS SDK checksum trailer inside the HTTP entity. HTTP transfer framing
//! has already been consumed by the server.
use super::Error;
use alloc::vec::Vec;

fn line<'a>(bytes: &mut &'a [u8]) -> Result<&'a [u8], Error> {
    let end = bytes
        .windows(2)
        .position(|w| w == b"\r\n")
        .ok_or(Error::Chunks)?;
    let (head, rest) = bytes.split_at(end);
    *bytes = &rest[2..];
    Ok(head)
}

pub fn decode<'a>(
    mut framed: &'a [u8],
    length: usize,
    name: &str,
) -> Result<(Vec<u8>, &'a [u8]), Error> {
    if length > framed.len() || !name.starts_with("x-amz-checksum-") {
        return Err(Error::Chunks);
    }
    let mut content = Vec::with_capacity(length);
    loop {
        let text = line(&mut framed)?;
        if !text.iter().all(u8::is_ascii_hexdigit) {
            return Err(Error::Chunks);
        }
        let n = usize::from_str_radix(core::str::from_utf8(text).map_err(|_| Error::Chunks)?, 16)
            .map_err(|_| Error::Chunks)?;
        if n == 0 {
            break;
        }
        if n > length - content.len() || n > framed.len() || !framed[n..].starts_with(b"\r\n") {
            return Err(Error::Chunks);
        }
        content.extend_from_slice(&framed[..n]);
        framed = &framed[n + 2..];
    }
    let trailer = line(&mut framed)?;
    let sep = trailer
        .iter()
        .position(|&b| b == b':')
        .ok_or(Error::Chunks)?;
    if !trailer[..sep].eq_ignore_ascii_case(name.as_bytes())
        || length != content.len()
        || !matches!(framed, b"" | b"\r\n")
    {
        return Err(Error::Chunks);
    }
    Ok((content, trailer[sep + 1..].trim_ascii()))
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn exact_decoded_length_and_checksum_trailer() {
        let bytes = b"1\r\na\r\n2\r\nbc\r\n0\r\nX-Amz-Checksum-Crc32: NSRBwg==\r\n\r\n";
        let name = "x-amz-checksum-crc32";
        let (body, sum) = decode(bytes, 3, name).unwrap();
        assert_eq!(body, b"abc");
        assert_eq!(sum, b"NSRBwg==");
        for size in [0, 2, 4, usize::MAX] {
            assert!(decode(bytes, size, name).is_err())
        }
        assert!(decode(bytes, 3, "x-amz-checksum-sha1").is_err());
        for i in 0..bytes.len() - 2 {
            assert!(decode(&bytes[..i], 3, name).is_err())
        }
    }
}
