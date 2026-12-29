//! Go-compatible identifiers using only the simulator's own entropy source.
use crate::Host;
use std::fmt::Write;

/// Lowercase hex, two characters per byte including leading zeros.
pub fn random_hex<const N: usize>(host: &dyn Host) -> Result<String, String> {
    let mut bytes = [0; N];
    host.random(&mut bytes)?;
    let mut text = String::with_capacity(N * 2);
    for byte in bytes {
        write!(text, "{byte:02x}").unwrap();
    }
    Ok(text)
}

/// Same byte-to-character mapping as crypto/rand.Text in Go 1.26.
pub fn random_text(host: &dyn Host) -> Result<String, String> {
    const ALPHABET: &[u8] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
    let mut bytes = [0; 26];
    host.random(&mut bytes)?;
    Ok(bytes
        .into_iter()
        .map(|b| char::from(ALPHABET[usize::from(b & 31)]))
        .collect())
}
