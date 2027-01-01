//! Random values and their digests. Nothing keeps a login code or the value of
//! a cookie in the clear.
use crate::Host;
use base64::{
    Engine as _,
    alphabet::{STANDARD as ALPHABET, URL_SAFE},
    engine::{
        DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig,
        general_purpose::{STANDARD, URL_SAFE_NO_PAD},
    },
};
use openssl::{memcmp, sha};
use std::fmt::Write as _;

pub type Digest = [u8; 32];

pub fn random<const N: usize>(host: &Host) -> Result<[u8; N], String> {
    let mut bytes = [0; N];
    host.random(&mut bytes)?;
    Ok(bytes)
}

/// 256 random bits in 43 characters that need no escape in an address, a
/// cookie or a page.
pub fn opaque(host: &Host) -> Result<String, String> {
    Ok(base64_url(&random::<32>(host)?))
}

pub fn is_opaque(text: &[u8]) -> bool {
    const STRICT: GeneralPurpose = GeneralPurpose::new(&URL_SAFE, strict());
    text.len() == 43 && STRICT.decode(text).is_ok()
}

const fn strict() -> GeneralPurposeConfig {
    GeneralPurposeConfig::new()
        .with_encode_padding(false)
        .with_decode_padding_mode(DecodePaddingMode::RequireNone)
}

/// A random version 4 UUID.
pub fn uuid(host: &Host) -> Result<String, String> {
    let mut id = random::<16>(host)?;
    id[6] = id[6] & 0x0f | 0x40;
    id[8] = id[8] & 0x3f | 0x80;
    let mut text = hex(&id);
    for at in [20, 16, 12, 8] {
        text.insert(at, '-');
    }
    Ok(text)
}

pub fn hex(bytes: &[u8]) -> String {
    bytes.iter().fold(String::new(), |mut text, byte| {
        let _ = write!(text, "{byte:02x}");
        text
    })
}

pub fn digest(text: impl AsRef<[u8]>) -> Digest {
    sha::sha256(text.as_ref())
}

/// Compares without telling by its time where the difference is.
pub fn same(one: &[u8], other: &[u8]) -> bool {
    one.len() == other.len() && memcmp::eq(one, other)
}

pub fn base64(bytes: &[u8]) -> String {
    STANDARD.encode(bytes)
}

pub fn base64_url(bytes: &[u8]) -> String {
    URL_SAFE_NO_PAD.encode(bytes)
}

/// A name without the case of its letters. The long s and the sign of kelvin
/// are letters of ASCII in another case, too.
pub fn folded(name: &str) -> String {
    name.replace('\u{17f}', "S")
        .replace('\u{212a}', "K")
        .to_ascii_uppercase()
}

/// Reads padded base64. Line breaks are skipped, and the bits after the last
/// byte do not count.
pub fn from_base64(text: &[u8]) -> Option<Vec<u8>> {
    const RELAXED: GeneralPurpose = GeneralPurpose::new(
        &ALPHABET,
        GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true),
    );
    let text: Vec<u8> = text
        .iter()
        .copied()
        .filter(|b| !matches!(b, b'\r' | b'\n'))
        .collect();
    RELAXED.decode(text).ok()
}
